package memory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

const (
	// MaxCoreMemoryBytes caps the total byte size of Core Memory content per agent.
	MaxCoreMemoryBytes = nori.MaxCoreMemoryBytes
	// MaxSingleMemoryBytes caps the byte size of a single Core Memory or Daily Log entry.
	MaxSingleMemoryBytes = nori.MaxSingleMemoryBytes
	// MaxWorkingMemoryBytes caps the total byte size of Working Memory gist and items per conversation.
	MaxWorkingMemoryBytes = nori.MaxWorkingMemoryBytes

	defaultConsolidationLeaseTTL = 30 * time.Second
)

// errTombstoned is an internal sentinel returned when a write-time tombstone
// check blocks automated compaction from recreating a forgotten memory.
var errTombstoned = errors.New("memory: suppressed by durable forget tombstone")

// RememberRequest describes a Core Memory creation or optimistic-CAS replacement.
type RememberRequest struct {
	Content          string
	About            string
	Section          string
	ReplacesID       string
	Quote            string
	SourceInputID    string
	Pinned           *bool
	ExpectedRevision int64
}

// UpdateCoreMemoryRequest describes an in-place revision-checked Core Memory edit.
type UpdateCoreMemoryRequest struct {
	Content          string
	About            string
	Section          string
	ClearSection     bool
	Pinned           *bool
	ExpectedRevision int64
}

// PromoteMemoryRequest optionally overrides fields when promoting a Daily Log
// entry or Working Memory item into Core Memory.
type PromoteMemoryRequest struct {
	Content          string
	About            string
	Section          string
	Pinned           bool
	ExpectedRevision int64
}

// CompactionResult summarizes mutations applied by CompactConversation.
type CompactionResult struct {
	CoreUpserts      []nori.CoreMemory
	DailyLogs        []nori.DailyLogEntry
	WorkingMemory    *nori.WorkingMemory
	ExtractedTurnIDs []string
}

// DreamResult summarizes merges and retirements applied by Dream.
type DreamResult struct {
	MergedCount  int
	RetiredCount int
}

// Service manages audience-scoped 3-layer memory (Core Memory, Daily Logs,
// Working Memory), durable forget tombstones, search, compaction, and dreaming.
type Service struct {
	store store.Store
	guard *llmguard.Guard
	clock func() time.Time
	idGen func() string
}

// NewService constructs a memory Service with normalized clock and ID defaults.
func NewService(st store.Store, guard *llmguard.Guard, clock func() time.Time, idGen func() string) *Service {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		store: st,
		guard: guard,
		clock: clock,
		idGen: idGen,
	}
}

// DefaultVisibility maps conversation Audience to default memory Visibility.
// Private threads default to actor_private; shared threads default to agent_shared.
func DefaultVisibility(audience nori.Audience) nori.Visibility {
	if audience == nori.AudienceShared {
		return nori.VisibilityAgentShared
	}
	return nori.VisibilityActorPrivate
}

// WorkingMemoryBytes returns the deterministic content byte size of wm (gist + items).
func WorkingMemoryBytes(wm nori.WorkingMemory) int {
	total := len(wm.Gist)
	for _, it := range wm.Items {
		total += len(it.Quote) + len(it.Text)
	}
	return total
}

func (s *Service) now() time.Time {
	return s.clock().UTC()
}

func (s *Service) newID(prefix string) string {
	if s.idGen != nil {
		if id := strings.TrimSpace(s.idGen()); nori.ValidID(id) {
			return id
		}
	}
	return prefix + "_" + uuid.NewString()
}

func dailyLogKey(date, id string) string {
	return date + "/" + id
}

func validMemoryDate(date string) bool {
	if len(date) != 10 {
		return false
	}
	parsed, err := time.Parse("2006-01-02", date)
	return err == nil && parsed.Format("2006-01-02") == date
}

func normalizeAudience(scope nori.Scope, audience nori.Audience) (nori.Audience, error) {
	if audience == "" {
		audience = scope.EffectiveAudience()
	}
	if !audience.Valid() {
		return "", fmt.Errorf("%w: audience %q", nori.ErrInvalidID, audience)
	}
	return audience, nil
}

func computeCoreBytesTx(ctx context.Context, tx store.Tx, aud nori.Audience, txScope nori.Scope) (int, error) {
	recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
	if err != nil {
		return 0, err
	}
	total := 0
	for _, rec := range recs {
		var mem nori.CoreMemory
		if err := json.Unmarshal(rec.Payload, &mem); err != nil {
			continue
		}
		if mem.Visibility == "" {
			mem.Visibility = rec.Visibility
		}
		if mem.SourceActorID == "" {
			mem.SourceActorID = rec.SourceActorID
		}
		if !canReadMemoryRecord(aud, txScope, mem.Visibility, mem.SourceActorID) {
			continue
		}
		total += len(mem.Content)
	}
	return total, nil
}

// Remember creates or updates (via optimistic CAS when ReplacesID is set) a
// Core Memory entry with audience-safe visibility and actor provenance.
func (s *Service) Remember(ctx context.Context, scope nori.Scope, audience nori.Audience, req RememberRequest) (nori.CoreMemory, error) {
	return s.rememberInternal(ctx, scope, audience, req, true, false)
}

