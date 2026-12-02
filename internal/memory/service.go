package memory

import (
	"cmp"
	"context"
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
	MaxCoreMemoryBytes = 24 * 1024
	// MaxSingleMemoryBytes caps the byte size of a single Core Memory or Daily Log entry.
	MaxSingleMemoryBytes = 2000

	defaultConsolidationLeaseTTL = 30 * time.Second
)

// RememberRequest describes a Core Memory creation or optimistic-CAS replacement.
type RememberRequest struct {
	Content          string
	About            string
	Section          string
	ReplacesID       string
	Quote            string
	SourceInputID    string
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
// Working Memory), conversation compaction, and periodic dreaming.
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

func normalizeAudience(scope nori.Scope, audience nori.Audience) (nori.Audience, error) {
	if audience == "" {
		audience = scope.EffectiveAudience()
	}
	if !audience.Valid() {
		return "", fmt.Errorf("%w: audience %q", nori.ErrInvalidID, audience)
	}
	return audience, nil
}

// Remember creates or updates (via optimistic CAS when ReplacesID is set) a
// Core Memory entry with audience-safe visibility and actor provenance.
func (s *Service) Remember(ctx context.Context, scope nori.Scope, audience nori.Audience, req RememberRequest) (nori.CoreMemory, error) {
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
			updated.Pinned = existing.Pinned || req.Pinned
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
			updated.Revision = stored.Revision
			updated.CreatedAt = stored.CreatedAt
			updated.UpdatedAt = stored.UpdatedAt
			saved = updated
			return nil
		}

		id := s.newID("mem")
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
			Pinned:        req.Pinned,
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

// Forget deletes a Core Memory entry only if the caller matches SourceActorID
// or holds namespace admin privileges.
func (s *Service) Forget(ctx context.Context, scope nori.Scope, memoryID string) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if !nori.ValidID(memoryID) {
		return fmt.Errorf("%w: memory_id %q", nori.ErrInvalidID, memoryID)
	}
	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindCoreMemory, memoryID)
		if err != nil {
			return err
		}
		var mem nori.CoreMemory
		if err := json.Unmarshal(rec.Payload, &mem); err != nil {
			return fmt.Errorf("memory: decode core memory %q: %w", memoryID, err)
		}
		owner := mem.SourceActorID
		if owner == "" {
			owner = rec.SourceActorID
		}
		if !(scope.IsAdmin || (scope.ActorID != "" && owner == scope.ActorID)) {
			return nori.ErrUnauthorized
		}
		return tx.DeleteRecord(ctx, store.KindCoreMemory, memoryID, rec.Revision)
	})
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
			if aud == nori.AudienceShared && mem.Visibility != nori.VisibilityAgentShared {
				continue
			}
			if aud == nori.AudiencePrivate && mem.Visibility == nori.VisibilityActorPrivate && !txScope.IsAdmin && mem.SourceActorID != txScope.ActorID {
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
	if _, err := time.Parse("2006-01-02", entry.Date); err != nil {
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
	entry.Content = content
	entry.Quote = strings.TrimSpace(entry.Quote)
	entry.SourceInputID = strings.TrimSpace(entry.SourceInputID)
	entry.SourceTaskID = strings.TrimSpace(entry.SourceTaskID)
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	} else {
		entry.CreatedAt = entry.CreatedAt.UTC()
	}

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
		_, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindDailyLog,
			Key:           dailyLogKey(entry.Date, entry.ID),
			Visibility:    vis,
			SourceActorID: scope.ActorID,
			Payload:       payload,
			CreatedAt:     entry.CreatedAt,
			UpdatedAt:     entry.CreatedAt,
		}, store.PutRecordOpts{CreateOnly: true})
		return err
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
	if fromDate != "" {
		if _, err := time.Parse("2006-01-02", fromDate); err != nil {
			return nil, fmt.Errorf("%w: fromDate %q", nori.ErrInvalidID, fromDate)
		}
	}
	if toDate != "" {
		if _, err := time.Parse("2006-01-02", toDate); err != nil {
			return nil, fmt.Errorf("%w: toDate %q", nori.ErrInvalidID, toDate)
		}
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
			if aud == nori.AudienceShared && entry.Visibility != nori.VisibilityAgentShared {
				continue
			}
			if aud == nori.AudiencePrivate && entry.Visibility == nori.VisibilityActorPrivate && !txScope.IsAdmin && entry.SourceActorID != txScope.ActorID {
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

func checkConversationOwnershipTx(ctx context.Context, tx store.Tx, scope nori.Scope, conversationID string) error {
	if scope.IsAdmin {
		return nil
	}
	convRec, err := tx.GetRecord(ctx, store.KindConversation, conversationID)
	if errors.Is(err, nori.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var conv nori.Conversation
	if err := json.Unmarshal(convRec.Payload, &conv); err != nil {
		return fmt.Errorf("memory: decode conversation %q: %w", conversationID, err)
	}
	if conv.Audience == nori.AudiencePrivate && conv.OwnerActorID != "" {
		if scope.Audience == nori.AudienceShared {
			return nori.ErrUnauthorized
		}
		if scope.ActorID != "" && scope.ActorID != conv.OwnerActorID {
			return nori.ErrUnauthorized
		}
	}
	return nil
}

// GetWorkingMemory returns Layer 3 Working Memory for conversationID, or (nil, nil)
// when no Working Memory has been persisted yet.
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

	var result *nori.WorkingMemory
	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		if err := checkConversationOwnershipTx(ctx, tx, scope, conversationID); err != nil {
			return err
		}
		rec, err := tx.GetRecord(ctx, store.KindWorkingMemory, conversationID)
		if errors.Is(err, nori.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var wm nori.WorkingMemory
		if err := json.Unmarshal(rec.Payload, &wm); err != nil {
			return fmt.Errorf("memory: decode working memory %q: %w", conversationID, err)
		}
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
// when expectedRevision > 0.
func (s *Service) SaveWorkingMemory(ctx context.Context, scope nori.Scope, wm nori.WorkingMemory, expectedRevision int64) (nori.WorkingMemory, error) {
	if err := scope.Validate(); err != nil {
		return nori.WorkingMemory{}, err
	}
	if wm.ConversationID == "" {
		wm.ConversationID = scope.ConversationID
	}
	if !nori.ValidID(wm.ConversationID) {
		return nori.WorkingMemory{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, wm.ConversationID)
	}
	now := s.now()
	wm.NamespaceID = scope.NamespaceID
	wm.AgentID = scope.AgentID
	wm.UpdatedAt = now
	if expectedRevision > 0 {
		wm.Revision = expectedRevision + 1
	} else {
		wm.Revision = 1
	}

	payload, err := json.Marshal(wm)
	if err != nil {
		return nori.WorkingMemory{}, fmt.Errorf("memory: encode working memory: %w", err)
	}

	var saved nori.WorkingMemory
	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		if err := checkConversationOwnershipTx(ctx, tx, scope, wm.ConversationID); err != nil {
			return err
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