func (s *Service) rememberInternal(ctx context.Context, scope nori.Scope, audience nori.Audience, req RememberRequest, clearTombstones, suppressByTombstones bool) (nori.CoreMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.CoreMemory{}, err
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nori.CoreMemory{}, err
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		return nori.CoreMemory{}, fmt.Errorf("%w: memory content is required", nori.ErrInvalidID)
	}
	if len(content) > MaxSingleMemoryBytes {
		return nori.CoreMemory{}, fmt.Errorf("memory: content exceeds %d bytes", MaxSingleMemoryBytes)
	}
	vis := DefaultVisibility(aud)
	if vis == nori.VisibilityActorPrivate && scope.ActorID == "" {
		return nori.CoreMemory{}, fmt.Errorf("%w: actor_id is required for actor_private memory", nori.ErrUnauthorized)
	}
	if req.ReplacesID != "" && !nori.ValidID(req.ReplacesID) {
		return nori.CoreMemory{}, fmt.Errorf("%w: replaces_id %q", nori.ErrInvalidID, req.ReplacesID)
	}

	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	now := s.now()
	var saved nori.CoreMemory

	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		if suppressByTombstones {
			liveTombs, tErr := s.listMemoryTombstonesTx(ctx, tx, aud, txScope)
			if tErr != nil {
				return tErr
			}
			for _, tomb := range liveTombs {
				if tombstoneAppliesToRecord(tomb, vis, scope.ActorID) &&
					(MatchesTombstone(tomb, req.ReplacesID, req.SourceInputID, content, req.About) ||
						(strings.TrimSpace(req.Quote) != "" && MatchesTombstone(tomb, "", req.SourceInputID, req.Quote, req.About))) {
					return errTombstoned
				}
			}
		}

		existingRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}

		totalBytes := 0
		for _, rec := range existingRecs {
			if req.ReplacesID != "" && rec.Key == req.ReplacesID {
				continue
			}
			var m nori.CoreMemory
			if err := json.Unmarshal(rec.Payload, &m); err == nil {
				totalBytes += len(m.Content)
			}
		}
		if totalBytes+len(content) > MaxCoreMemoryBytes {
			return fmt.Errorf("memory: core memory budget of %d bytes exceeded", MaxCoreMemoryBytes)
		}

		if req.ReplacesID != "" {
			rec, err := tx.GetRecord(ctx, store.KindCoreMemory, req.ReplacesID)
			if err != nil {
				return err
			}
			var existing nori.CoreMemory
			if err := json.Unmarshal(rec.Payload, &existing); err != nil {
				return fmt.Errorf("memory: decode core memory %q: %w", req.ReplacesID, err)
			}
			existing.Revision = rec.Revision
			owner := existing.SourceActorID
			if owner == "" {
				owner = rec.SourceActorID
			}
			if !(scope.IsAdmin || (scope.ActorID != "" && owner == scope.ActorID)) {
				return nori.ErrUnauthorized
			}
			if existing.Visibility != vis {
				return nori.ErrUnauthorized
			}

			expectedRev := req.ExpectedRevision
			if expectedRev <= 0 {
				expectedRev = existing.Revision
			}

			updated := existing
			updated.Content = content
			if about := strings.TrimSpace(req.About); about != "" {
				updated.About = about
			}
			if section := strings.TrimSpace(req.Section); section != "" {
				updated.Section = section
			}
			if quote := strings.TrimSpace(req.Quote); quote != "" {
				updated.Quote = quote
			}
			if req.SourceInputID != "" {
				updated.SourceInputID = req.SourceInputID
			}
			if req.Pinned != nil {
				updated.Pinned = *req.Pinned
			}
			updated.Revision = expectedRev + 1
			updated.UpdatedAt = now

			payload, err := json.Marshal(updated)
			if err != nil {
				return fmt.Errorf("memory: encode core memory: %w", err)
			}
			stored, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   scope.NamespaceID,
				AgentID:       scope.AgentID,
				Kind:          store.KindCoreMemory,
				Key:           updated.ID,
				Visibility:    updated.Visibility,
				SourceActorID: owner,
				Payload:       payload,
				CreatedAt:     existing.CreatedAt,
				UpdatedAt:     now,
			}, store.PutRecordOpts{ExpectedRevision: expectedRev})
			if err != nil {
				return err
			}
			if clearTombstones {
				if err := s.clearMatchingTombstonesTx(ctx, tx, scope, updated.Visibility, owner, updated.Content, updated.About); err != nil {
					return err
				}
			}
			updated.Revision = stored.Revision
			updated.CreatedAt = stored.CreatedAt
			updated.UpdatedAt = stored.UpdatedAt
			saved = updated
			return nil
		}

		id := s.newID("mem")
		pinned := req.Pinned != nil && *req.Pinned
		mem := nori.CoreMemory{
			ID:            id,
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Visibility:    vis,
			SourceActorID: scope.ActorID,
			About:         strings.TrimSpace(req.About),
			Section:       strings.TrimSpace(req.Section),
			Content:       content,
			Quote:         strings.TrimSpace(req.Quote),
			SourceInputID: strings.TrimSpace(req.SourceInputID),
			Revision:      1,
			Pinned:        pinned,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		payload, err := json.Marshal(mem)
		if err != nil {
			return fmt.Errorf("memory: encode core memory: %w", err)
		}
		stored, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindCoreMemory,
			Key:           id,
			Visibility:    vis,
			SourceActorID: scope.ActorID,
			Payload:       payload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true})
		if err != nil {
			return err
		}
		if clearTombstones {
			if err := s.clearMatchingTombstonesTx(ctx, tx, scope, mem.Visibility, mem.SourceActorID, mem.Content, mem.About); err != nil {
				return err
			}
		}
		mem.Revision = stored.Revision
		mem.CreatedAt = stored.CreatedAt
		mem.UpdatedAt = stored.UpdatedAt
		saved = mem
		return nil
	})
	if err != nil {
		return nori.CoreMemory{}, err
	}
	return saved, nil
}

// GetCoreMemory loads a single audience-visible Core Memory by ID.
func (s *Service) GetCoreMemory(ctx context.Context, scope nori.Scope, audience nori.Audience, memoryID string) (nori.CoreMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.CoreMemory{}, err
	}
	if !nori.ValidID(memoryID) {
		return nori.CoreMemory{}, fmt.Errorf("%w: memory_id %q", nori.ErrInvalidID, memoryID)
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nori.CoreMemory{}, err
	}
	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	var out nori.CoreMemory
	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindCoreMemory, memoryID)
		if err != nil {
			return err
		}
		var mem nori.CoreMemory
		if err := json.Unmarshal(rec.Payload, &mem); err != nil {
			return fmt.Errorf("memory: decode core memory %q: %w", memoryID, err)
		}
		mem.Revision = rec.Revision
		if mem.Visibility == "" {
			mem.Visibility = rec.Visibility
		}
		if mem.SourceActorID == "" {
			mem.SourceActorID = rec.SourceActorID
		}
		if !canReadMemoryRecord(aud, txScope, mem.Visibility, mem.SourceActorID) {
			return nori.ErrNotFound
		}
		out = mem
		return nil
	})
	if err != nil {
		return nori.CoreMemory{}, err
	}
	return out, nil
}

// UpdateCoreMemory performs an optimistic-CAS edit of an existing Core Memory's
// content, about, section, and/or pinned state while strictly preserving visibility.
func (s *Service) UpdateCoreMemory(
	ctx context.Context,
	scope nori.Scope,
	audience nori.Audience,
	memoryID string,
	req UpdateCoreMemoryRequest,
) (nori.CoreMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.CoreMemory{}, err
	}
	if !nori.ValidID(memoryID) {
		return nori.CoreMemory{}, fmt.Errorf("%w: memory_id %q", nori.ErrInvalidID, memoryID)
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nori.CoreMemory{}, err
	}

	content := strings.TrimSpace(req.Content)
	about := strings.TrimSpace(req.About)
	section := strings.TrimSpace(req.Section)
	if content == "" && about == "" && section == "" && !req.ClearSection && req.Pinned == nil {
		return nori.CoreMemory{}, fmt.Errorf("%w: at least one field to update is required", nori.ErrInvalidID)
	}
	if len(content) > MaxSingleMemoryBytes {
		return nori.CoreMemory{}, fmt.Errorf("memory: content exceeds %d bytes", MaxSingleMemoryBytes)
	}

	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	now := s.now()
	var saved nori.CoreMemory

	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindCoreMemory, memoryID)
		if err != nil {
			return err
		}
		var existing nori.CoreMemory
		if err := json.Unmarshal(rec.Payload, &existing); err != nil {
			return fmt.Errorf("memory: decode core memory %q: %w", memoryID, err)
		}
		existing.Revision = rec.Revision
		if existing.Visibility == "" {
			existing.Visibility = rec.Visibility
		}
		owner := existing.SourceActorID
		if owner == "" {
			owner = rec.SourceActorID
		}
		existing.SourceActorID = owner

		if aud == nori.AudienceShared && existing.Visibility != nori.VisibilityAgentShared {
			return nori.ErrUnauthorized
		}
		if !(scope.IsAdmin || (scope.ActorID != "" && owner == scope.ActorID)) {
			return nori.ErrUnauthorized
		}
		if req.ExpectedRevision > 0 && existing.Revision != req.ExpectedRevision {
			return nori.ErrConflict
		}

		updated := existing
		if content != "" {
			// Enforce total Core Memory byte budget.
			existingRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
			if err != nil {
				return err
			}
			totalBytes := 0
			for _, other := range existingRecs {
				if other.Key == memoryID {
					continue
				}
				var m nori.CoreMemory
				if err := json.Unmarshal(other.Payload, &m); err == nil {
					totalBytes += len(m.Content)
				}
			}
			if totalBytes+len(content) > MaxCoreMemoryBytes {
				return fmt.Errorf("memory: core memory budget of %d bytes exceeded", MaxCoreMemoryBytes)
			}
			updated.Content = content
		}
		if about != "" {
			updated.About = about
		}
		if req.ClearSection {
			updated.Section = ""
		} else if section != "" {
			updated.Section = section
		}
		if req.Pinned != nil {
			updated.Pinned = *req.Pinned
		}
		updated.Visibility = existing.Visibility
		updated.SourceActorID = owner
		updated.Revision = existing.Revision + 1
		updated.UpdatedAt = now

		payload, err := json.Marshal(updated)
		if err != nil {
			return fmt.Errorf("memory: encode core memory %q: %w", memoryID, err)
		}
		stored, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindCoreMemory,
			Key:           updated.ID,
			Visibility:    updated.Visibility,
			SourceActorID: owner,
			Payload:       payload,
			CreatedAt:     existing.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: existing.Revision})
		if err != nil {
			return err
		}
		if content != "" {
			if err := s.clearMatchingTombstonesTx(ctx, tx, scope, updated.Visibility, owner, updated.Content, updated.About); err != nil {
				return err
			}
		}
		updated.Revision = stored.Revision
		updated.CreatedAt = stored.CreatedAt
		updated.UpdatedAt = stored.UpdatedAt
		saved = updated
		return nil
	})
	if err != nil {
		return nori.CoreMemory{}, err
	}
	return saved, nil
}

// SetCoreMemoryPinned explicitly pins or unpins a Core Memory entry with optional
// optimistic revision checking (when expectedRevision > 0).
func (s *Service) SetCoreMemoryPinned(
	ctx context.Context,
	scope nori.Scope,
	memoryID string,
	pinned bool,
	expectedRevision int64,
) (nori.CoreMemory, error) {
	p := pinned
	return s.UpdateCoreMemory(ctx, scope, scope.EffectiveAudience(), memoryID, UpdateCoreMemoryRequest{
		Pinned:           &p,
		ExpectedRevision: expectedRevision,
	})
}

// Forget deletes a Core Memory entry when authorized by provenance or admin role,
// atomically persisting a durable MemoryTombstone and cascading redaction across
// matching Daily Log entries and Working Memory items/gist.
func (s *Service) Forget(ctx context.Context, scope nori.Scope, memoryID string) error {
	return s.ForgetCoreMemory(ctx, scope, memoryID, 0)
}

// ForgetCoreMemory deletes a Core Memory entry with optional optimistic revision
// checking (when expectedRevision > 0) and performs full cascade tombstone redaction.
func (s *Service) ForgetCoreMemory(ctx context.Context, scope nori.Scope, memoryID string, expectedRevision int64) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if !nori.ValidID(memoryID) {
		return fmt.Errorf("%w: memory_id %q", nori.ErrInvalidID, memoryID)
	}
	now := s.now()
	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindCoreMemory, memoryID)
		if err != nil {
			return err
		}
		var mem nori.CoreMemory
		if err := json.Unmarshal(rec.Payload, &mem); err != nil {
			return fmt.Errorf("memory: decode core memory %q: %w", memoryID, err)
		}
		if mem.Visibility == "" {
			mem.Visibility = rec.Visibility
		}
		owner := mem.SourceActorID
		if owner == "" {
			owner = rec.SourceActorID
		}
		mem.SourceActorID = owner
		if scope.Audience == nori.AudienceShared && mem.Visibility != nori.VisibilityAgentShared {
			return nori.ErrUnauthorized
		}
		if !(scope.IsAdmin || (scope.ActorID != "" && owner == scope.ActorID)) {
			return nori.ErrUnauthorized
		}
		if expectedRevision > 0 && rec.Revision != expectedRevision {
			return nori.ErrConflict
		}
		if err := tx.DeleteRecord(ctx, store.KindCoreMemory, memoryID, rec.Revision); err != nil {
			return err
		}
		tomb := NewMemoryTombstoneFromCore(mem, now)
		return s.cascadeForgetTx(ctx, tx, scope, []nori.MemoryTombstone{tomb}, false, now)
	})
}

// DemoteCoreMemory moves a Core Memory entry down into today's Daily Log and
// deletes the Core Memory entry WITHOUT creating a forget tombstone.
func (s *Service) DemoteCoreMemory(ctx context.Context, scope nori.Scope, audience nori.Audience, memoryID string) (nori.DailyLogEntry, error) {
	if err := scope.Validate(); err != nil {
		return nori.DailyLogEntry{}, err
	}
	if !nori.ValidID(memoryID) {
		return nori.DailyLogEntry{}, fmt.Errorf("%w: memory_id %q", nori.ErrInvalidID, memoryID)
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nori.DailyLogEntry{}, err
	}
	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	now := s.now()
	today := now.Format("2006-01-02")
	var created nori.DailyLogEntry

	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindCoreMemory, memoryID)
		if err != nil {
			return err
		}
		var mem nori.CoreMemory
		if err := json.Unmarshal(rec.Payload, &mem); err != nil {
			return fmt.Errorf("memory: decode core memory %q: %w", memoryID, err)
		}
		if mem.Visibility == "" {
			mem.Visibility = rec.Visibility
		}
		owner := mem.SourceActorID
		if owner == "" {
			owner = rec.SourceActorID
		}
		mem.SourceActorID = owner

		if aud == nori.AudienceShared && mem.Visibility != nori.VisibilityAgentShared {
			return nori.ErrUnauthorized
		}
		if !(scope.IsAdmin || (scope.ActorID != "" && owner == scope.ActorID)) {
			return nori.ErrUnauthorized
		}

		entryID := "demote_" + mem.ID
		if len(entryID) > nori.MaxIDLength || !nori.ValidID(entryID) {
			sum := sha256.Sum256([]byte("demote:" + mem.ID))
			entryID = "demote_" + hex.EncodeToString(sum[:16])
		}
		if _, err := tx.GetRecord(ctx, store.KindDailyLog, dailyLogKey(today, entryID)); err == nil {
			suffix := s.newID("d")
			candidate := entryID + "_" + suffix
			if len(candidate) > nori.MaxIDLength || !nori.ValidID(candidate) {
				sum := sha256.Sum256([]byte(entryID + ":" + suffix))
				candidate = "demote_" + hex.EncodeToString(sum[:16])
			}
			entryID = candidate
		} else if !errors.Is(err, nori.ErrNotFound) {
			return err
		}

		section := strings.TrimSpace(mem.Section)
		if section == "" {
			section = "Context"
		}
		entry := nori.DailyLogEntry{
			ID:            entryID,
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Date:          today,
			Visibility:    mem.Visibility,
			SourceActorID: owner,
			Section:       section,
			About:         mem.About,
			Content:       mem.Content,
			Quote:         mem.Quote,
			SourceInputID: mem.SourceInputID,
			Revision:      1,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		payload, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("memory: encode demoted daily log: %w", err)
		}
		stored, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindDailyLog,
			Key:           dailyLogKey(today, entryID),
			Visibility:    mem.Visibility,
			SourceActorID: owner,
			Payload:       payload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true})
		if err != nil {
			return err
		}
		if err := tx.DeleteRecord(ctx, store.KindCoreMemory, mem.ID, rec.Revision); err != nil {
			return err
		}
		entry.Revision = stored.Revision
		entry.CreatedAt = stored.CreatedAt
		entry.UpdatedAt = stored.UpdatedAt
		created = entry
		return nil
	})
	if err != nil {
		return nori.DailyLogEntry{}, err
	}
	return created, nil
}

// ListCoreMemories returns visible Core Memories for the requested audience in
// deterministic ascending ID order. Actor-private memories never appear in
// shared audiences or to other actors.
func (s *Service) ListCoreMemories(ctx context.Context, scope nori.Scope, audience nori.Audience) ([]nori.CoreMemory, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nil, err
	}
	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	var out []nori.CoreMemory
	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}
		out = make([]nori.CoreMemory, 0, len(recs))
		for _, rec := range recs {
			var mem nori.CoreMemory
			if err := json.Unmarshal(rec.Payload, &mem); err != nil {
				return fmt.Errorf("memory: decode core memory %q: %w", rec.Key, err)
			}
			mem.Revision = rec.Revision
			if mem.Visibility == "" {
				mem.Visibility = rec.Visibility
			}
			if mem.SourceActorID == "" {
				mem.SourceActorID = rec.SourceActorID
			}
			if !canReadMemoryRecord(aud, txScope, mem.Visibility, mem.SourceActorID) {
				continue
			}
			out = append(out, mem)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b nori.CoreMemory) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// AppendDailyLog persists an audience-scoped Layer 2 episodic memory entry.
func (s *Service) AppendDailyLog(ctx context.Context, scope nori.Scope, audience nori.Audience, entry nori.DailyLogEntry) (nori.DailyLogEntry, error) {
	return s.appendDailyLogInternal(ctx, scope, audience, entry, false)
}

func (s *Service) appendDailyLogInternal(ctx context.Context, scope nori.Scope, audience nori.Audience, entry nori.DailyLogEntry, suppressByTombstones bool) (nori.DailyLogEntry, error) {
	if err := scope.Validate(); err != nil {
		return nori.DailyLogEntry{}, err
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nori.DailyLogEntry{}, err
	}
	content := strings.TrimSpace(entry.Content)
	if content == "" {
		return nori.DailyLogEntry{}, fmt.Errorf("%w: daily log content is required", nori.ErrInvalidID)
	}
	if len(content) > MaxSingleMemoryBytes {
		return nori.DailyLogEntry{}, fmt.Errorf("memory: daily log content exceeds %d bytes", MaxSingleMemoryBytes)
	}
	vis := DefaultVisibility(aud)
	if vis == nori.VisibilityActorPrivate && scope.ActorID == "" {
		return nori.DailyLogEntry{}, fmt.Errorf("%w: actor_id is required for actor_private daily log", nori.ErrUnauthorized)
	}

	now := s.now()
	if entry.ID == "" {
		entry.ID = s.newID("dlog")
	}
	if !nori.ValidID(entry.ID) {
		return nori.DailyLogEntry{}, fmt.Errorf("%w: daily log id %q", nori.ErrInvalidID, entry.ID)
	}
	if entry.Date == "" {
		entry.Date = now.Format("2006-01-02")
	}
	if !validMemoryDate(entry.Date) {
		return nori.DailyLogEntry{}, fmt.Errorf("%w: invalid date %q", nori.ErrInvalidID, entry.Date)
	}
	if strings.TrimSpace(entry.Section) == "" {
		entry.Section = "Context"
	} else {
		entry.Section = strings.TrimSpace(entry.Section)
	}

	entry.NamespaceID = scope.NamespaceID
	entry.AgentID = scope.AgentID
	entry.Visibility = vis
	entry.SourceActorID = scope.ActorID
	entry.About = strings.TrimSpace(entry.About)
	entry.Content = content
	entry.Quote = strings.TrimSpace(entry.Quote)
	entry.SourceInputID = strings.TrimSpace(entry.SourceInputID)
	entry.SourceTaskID = strings.TrimSpace(entry.SourceTaskID)
	entry.Revision = 1
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	} else {
		entry.CreatedAt = entry.CreatedAt.UTC()
	}
	entry.UpdatedAt = entry.CreatedAt

	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	payload, err := json.Marshal(entry)
	if err != nil {
		return nori.DailyLogEntry{}, fmt.Errorf("memory: encode daily log: %w", err)
	}
	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		if suppressByTombstones {
			liveTombs, tErr := s.listMemoryTombstonesTx(ctx, tx, aud, txScope)
			if tErr != nil {
				return tErr
			}
			for _, tomb := range liveTombs {
				if tombstoneAppliesToRecord(tomb, entry.Visibility, entry.SourceActorID) && MatchesDailyLogEntry(tomb, entry) {
					return errTombstoned
				}
			}
		}
		stored, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindDailyLog,
			Key:           dailyLogKey(entry.Date, entry.ID),
			Visibility:    vis,
			SourceActorID: scope.ActorID,
			Payload:       payload,
			CreatedAt:     entry.CreatedAt,
			UpdatedAt:     entry.UpdatedAt,
		}, store.PutRecordOpts{CreateOnly: true})
		if err != nil {
			return err
		}
		entry.Revision = stored.Revision
		entry.CreatedAt = stored.CreatedAt
		entry.UpdatedAt = stored.UpdatedAt
		return nil
	})
	if err != nil {
		return nori.DailyLogEntry{}, err
	}
	return entry, nil
}

// ListDailyLogs returns audience-scoped Daily Log entries within [fromDate, toDate]
// ordered deterministically by (Date, ID). When limit > 0, returns the latest
// limit entries matching the range.
func (s *Service) ListDailyLogs(ctx context.Context, scope nori.Scope, audience nori.Audience, fromDate, toDate string, limit int) ([]nori.DailyLogEntry, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nil, err
	}
	if fromDate != "" && !validMemoryDate(fromDate) {
		return nil, fmt.Errorf("%w: fromDate %q", nori.ErrInvalidID, fromDate)
	}
	if toDate != "" && !validMemoryDate(toDate) {
		return nil, fmt.Errorf("%w: toDate %q", nori.ErrInvalidID, toDate)
	}

	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	opts := store.ListRecordsOpts{Kind: store.KindDailyLog}
	if fromDate != "" && fromDate == toDate {
		opts.KeyPrefix = fromDate + "/"
	} else if fromDate != "" {
		opts.AfterKey = fromDate
	}

	var out []nori.DailyLogEntry
	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		recs, err := tx.ListRecords(ctx, opts)
		if err != nil {
			return err
		}
		out = make([]nori.DailyLogEntry, 0, len(recs))
		for _, rec := range recs {
			var entry nori.DailyLogEntry
			if err := json.Unmarshal(rec.Payload, &entry); err != nil {
				return fmt.Errorf("memory: decode daily log %q: %w", rec.Key, err)
			}
			entry.Revision = rec.Revision
			if entry.UpdatedAt.IsZero() {
				entry.UpdatedAt = rec.UpdatedAt
			}
			if entry.Visibility == "" {
				entry.Visibility = rec.Visibility
			}
			if entry.SourceActorID == "" {
				entry.SourceActorID = rec.SourceActorID
			}
			if fromDate != "" && entry.Date < fromDate {
				continue
			}
			if toDate != "" && entry.Date > toDate {
				break
			}
			if !canReadMemoryRecord(aud, txScope, entry.Visibility, entry.SourceActorID) {
				continue
			}
			out = append(out, entry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b nori.DailyLogEntry) int {
		if c := cmp.Compare(a.Date, b.Date); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// GetDailyLogsByDate returns all audience-visible Daily Log entries for the exact
// YYYY-MM-DD date in deterministic ascending ID order.
func (s *Service) GetDailyLogsByDate(ctx context.Context, scope nori.Scope, audience nori.Audience, date string) ([]nori.DailyLogEntry, error) {
	if !validMemoryDate(date) {
		return nil, fmt.Errorf("%w: date %q must be YYYY-MM-DD", nori.ErrInvalidID, date)
	}
	return s.ListDailyLogs(ctx, scope, audience, date, date, 0)
}

// ForgetDailyLogEntry deletes a Daily Log entry when authorized, atomically
// persisting a durable MemoryTombstone and cascading redaction across matching
// Daily Log entries and Working Memory items/gist.
func (s *Service) ForgetDailyLogEntry(ctx context.Context, scope nori.Scope, date, entryID string) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if !validMemoryDate(date) {
		return fmt.Errorf("%w: date %q must be YYYY-MM-DD", nori.ErrInvalidID, date)
	}
	if !nori.ValidID(entryID) {
		return fmt.Errorf("%w: entry_id %q", nori.ErrInvalidID, entryID)
	}
	key := dailyLogKey(date, entryID)
	now := s.now()

	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindDailyLog, key)
		if err != nil {
			return err
		}
		var entry nori.DailyLogEntry
		if err := json.Unmarshal(rec.Payload, &entry); err != nil {
			return fmt.Errorf("memory: decode daily log %q: %w", key, err)
		}
		if entry.Visibility == "" {
			entry.Visibility = rec.Visibility
		}
		owner := entry.SourceActorID
		if owner == "" {
			owner = rec.SourceActorID
		}
		entry.SourceActorID = owner
		if scope.Audience == nori.AudienceShared && entry.Visibility != nori.VisibilityAgentShared {
			return nori.ErrUnauthorized
		}
		if !(scope.IsAdmin || (scope.ActorID != "" && owner == scope.ActorID)) {
			return nori.ErrUnauthorized
		}
		if err := tx.DeleteRecord(ctx, store.KindDailyLog, key, rec.Revision); err != nil {
			return err
		}
		tomb := NewMemoryTombstoneFromLog(date, entry, now)
		return s.cascadeForgetTx(ctx, tx, scope, []nori.MemoryTombstone{tomb}, false, now)
	})
}

// PromoteDailyLogEntry promotes a visible Daily Log entry into Layer 1 Core Memory
// while strictly preserving visibility boundaries (never promoting actor_private
// into agent_shared) and clearing any matching forget tombstones.
func (s *Service) PromoteDailyLogEntry(
	ctx context.Context,
	scope nori.Scope,
	audience nori.Audience,
	date string,
	entryID string,
	req PromoteMemoryRequest,
) (nori.CoreMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.CoreMemory{}, err
	}
	if !validMemoryDate(date) {
		return nori.CoreMemory{}, fmt.Errorf("%w: date %q must be YYYY-MM-DD", nori.ErrInvalidID, date)
	}
	if !nori.ValidID(entryID) {
		return nori.CoreMemory{}, fmt.Errorf("%w: entry_id %q", nori.ErrInvalidID, entryID)
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nori.CoreMemory{}, err
	}
	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	key := dailyLogKey(date, entryID)
	now := s.now()
	var saved nori.CoreMemory

	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindDailyLog, key)
		if err != nil {
			return err
		}
		var entry nori.DailyLogEntry
		if err := json.Unmarshal(rec.Payload, &entry); err != nil {
			return fmt.Errorf("memory: decode daily log %q: %w", key, err)
		}
		if entry.Visibility == "" {
			entry.Visibility = rec.Visibility
		}
		owner := entry.SourceActorID
		if owner == "" {
			owner = rec.SourceActorID
		}
		entry.SourceActorID = owner

		if aud == nori.AudienceShared && entry.Visibility != nori.VisibilityAgentShared {
			return nori.ErrUnauthorized
		}
		if entry.Visibility == nori.VisibilityActorPrivate && !scope.IsAdmin && (owner == "" || scope.ActorID == "" || owner != scope.ActorID) {
			return nori.ErrUnauthorized
		}
		if req.ExpectedRevision > 0 && rec.Revision != req.ExpectedRevision {
			return nori.ErrConflict
		}

		reauthored := strings.TrimSpace(req.Content) != ""
		content := strings.TrimSpace(req.Content)
		if content == "" {
			content = strings.TrimSpace(entry.Content)
		}
		if content == "" {
			return fmt.Errorf("%w: memory content is required", nori.ErrInvalidID)
		}
		if len(content) > MaxSingleMemoryBytes {
			return fmt.Errorf("memory: content exceeds %d bytes", MaxSingleMemoryBytes)
		}

		// Preserve visibility: actor_private stays actor_private; agent_shared stays agent_shared.
		vis := entry.Visibility
		if vis == "" {
			vis = DefaultVisibility(aud)
		}
		sourceActor := owner
		sourceInputID := entry.SourceInputID
		quote := entry.Quote
		if reauthored {
			// Edited replacement wording must be attributed to the editing caller
			// and detached from the original author's verbatim quote/input provenance.
			quote = ""
			sourceInputID = ""
			if vis == nori.VisibilityAgentShared {
				if scope.ActorID != "" {
					sourceActor = scope.ActorID
				} else if !scope.IsAdmin {
					return nori.ErrUnauthorized
				}
			}
		}
		if sourceActor == "" {
			sourceActor = scope.ActorID
		}
		if vis == nori.VisibilityActorPrivate && sourceActor == "" {
			return nori.ErrUnauthorized
		}

		existingRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}
		totalBytes := 0
		for _, r := range existingRecs {
			var m nori.CoreMemory
			if err := json.Unmarshal(r.Payload, &m); err == nil {
				totalBytes += len(m.Content)
			}
		}
		if totalBytes+len(content) > MaxCoreMemoryBytes {
			return fmt.Errorf("memory: core memory budget of %d bytes exceeded", MaxCoreMemoryBytes)
		}

		about := strings.TrimSpace(req.About)
		if about == "" {
			about = strings.TrimSpace(entry.About)
		}
		if about == "" {
			about = "the user"
		}
		section := strings.TrimSpace(req.Section)
		if section == "" {
			section = strings.TrimSpace(entry.Section)
		}

		id := s.newID("mem")
		mem := nori.CoreMemory{
			ID:            id,
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Visibility:    vis,
			SourceActorID: sourceActor,
			About:         about,
			Section:       section,
			Content:       content,
			Quote:         quote,
			SourceInputID: sourceInputID,
			Revision:      1,
			Pinned:        req.Pinned,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		payload, err := json.Marshal(mem)
		if err != nil {
			return fmt.Errorf("memory: encode promoted core memory: %w", err)
		}
		stored, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindCoreMemory,
			Key:           id,
			Visibility:    vis,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true})
		if err != nil {
			return err
		}
		if err := s.clearMatchingTombstonesTx(ctx, tx, scope, vis, sourceActor, mem.Content, mem.About); err != nil {
			return err
		}
		mem.Revision = stored.Revision
		mem.CreatedAt = stored.CreatedAt
		mem.UpdatedAt = stored.UpdatedAt
		saved = mem
		return nil
	})
	if err != nil {
		return nori.CoreMemory{}, err
	}
	return saved, nil
}

func checkConversationOwnershipTx(ctx context.Context, tx store.Tx, scope nori.Scope, conversationID string) (*nori.Conversation, error) {
	convRec, err := tx.GetRecord(ctx, store.KindConversation, conversationID)
	if errors.Is(err, nori.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var conv nori.Conversation
	if err := json.Unmarshal(convRec.Payload, &conv); err != nil {
		return nil, fmt.Errorf("memory: decode conversation %q: %w", conversationID, err)
	}
	if conv.Audience == nori.AudiencePrivate {
		if scope.Audience == nori.AudienceShared {
			return nil, nori.ErrUnauthorized
		}
		if !scope.IsAdmin && (conv.OwnerActorID == "" || scope.ActorID == "" || scope.ActorID != conv.OwnerActorID) {
			return nil, nori.ErrUnauthorized
		}
	}
	return &conv, nil
}

// checkWorkingMemoryRecordOwnership enforces ownership on standalone Working
// Memory records whose Conversation record does not exist, preventing cross-actor
// or shared-audience access without explicit ownership.
func checkWorkingMemoryRecordOwnership(scope nori.Scope, conv *nori.Conversation, wmRec store.Record) error {
	if conv != nil {
		return nil
	}
	if scope.Audience == nori.AudienceShared {
		if wmRec.SourceActorID != "" {
			return nori.ErrUnauthorized
		}
		return nil
	}
	if scope.IsAdmin {
		return nil
	}
	if scope.ActorID == "" || wmRec.SourceActorID == "" || wmRec.SourceActorID != scope.ActorID {
		return nori.ErrUnauthorized
	}
	return nil
}

// GetWorkingMemory returns Layer 3 Working Memory for conversationID (with byte
// size and budget fields populated), or (nil, nil) when no Working Memory has
// been persisted yet.
func (s *Service) GetWorkingMemory(ctx context.Context, scope nori.Scope, conversationID string) (*nori.WorkingMemory, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	if conversationID == "" {
		conversationID = scope.ConversationID
	}
	if !nori.ValidID(conversationID) {
		return nil, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, conversationID)
	}

	aud := scope.EffectiveAudience()
	txScope := scope
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}
	var result *nori.WorkingMemory
	err := s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		conv, err := checkConversationOwnershipTx(ctx, tx, txScope, conversationID)
		if err != nil {
			return err
		}
		rec, err := tx.GetRecord(ctx, store.KindWorkingMemory, conversationID)
		if errors.Is(err, nori.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := checkWorkingMemoryRecordOwnership(txScope, conv, rec); err != nil {
			return err
		}
		var wm nori.WorkingMemory
		if err := json.Unmarshal(rec.Payload, &wm); err != nil {
			return fmt.Errorf("memory: decode working memory %q: %w", conversationID, err)
		}
		coreBytes, err := computeCoreBytesTx(ctx, tx, aud, txScope)
		if err != nil {
			return err
		}
		wm.ByteSize = WorkingMemoryBytes(wm)
		wm.MaxBytes = MaxWorkingMemoryBytes
		wm.CoreBytes = coreBytes
		wm.CoreBudgetBytes = MaxCoreMemoryBytes
		wm.Revision = rec.Revision
		wm.UpdatedAt = rec.UpdatedAt
		result = &wm
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// SaveWorkingMemory persists Layer 3 Working Memory using optimistic revision CAS
// when expectedRevision > 0, enforcing MaxWorkingMemoryBytes.
func (s *Service) SaveWorkingMemory(ctx context.Context, scope nori.Scope, wm nori.WorkingMemory, expectedRevision int64) (nori.WorkingMemory, error) {
	return s.saveWorkingMemoryInternal(ctx, scope, wm, expectedRevision, false)
}

func (s *Service) saveWorkingMemoryInternal(ctx context.Context, scope nori.Scope, wm nori.WorkingMemory, expectedRevision int64, scrubByTombstones bool) (nori.WorkingMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.WorkingMemory{}, err
	}
	if wm.ConversationID == "" {
		wm.ConversationID = scope.ConversationID
	}
	if !nori.ValidID(wm.ConversationID) {
		return nori.WorkingMemory{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, wm.ConversationID)
	}
	for i := range wm.Items {
		if strings.TrimSpace(wm.Items[i].ID) == "" {
			wm.Items[i].ID = s.newID("wsum")
		}
	}
	byteSize := WorkingMemoryBytes(wm)
	if byteSize > MaxWorkingMemoryBytes {
		return nori.WorkingMemory{}, fmt.Errorf("memory: working memory budget of %d bytes exceeded (%d bytes)", MaxWorkingMemoryBytes, byteSize)
	}

	now := s.now()
	wm.NamespaceID = scope.NamespaceID
	wm.AgentID = scope.AgentID
	wm.ByteSize = byteSize
	wm.MaxBytes = MaxWorkingMemoryBytes
	wm.CoreBudgetBytes = MaxCoreMemoryBytes
	wm.UpdatedAt = now
	if expectedRevision > 0 {
		wm.Revision = expectedRevision + 1
	} else {
		wm.Revision = 1
	}

	aud := scope.EffectiveAudience()
	txScope := scope
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}
	var saved nori.WorkingMemory
	err := s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		conv, err := checkConversationOwnershipTx(ctx, tx, txScope, wm.ConversationID)
		if err != nil {
			return err
		}
		if conv == nil {
			if existingRec, gErr := tx.GetRecord(ctx, store.KindWorkingMemory, wm.ConversationID); gErr == nil {
				if err := checkWorkingMemoryRecordOwnership(txScope, nil, existingRec); err != nil {
					return err
				}
			} else if !errors.Is(gErr, nori.ErrNotFound) {
				return gErr
			} else if !txScope.IsAdmin && aud == nori.AudiencePrivate && txScope.ActorID == "" {
				return nori.ErrUnauthorized
			}
		}
		if scrubByTombstones {
			tombAud := aud
			tombScope := txScope
			if conv != nil && conv.Audience.Valid() {
				tombAud = conv.Audience
				tombScope.Audience = tombAud
				if tombAud == nori.AudienceShared {
					tombScope.IsAdmin = false
				} else if conv.OwnerActorID != "" {
					tombScope.ActorID = conv.OwnerActorID
					tombScope.IsAdmin = false
				}
			}
			liveTombs, tErr := s.listMemoryTombstonesTx(ctx, tx, tombAud, tombScope)
			if tErr != nil {
				return tErr
			}
			if len(liveTombs) > 0 {
				applicable := make([]nori.MemoryTombstone, 0, len(liveTombs))
				fakeWMRec := store.Record{Key: wm.ConversationID, SourceActorID: tombScope.ActorID}
				for _, tomb := range liveTombs {
					if tombstoneAppliesToWorkingMemory(tomb, fakeWMRec, conv) {
						applicable = append(applicable, tomb)
					}
				}
				if len(applicable) > 0 {
					if scrubbed, changed := ScrubWorkingMemory(&wm, applicable); changed && scrubbed != nil {
						wm = *scrubbed
					}
				}
			}
		}

		coreBytes, err := computeCoreBytesTx(ctx, tx, aud, txScope)
		if err != nil {
			return err
		}
		wm.ByteSize = WorkingMemoryBytes(wm)
		wm.CoreBytes = coreBytes

		payload, err := json.Marshal(wm)
		if err != nil {
			return fmt.Errorf("memory: encode working memory: %w", err)
		}
		stored, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindWorkingMemory,
			Key:           wm.ConversationID,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: scope.ActorID,
			Payload:       payload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: expectedRevision})
		if err != nil {
			return err
		}
		wm.Revision = stored.Revision
		wm.UpdatedAt = stored.UpdatedAt
		saved = wm
		return nil
	})
	if err != nil {
		return nori.WorkingMemory{}, err
	}
	return saved, nil
}

// DismissWorkingMemoryItem removes itemID from Working Memory's items, records it
// in DismissedItemIDs so future compaction will not re-add it, and persists with
// optimistic CAS when expectedRevision > 0.
func (s *Service) DismissWorkingMemoryItem(
	ctx context.Context,
	scope nori.Scope,
	conversationID string,
	itemID string,
	expectedRevision int64,
) (nori.WorkingMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.WorkingMemory{}, err
	}
	if conversationID == "" {
		conversationID = scope.ConversationID
	}
	if !nori.ValidID(conversationID) {
		return nori.WorkingMemory{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, conversationID)
	}
	if !nori.ValidID(itemID) {
		return nori.WorkingMemory{}, fmt.Errorf("%w: item_id %q", nori.ErrInvalidID, itemID)
	}

	aud := scope.EffectiveAudience()
	txScope := scope
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}
	now := s.now()
	var saved nori.WorkingMemory

	err := s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		conv, err := checkConversationOwnershipTx(ctx, tx, txScope, conversationID)
		if err != nil {
			return err
		}
		rec, err := tx.GetRecord(ctx, store.KindWorkingMemory, conversationID)
		if err != nil {
			return err
		}
		if err := checkWorkingMemoryRecordOwnership(txScope, conv, rec); err != nil {
			return err
		}
		if expectedRevision > 0 && rec.Revision != expectedRevision {
			return nori.ErrConflict
		}
		var wm nori.WorkingMemory
		if err := json.Unmarshal(rec.Payload, &wm); err != nil {
			return fmt.Errorf("memory: decode working memory %q: %w", conversationID, err)
		}

		idx := -1
		for i, it := range wm.Items {
			if it.ID == itemID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nori.ErrNotFound
		}

		wm.Items = append(slices.Clone(wm.Items[:idx]), wm.Items[idx+1:]...)
		if !slices.Contains(wm.DismissedItemIDs, itemID) {
			wm.DismissedItemIDs = append(wm.DismissedItemIDs, itemID)
		}
		coreBytes, err := computeCoreBytesTx(ctx, tx, aud, txScope)
		if err != nil {
			return err
		}
		wm.ByteSize = WorkingMemoryBytes(wm)
		wm.MaxBytes = MaxWorkingMemoryBytes
		wm.CoreBytes = coreBytes
		wm.CoreBudgetBytes = MaxCoreMemoryBytes
		wm.Revision = rec.Revision + 1
		wm.UpdatedAt = now

		payload, err := json.Marshal(wm)
		if err != nil {
			return fmt.Errorf("memory: encode working memory %q: %w", conversationID, err)
		}
		stored, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindWorkingMemory,
			Key:           conversationID,
			Visibility:    rec.Visibility,
			SourceActorID: rec.SourceActorID,
			Payload:       payload,
			CreatedAt:     rec.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: rec.Revision})
		if err != nil {
			return err
		}
		wm.Revision = stored.Revision
		wm.UpdatedAt = stored.UpdatedAt
		saved = wm
		return nil
	})
	if err != nil {
		return nori.WorkingMemory{}, err
	}
	return saved, nil
}

// PromoteWorkingMemoryItem atomically promotes itemID from Working Memory into
// Layer 1 Core Memory and updates Working Memory (removing itemID and adding it
// to DismissedItemIDs). Strictly prevents promoting items from a private or
// missing conversation into a shared audience.
func (s *Service) PromoteWorkingMemoryItem(
	ctx context.Context,
	scope nori.Scope,
	audience nori.Audience,
	conversationID string,
	itemID string,
	req PromoteMemoryRequest,
) (nori.CoreMemory, nori.WorkingMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.CoreMemory{}, nori.WorkingMemory{}, err
	}
	if conversationID == "" {
		conversationID = scope.ConversationID
	}
	if !nori.ValidID(conversationID) {
		return nori.CoreMemory{}, nori.WorkingMemory{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, conversationID)
	}
	if !nori.ValidID(itemID) {
		return nori.CoreMemory{}, nori.WorkingMemory{}, fmt.Errorf("%w: item_id %q", nori.ErrInvalidID, itemID)
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nori.CoreMemory{}, nori.WorkingMemory{}, err
	}
	vis := DefaultVisibility(aud)
	if vis == nori.VisibilityActorPrivate && scope.ActorID == "" {
		return nori.CoreMemory{}, nori.WorkingMemory{}, fmt.Errorf("%w: actor_id is required for actor_private memory", nori.ErrUnauthorized)
	}

	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	now := s.now()
	var (
		savedCore nori.CoreMemory
		savedWM   nori.WorkingMemory
	)

	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		conv, err := checkConversationOwnershipTx(ctx, tx, txScope, conversationID)
		if err != nil {
			return err
		}
		// Never promote an item from a private or missing conversation into agent_shared.
		if aud == nori.AudienceShared {
			if conv == nil || conv.Audience != nori.AudienceShared {
				return nori.ErrUnauthorized
			}
		}

		wmRec, err := tx.GetRecord(ctx, store.KindWorkingMemory, conversationID)
		if err != nil {
			return err
		}
		if err := checkWorkingMemoryRecordOwnership(txScope, conv, wmRec); err != nil {
			return err
		}
		if req.ExpectedRevision > 0 && wmRec.Revision != req.ExpectedRevision {
			return nori.ErrConflict
		}
		var wm nori.WorkingMemory
		if err := json.Unmarshal(wmRec.Payload, &wm); err != nil {
			return fmt.Errorf("memory: decode working memory %q: %w", conversationID, err)
		}

		idx := -1
		for i, it := range wm.Items {
			if it.ID == itemID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nori.ErrNotFound
		}
		item := wm.Items[idx]

		reauthored := strings.TrimSpace(req.Content) != ""
		content := strings.TrimSpace(req.Content)
		if content == "" {
			content = strings.TrimSpace(item.Text)
		}
		if content == "" {
			content = strings.TrimSpace(item.Quote)
		}
		if content == "" {
			return fmt.Errorf("%w: memory content is required", nori.ErrInvalidID)
		}
		if len(content) > MaxSingleMemoryBytes {
			return fmt.Errorf("memory: content exceeds %d bytes", MaxSingleMemoryBytes)
		}

		existingRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}
		totalBytes := 0
		for _, r := range existingRecs {
			var m nori.CoreMemory
			if err := json.Unmarshal(r.Payload, &m); err == nil {
				totalBytes += len(m.Content)
			}
		}
		if totalBytes+len(content) > MaxCoreMemoryBytes {
			return fmt.Errorf("memory: core memory budget of %d bytes exceeded", MaxCoreMemoryBytes)
		}

		about := strings.TrimSpace(req.About)
		if about == "" {
			about = "the user"
		}
		sourceActor := scope.ActorID
		if sourceActor == "" && !reauthored {
			sourceActor = item.SourceActorID
		}
		if vis == nori.VisibilityActorPrivate && sourceActor == "" {
			return nori.ErrUnauthorized
		}
		quote := strings.TrimSpace(item.Quote)
		sourceInputID := strings.TrimSpace(item.SourceInputID)
		if reauthored {
			quote = ""
			sourceInputID = ""
		}

		coreID := s.newID("mem")
		mem := nori.CoreMemory{
			ID:            coreID,
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Visibility:    vis,
			SourceActorID: sourceActor,
			About:         about,
			Section:       strings.TrimSpace(req.Section),
			Content:       content,
			Quote:         quote,
			SourceInputID: sourceInputID,
			Revision:      1,
			Pinned:        req.Pinned,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		corePayload, err := json.Marshal(mem)
		if err != nil {
			return fmt.Errorf("memory: encode promoted core memory: %w", err)
		}
		storedCore, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindCoreMemory,
			Key:           coreID,
			Visibility:    vis,
			SourceActorID: sourceActor,
			Payload:       corePayload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true})
		if err != nil {
			return err
		}
		if err := s.clearMatchingTombstonesTx(ctx, tx, scope, vis, sourceActor, mem.Content, mem.About); err != nil {
			return err
		}
		mem.Revision = storedCore.Revision
		mem.CreatedAt = storedCore.CreatedAt
		mem.UpdatedAt = storedCore.UpdatedAt

		wm.Items = append(slices.Clone(wm.Items[:idx]), wm.Items[idx+1:]...)
		if !slices.Contains(wm.DismissedItemIDs, itemID) {
			wm.DismissedItemIDs = append(wm.DismissedItemIDs, itemID)
		}
		coreBytes, err := computeCoreBytesTx(ctx, tx, aud, txScope)
		if err != nil {
			return err
		}
		wm.ByteSize = WorkingMemoryBytes(wm)
		wm.MaxBytes = MaxWorkingMemoryBytes
		wm.CoreBytes = coreBytes
		wm.CoreBudgetBytes = MaxCoreMemoryBytes
		wm.Revision = wmRec.Revision + 1
		wm.UpdatedAt = now

		wmPayload, err := json.Marshal(wm)
		if err != nil {
			return fmt.Errorf("memory: encode updated working memory: %w", err)
		}
		storedWM, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindWorkingMemory,
			Key:           conversationID,
			Visibility:    wmRec.Visibility,
			SourceActorID: wmRec.SourceActorID,
			Payload:       wmPayload,
			CreatedAt:     wmRec.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: wmRec.Revision})
		if err != nil {
			return err
		}
		wm.Revision = storedWM.Revision
		wm.UpdatedAt = storedWM.UpdatedAt

		savedCore = mem
		savedWM = wm
		return nil
	})
	if err != nil {
		return nori.CoreMemory{}, nori.WorkingMemory{}, err
	}
	return savedCore, savedWM, nil
}
