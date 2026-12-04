package memory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const minConsolidateHeartbeatInterval = 50 * time.Millisecond

var (
	untrustedProactiveDataRE = regexp.MustCompile(`(?is)<untrusted_proactive_data\b[^>]*>.*?(?:</untrusted_proactive_data>|$)`)
	untrustedPeerDataRE      = regexp.MustCompile(`(?is)<untrusted_peer_data\b[^>]*>.*?(?:</untrusted_peer_data>|$)`)
)

type compactionModelOutput struct {
	CoreUpserts     []compactionCoreUpsert    `json:"core_upserts"`
	DailyLogEntries []compactionDailyLogEntry `json:"daily_log_entries"`
	SummaryItems    []nori.WorkingSummaryItem `json:"summary_items"`
	Gist            string                    `json:"gist"`
}

type compactionCoreUpsert struct {
	Content          string `json:"content"`
	About            string `json:"about"`
	Section          string `json:"section"`
	Replaces         string `json:"replaces"`
	ReplacesID       string `json:"replaces_id"`
	Quote            string `json:"quote"`
	SourceInputID    string `json:"source_input_id"`
	Pinned           *bool  `json:"pinned,omitempty"`
	ExpectedRevision int64  `json:"expected_revision"`
}

func (u compactionCoreUpsert) replacesTarget() string {
	if s := strings.TrimSpace(u.ReplacesID); s != "" {
		return s
	}
	return strings.TrimSpace(u.Replaces)
}

type compactionDailyLogEntry struct {
	Date          string `json:"date"`
	Section       string `json:"section"`
	Content       string `json:"content"`
	Quote         string `json:"quote"`
	SourceInputID string `json:"source_input_id"`
	SourceTaskID  string `json:"source_task_id"`
}

type dreamModelOutput struct {
	Merges      []dreamMerge      `json:"merges"`
	CoreUpserts []dreamCoreUpsert `json:"core_upserts"`
	RetireIDs   []string          `json:"retire_ids"`
}

type dreamCoreUpsert struct {
	Replaces      string          `json:"replaces"`
	ReplacesID    string          `json:"replaces_id"`
	Visibility    nori.Visibility `json:"visibility"`
	SourceActorID string          `json:"source_actor_id"`
	About         string          `json:"about"`
	Section       string          `json:"section"`
	Content       string          `json:"content"`
	Quote         string          `json:"quote"`
	SourceInputID string          `json:"source_input_id"`
	Pinned        *bool           `json:"pinned,omitempty"`
}

func (u dreamCoreUpsert) replacesTarget() string {
	if s := strings.TrimSpace(u.ReplacesID); s != "" {
		return s
	}
	return strings.TrimSpace(u.Replaces)
}

type dreamMerge struct {
	KeepID    string   `json:"keep_id"`
	RetireIDs []string `json:"retire_ids"`
	Content   string   `json:"content"`
	About     string   `json:"about"`
	Section   string   `json:"section"`
}

type groundableInput struct {
	Input       nori.Input
	TrustedText string
}

// CompactConversation acquires the per-agent "consolidate" lane lease, runs a
// grounded memory extraction & compaction pass over unextracted completed turns
// in scope.ConversationID, persists grounded Core Memory upserts, Daily Logs,
// and Working Memory (unless extractOnly), and marks processed turns extracted.
func (s *Service) CompactConversation(
	ctx context.Context,
	scope nori.Scope,
	surface nori.Surface,
	workerID string,
	leaseTTL time.Duration,
	extractOnly bool,
) (CompactionResult, error) {
	if err := scope.Validate(); err != nil {
		return CompactionResult{}, err
	}
	if !nori.ValidID(scope.ConversationID) {
		return CompactionResult{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, scope.ConversationID)
	}
	if surface.ModelResolver == nil {
		return CompactionResult{}, errors.New("memory: surface.ModelResolver is required")
	}
	if s.guard == nil {
		return CompactionResult{}, errors.New("memory: llmguard.Guard is required")
	}
	if strings.TrimSpace(workerID) == "" {
		workerID = "memory-compactor"
	}
	if leaseTTL <= 0 {
		leaseTTL = defaultConsolidationLeaseTTL
	}

	lease, err := s.acquireConsolidateLease(ctx, scope, workerID, leaseTTL)
	if err != nil {
		return CompactionResult{}, err
	}
	defer s.releaseConsolidateLease(ctx, scope, lease.Token)

	var (
		conv             nori.Conversation
		unextractedTurns []nori.Turn
		turnRecRevs      = make(map[string]int64)
		turnRecKeys      = make(map[string]string)
		allMessages      []nori.Message
		groundable       = make(map[string]groundableInput)
	)

	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, nori.ConsolidateLane(), lease.Token, s.now()); err != nil {
			return err
		}
		convRec, err := tx.GetRecord(ctx, store.KindConversation, scope.ConversationID)
		if errors.Is(err, nori.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(convRec.Payload, &conv); err != nil {
			return fmt.Errorf("memory: decode conversation %q: %w", scope.ConversationID, err)
		}
		conv.Revision = convRec.Revision
		if conv.Audience == nori.AudiencePrivate && !scope.IsAdmin {
			if scope.Audience == nori.AudienceShared || conv.OwnerActorID == "" || scope.ActorID == "" || scope.ActorID != conv.OwnerActorID {
				return nori.ErrUnauthorized
			}
		}

		turnRecs, err := listConversationRecords(ctx, tx, store.KindTurn, scope.ConversationID)
		if err != nil {
			return err
		}
		turnIDSet := make(map[string]bool)
		inputIDSet := make(map[string]bool)
		for _, rec := range turnRecs {
			var t nori.Turn
			if err := json.Unmarshal(rec.Payload, &t); err != nil {
				return fmt.Errorf("memory: decode turn %q: %w", rec.Key, err)
			}
			if t.ConversationID != scope.ConversationID {
				continue
			}
			if t.MemoryExtracted || t.Status != nori.TurnCompleted {
				continue
			}
			unextractedTurns = append(unextractedTurns, t)
			turnRecRevs[t.ID] = rec.Revision
			turnRecKeys[t.ID] = rec.Key
			turnIDSet[t.ID] = true
			if t.InputID != "" {
				inputIDSet[t.InputID] = true
			}
		}
		if len(unextractedTurns) == 0 {
			return nil
		}

		slices.SortFunc(unextractedTurns, func(a, b nori.Turn) int {
			if !a.CreatedAt.Equal(b.CreatedAt) {
				if a.CreatedAt.Before(b.CreatedAt) {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.ID, b.ID)
		})

		msgRecs, err := listConversationRecords(ctx, tx, store.KindMessage, scope.ConversationID)
		if err != nil {
			return err
		}
		for _, rec := range msgRecs {
			var msg nori.Message
			if err := json.Unmarshal(rec.Payload, &msg); err != nil {
				return fmt.Errorf("memory: decode message %q: %w", rec.Key, err)
			}
			if msg.ConversationID != scope.ConversationID {
				continue
			}
			if msg.TurnID != "" && !turnIDSet[msg.TurnID] {
				continue
			}
			allMessages = append(allMessages, msg)
		}
		slices.SortFunc(allMessages, func(a, b nori.Message) int {
			if !a.CreatedAt.Equal(b.CreatedAt) {
				if a.CreatedAt.Before(b.CreatedAt) {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.ID, b.ID)
		})

		inputRecs, err := listConversationRecords(ctx, tx, store.KindInput, scope.ConversationID)
		if err != nil {
			return err
		}
		nonUserInputIDs := make(map[string]bool)
		for _, rec := range inputRecs {
			var in nori.Input
			if err := json.Unmarshal(rec.Payload, &in); err != nil {
				return fmt.Errorf("memory: decode input %q: %w", rec.Key, err)
			}
			if in.ConversationID != scope.ConversationID || !inputIDSet[in.ID] {
				continue
			}
			// Only real user inputs (never task_notification/work_request/intro)
			// may ground Core Memory facts.
			if in.Kind != "" && in.Kind != "user" {
				nonUserInputIDs[in.ID] = true
				continue
			}
			trusted := stripUntrustedProactiveData(in.Text)
			if strings.TrimSpace(trusted) == "" {
				continue
			}
			groundable[in.ID] = groundableInput{
				Input:       in,
				TrustedText: trusted,
			}
		}

		// Fallback: if an unextracted turn's user input was stored only as a user message
		// (and was NOT recorded as a non-user input such as task_notification or intro),
		// allow grounding from that turn's user message when no Input record existed.
		for _, t := range unextractedTurns {
			if t.InputID == "" || nonUserInputIDs[t.InputID] {
				continue
			}
			if _, ok := groundable[t.InputID]; ok {
				continue
			}
			for _, msg := range allMessages {
				if msg.TurnID == t.ID && msg.Role == nori.RoleUser {
					trusted := stripUntrustedProactiveData(msg.Text)
					if strings.TrimSpace(trusted) != "" {
						groundable[t.InputID] = groundableInput{
							Input: nori.Input{
								ID:             t.InputID,
								NamespaceID:    t.NamespaceID,
								AgentID:        t.AgentID,
								ConversationID: t.ConversationID,
								ActorID:        t.ActorID,
								ActorName:      t.ActorName,
								Kind:           "user",
								Text:           msg.Text,
							},
							TrustedText: trusted,
						}
					}
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return CompactionResult{}, err
	}
	if len(unextractedTurns) == 0 {
		return CompactionResult{}, nil
	}

	convAudience := conv.Audience
	if !convAudience.Valid() {
		convAudience = scope.EffectiveAudience()
	}

	memScope := nori.Scope{
		NamespaceID:    scope.NamespaceID,
		AgentID:        scope.AgentID,
		ConversationID: scope.ConversationID,
		ActorID:        scope.ActorID,
		ActorName:      scope.ActorName,
		Audience:       convAudience,
		IsAdmin:        false,
	}
	if convAudience == nori.AudiencePrivate {
		if conv.OwnerActorID != "" {
			memScope.ActorID = conv.OwnerActorID
		} else if memScope.ActorID == "" && len(unextractedTurns) > 0 {
			memScope.ActorID = unextractedTurns[len(unextractedTurns)-1].ActorID
		}
	}

	wmScope := memScope
	if convAudience == nori.AudiencePrivate && conv.OwnerActorID == "" {
		wmScope.IsAdmin = scope.IsAdmin
	}

	existingCore, err := s.ListCoreMemories(ctx, memScope, convAudience)
	if err != nil {
		return CompactionResult{}, err
	}
	prevWorking, err := s.GetWorkingMemory(ctx, wmScope, scope.ConversationID)
	if err != nil {
		return CompactionResult{}, err
	}
	tombstones, err := s.ListMemoryTombstones(ctx, memScope, convAudience)
	if err != nil {
		return CompactionResult{}, err
	}

	turnInputIDs := make(map[string]string, len(unextractedTurns))
	for _, t := range unextractedTurns {
		turnInputIDs[t.ID] = t.InputID
	}
	promptWorking, _ := ScrubWorkingMemory(prevWorking, tombstones)
	promptTurns := unextractedTurns
	promptHistory := allMessages
	if len(tombstones) > 0 {
		if len(unextractedTurns) > 0 {
			promptTurns = make([]nori.Turn, len(unextractedTurns))
			for i, t := range unextractedTurns {
				promptTurns[i] = redactTurnForPrompt(t, tombstones)
			}
		}
		if len(allMessages) > 0 {
			promptHistory = make([]nori.Message, len(allMessages))
			for i, m := range allMessages {
				promptHistory[i] = redactMessageForPrompt(m, turnInputIDs[m.TurnID], tombstones)
			}
		}
	}

	promptMsgs := prompts.BuildCompactionMessages(
		memScope,
		convAudience,
		s.now(),
		existingCore,
		promptWorking,
		promptTurns,
		promptHistory,
		extractOnly,
	)

	resolved, err := surface.ModelResolver.ResolveModel(ctx, nori.ModelTarget{
		NamespaceID:    scope.NamespaceID,
		AgentID:        scope.AgentID,
		ActorID:        memScope.ActorID,
		ConversationID: scope.ConversationID,
		Scope:          nori.ScopeCompaction,
	})
	if err != nil {
		return CompactionResult{}, err
	}

	stopHeartbeat := s.startConsolidateHeartbeat(ctx, scope, lease.Token, leaseTTL)
	defer stopHeartbeat()
	resp, err := s.guard.Execute(ctx, memScope, resolved, nori.ModelRequest{
		Scope:    nori.ScopeCompaction,
		Model:    resolved.Model,
		Messages: promptMsgs,
		Metadata: map[string]string{
			"conversation_id": scope.ConversationID,
		},
	}, surface.QuotaGate, nil)
	stopHeartbeat()
	if err != nil {
		return CompactionResult{}, err
	}

	var parsed compactionModelOutput
	if err := decodeModelJSON(resp, &parsed); err != nil {
		return CompactionResult{}, fmt.Errorf("memory: parse compaction output: %w", err)
	}

	// Verify consolidation lease is still held before applying mutations.
	if err := s.verifyAndRenewConsolidateLease(ctx, scope, lease.Token, leaseTTL); err != nil {
		return CompactionResult{}, err
	}

	result := CompactionResult{
		ExtractedTurnIDs: make([]string, 0, len(unextractedTurns)),
	}

	for _, up := range parsed.CoreUpserts {
		srcID := strings.TrimSpace(up.SourceInputID)
		quote := strings.TrimSpace(up.Quote)
		if srcID == "" || quote == "" {
			continue
		}
		g, ok := groundable[srcID]
		if !ok {
			continue
		}
		if !strings.Contains(g.TrustedText, quote) {
			continue
		}
		if MatchesAnyTombstone(tombstones, "", srcID, up.Content, up.About) ||
			MatchesAnyTombstone(tombstones, "", srcID, quote, up.About) {
			continue
		}
		actorID := g.Input.ActorID
		if actorID == "" {
			actorID = memScope.ActorID
		}
		upsertScope := nori.Scope{
			NamespaceID:    scope.NamespaceID,
			AgentID:        scope.AgentID,
			ConversationID: scope.ConversationID,
			ActorID:        actorID,
			ActorName:      g.Input.ActorName,
			Audience:       convAudience,
			IsAdmin:        false,
		}
		mem, err := s.rememberInternal(ctx, upsertScope, convAudience, RememberRequest{
			Content:          up.Content,
			About:            up.About,
			Section:          up.Section,
			ReplacesID:       up.replacesTarget(),
			Quote:            quote,
			SourceInputID:    srcID,
			Pinned:           up.Pinned,
			ExpectedRevision: up.ExpectedRevision,
		}, false, true)
		if err != nil {
			if errors.Is(err, errTombstoned) || errors.Is(err, nori.ErrConflict) || errors.Is(err, nori.ErrUnauthorized) || errors.Is(err, nori.ErrNotFound) {
				continue
			}
			return CompactionResult{}, err
		}
		result.CoreUpserts = append(result.CoreUpserts, mem)
	}

	for _, dl := range parsed.DailyLogEntries {
		content := strings.TrimSpace(dl.Content)
		if content == "" {
			continue
		}
		srcID := strings.TrimSpace(dl.SourceInputID)
		srcTaskID := strings.TrimSpace(dl.SourceTaskID)
		quote := strings.TrimSpace(dl.Quote)
		if MatchesAnyTombstone(tombstones, "", srcID, content, "") ||
			(quote != "" && MatchesAnyTombstone(tombstones, "", srcID, quote, "")) {
			continue
		}
		actorID := memScope.ActorID
		if srcID != "" {
			g, ok := groundable[srcID]
			if !ok || quote == "" || !strings.Contains(g.TrustedText, quote) {
				continue
			}
			if g.Input.ActorID != "" {
				actorID = g.Input.ActorID
			}
		} else if srcTaskID == "" {
			continue
		}
		if DefaultVisibility(convAudience) == nori.VisibilityActorPrivate && actorID == "" {
			continue
		}
		logScope := nori.Scope{
			NamespaceID:    scope.NamespaceID,
			AgentID:        scope.AgentID,
			ConversationID: scope.ConversationID,
			ActorID:        actorID,
			Audience:       convAudience,
			IsAdmin:        false,
		}
		entry, err := s.appendDailyLogInternal(ctx, logScope, convAudience, nori.DailyLogEntry{
			Date:          strings.TrimSpace(dl.Date),
			Section:       strings.TrimSpace(dl.Section),
			Content:       content,
			Quote:         quote,
			SourceInputID: srcID,
			SourceTaskID:  srcTaskID,
		}, true)
		if err != nil {
			if errors.Is(err, errTombstoned) {
				continue
			}
			return CompactionResult{}, err
		}
		result.DailyLogs = append(result.DailyLogs, entry)
	}

	if !extractOnly {
		type prevItemKey struct {
			sourceInputID string
			quote         string
		}
		prevByKey := make(map[prevItemKey]nori.WorkingSummaryItem)
		dismissedSet := make(map[string]bool)
		var dismissedIDs []string
		var expectedRev int64
		if prevWorking != nil {
			expectedRev = prevWorking.Revision
			for _, did := range prevWorking.DismissedItemIDs {
				if did != "" && !dismissedSet[did] {
					dismissedSet[did] = true
					dismissedIDs = append(dismissedIDs, did)
				}
			}
			for _, it := range prevWorking.Items {
				k := prevItemKey{
					sourceInputID: strings.TrimSpace(it.SourceInputID),
					quote:         strings.TrimSpace(it.Quote),
				}
				if k.sourceInputID != "" && k.quote != "" {
					prevByKey[k] = it
				}
			}
		}
		items := make([]nori.WorkingSummaryItem, 0, len(parsed.SummaryItems))
		seenItemIDs := make(map[string]bool)
		for _, it := range parsed.SummaryItems {
			srcID := strings.TrimSpace(it.SourceInputID)
			quote := strings.TrimSpace(it.Quote)
			if srcID == "" || quote == "" {
				continue
			}
			if g, ok := groundable[srcID]; ok && strings.Contains(g.TrustedText, quote) {
				if it.SourceActorID == "" {
					it.SourceActorID = g.Input.ActorID
				}
			} else if prev, ok := prevByKey[prevItemKey{sourceInputID: srcID, quote: quote}]; ok {
				if it.SourceActorID == "" {
					it.SourceActorID = prev.SourceActorID
				}
			} else {
				continue
			}
			it.SourceInputID = srcID
			it.Quote = quote
			if it.ID == "" {
				it.ID = s.newID("wsum")
			}
			if dismissedSet[it.ID] || seenItemIDs[it.ID] {
				continue
			}
			tombMatched := false
			for _, tomb := range tombstones {
				if MatchesWorkingSummaryItem(tomb, it) {
					tombMatched = true
					break
				}
			}
			if tombMatched {
				if !dismissedSet[it.ID] {
					dismissedSet[it.ID] = true
					dismissedIDs = append(dismissedIDs, it.ID)
				}
				continue
			}
			seenItemIDs[it.ID] = true
			items = append(items, it)
		}
		gist := strings.TrimSpace(parsed.Gist)
		if gist == "" && promptWorking != nil {
			gist = promptWorking.Gist
		}
		gist = ScrubForgottenSentences(gist, tombstones)
		nextWM := nori.WorkingMemory{
			NamespaceID:       scope.NamespaceID,
			AgentID:           scope.AgentID,
			ConversationID:    scope.ConversationID,
			Gist:              gist,
			Items:             items,
			DismissedItemIDs:  dismissedIDs,
			LastCompactedTurn: unextractedTurns[len(unextractedTurns)-1].ID,
		}
		nextWM = trimWorkingMemoryToBudget(nextWM, MaxWorkingMemoryBytes)
		wm, err := s.saveWorkingMemoryInternal(ctx, wmScope, nextWM, expectedRev, true)
		if err != nil {
			return CompactionResult{}, err
		}
		result.WorkingMemory = &wm
	}

	// Mark processed turns MemoryExtracted = true while verifying the consolidate lease.
	now := s.now()
	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, nori.ConsolidateLane(), lease.Token, now); err != nil {
			return err
		}
		for _, t := range unextractedTurns {
			key := turnRecKeys[t.ID]
			rev := turnRecRevs[t.ID]
			t.MemoryExtracted = true
			payload, err := json.Marshal(t)
			if err != nil {
				return fmt.Errorf("memory: encode turn %q: %w", t.ID, err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   scope.NamespaceID,
				AgentID:       scope.AgentID,
				Kind:          store.KindTurn,
				Key:           key,
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: t.ActorID,
				Payload:       payload,
				CreatedAt:     t.CreatedAt,
				UpdatedAt:     now,
			}, store.PutRecordOpts{ExpectedRevision: rev}); err != nil {
				return err
			}
			result.ExtractedTurnIDs = append(result.ExtractedTurnIDs, t.ID)
		}
		return nil
	})
	if err != nil {
		return CompactionResult{}, err
	}

	return result, nil
}

// Dream acquires the per-agent "consolidate" lane lease, loads memories for the
// scope's audience (strictly preserving visibility boundaries so actor_private
// is never promoted into agent_shared), invokes ScopeDream, and applies merges
// and retirements with optimistic revision CAS.
func (s *Service) Dream(
	ctx context.Context,
	scope nori.Scope,
	surface nori.Surface,
	workerID string,
	leaseTTL time.Duration,
) (DreamResult, error) {
	if err := scope.Validate(); err != nil {
		return DreamResult{}, err
	}
	if surface.ModelResolver == nil {
		return DreamResult{}, errors.New("memory: surface.ModelResolver is required")
	}
	if s.guard == nil {
		return DreamResult{}, errors.New("memory: llmguard.Guard is required")
	}
	if strings.TrimSpace(workerID) == "" {
		workerID = "memory-dreamer"
	}
	if leaseTTL <= 0 {
		leaseTTL = defaultConsolidationLeaseTTL
	}

	lease, err := s.acquireConsolidateLease(ctx, scope, workerID, leaseTTL)
	if err != nil {
		return DreamResult{}, err
	}
	defer s.releaseConsolidateLease(ctx, scope, lease.Token)

	return s.dreamWithHeldLease(ctx, scope, surface, lease.Token, leaseTTL, false)
}

// DreamWithLease executes Dream using a "consolidate" lane lease already claimed
// by worker.Pool via ClaimDueWake, clearing the wake upon completion without
// releasing the caller's lease.
func (s *Service) DreamWithLease(
	ctx context.Context,
	scope nori.Scope,
	surface nori.Surface,
	leaseToken string,
	leaseTTL time.Duration,
) (DreamResult, error) {
	if err := scope.Validate(); err != nil {
		return DreamResult{}, err
	}
	if surface.ModelResolver == nil {
		return DreamResult{}, errors.New("memory: surface.ModelResolver is required")
	}
	if s.guard == nil {
		return DreamResult{}, errors.New("memory: llmguard.Guard is required")
	}
	if leaseTTL <= 0 {
		leaseTTL = defaultConsolidationLeaseTTL
	}
	return s.dreamWithHeldLease(ctx, scope, surface, leaseToken, leaseTTL, true)
}

func (s *Service) dreamWithHeldLease(
	ctx context.Context,
	scope nori.Scope,
	surface nori.Surface,
	leaseToken string,
	leaseTTL time.Duration,
	clearWake bool,
) (DreamResult, error) {
	if err := s.verifyAndRenewConsolidateLease(ctx, scope, leaseToken, leaseTTL); err != nil {
		return DreamResult{}, err
	}

	aud := scope.Audience
	if aud == "" {
		if scope.ActorID == "" {
			aud = nori.AudienceShared
		} else {
			aud = nori.AudiencePrivate
		}
	}
	if !aud.Valid() {
		return DreamResult{}, fmt.Errorf("%w: audience %q", nori.ErrInvalidID, aud)
	}

	dreamScope := nori.Scope{
		NamespaceID:    scope.NamespaceID,
		AgentID:        scope.AgentID,
		ConversationID: scope.ConversationID,
		ActorID:        scope.ActorID,
		ActorName:      scope.ActorName,
		Audience:       aud,
		IsAdmin:        false,
	}
	if aud == nori.AudiencePrivate && dreamScope.ActorID == "" {
		// Without a specific actor, only agent_shared memories may be consolidated.
		aud = nori.AudienceShared
		dreamScope.Audience = nori.AudienceShared
	}

	allCoreMemories, err := s.ListCoreMemories(ctx, dreamScope, aud)
	if err != nil {
		return DreamResult{}, err
	}
	coreMemories := make([]nori.CoreMemory, 0, len(allCoreMemories))
	for _, m := range allCoreMemories {
		if aud == nori.AudiencePrivate {
			if m.Visibility != nori.VisibilityActorPrivate || m.SourceActorID != dreamScope.ActorID {
				continue
			}
		} else {
			if m.Visibility != nori.VisibilityAgentShared {
				continue
			}
		}
		coreMemories = append(coreMemories, m)
	}
	if len(coreMemories) == 0 {
		if clearWake {
			_ = s.clearConsolidateWake(ctx, scope, leaseToken)
		}
		return DreamResult{}, nil
	}

	allDailyLogs, err := s.ListDailyLogs(ctx, dreamScope, aud, "", "", 50)
	if err != nil {
		return DreamResult{}, err
	}
	dailyLogs := make([]nori.DailyLogEntry, 0, len(allDailyLogs))
	for _, dl := range allDailyLogs {
		if aud == nori.AudiencePrivate {
			if dl.Visibility != nori.VisibilityActorPrivate || dl.SourceActorID != dreamScope.ActorID {
				continue
			}
		} else {
			if dl.Visibility != nori.VisibilityAgentShared {
				continue
			}
		}
		dailyLogs = append(dailyLogs, dl)
	}

	tombstones, err := s.ListMemoryTombstones(ctx, dreamScope, aud)
	if err != nil {
		return DreamResult{}, err
	}
	if len(tombstones) > 0 && len(dailyLogs) > 0 {
		filteredLogs := make([]nori.DailyLogEntry, 0, len(dailyLogs))
		for _, dl := range dailyLogs {
			matched := false
			for _, tomb := range tombstones {
				if MatchesDailyLogEntry(tomb, dl) {
					matched = true
					break
				}
			}
			if !matched {
				filteredLogs = append(filteredLogs, dl)
			}
		}
		dailyLogs = filteredLogs
	}

	promptMsgs := prompts.BuildDreamMessages(dreamScope, s.now(), coreMemories, dailyLogs)
	resolved, err := surface.ModelResolver.ResolveModel(ctx, nori.ModelTarget{
		NamespaceID: scope.NamespaceID,
		AgentID:     scope.AgentID,
		ActorID:     dreamScope.ActorID,
		Scope:       nori.ScopeDream,
	})
	if err != nil {
		return DreamResult{}, err
	}

	stopHeartbeat := s.startConsolidateHeartbeat(ctx, scope, leaseToken, leaseTTL)
	defer stopHeartbeat()
	resp, err := s.guard.Execute(ctx, dreamScope, resolved, nori.ModelRequest{
		Scope:    nori.ScopeDream,
		Model:    resolved.Model,
		Messages: promptMsgs,
	}, surface.QuotaGate, nil)
	stopHeartbeat()
	if err != nil {
		return DreamResult{}, err
	}

	var parsed dreamModelOutput
	if err := decodeModelJSON(resp, &parsed); err != nil {
		return DreamResult{}, fmt.Errorf("memory: parse dream output: %w", err)
	}

	byID := make(map[string]nori.CoreMemory, len(coreMemories))
	initialPinned := make(map[string]bool, len(coreMemories))
	for _, m := range coreMemories {
		byID[m.ID] = m
		if m.Pinned {
			initialPinned[m.ID] = true
		}
	}

	retired := make(map[string]bool)
	var result DreamResult

	now := s.now()
	err = s.store.WithTx(ctx, dreamScope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, nori.ConsolidateLane(), leaseToken, now); err != nil {
			return err
		}
		// Re-load live tombstones inside the write transaction so a Forget committed
		// during Dream model inference can never be resurrected.
		liveTombstones, err := s.listMemoryTombstonesTx(ctx, tx, aud, dreamScope)
		if err != nil {
			return err
		}

		for _, mg := range parsed.Merges {
			keepID := strings.TrimSpace(mg.KeepID)
			content := strings.TrimSpace(mg.Content)
			if keepID == "" || content == "" || len(content) > MaxSingleMemoryBytes || retired[keepID] {
				continue
			}
			keep, ok := byID[keepID]
			if !ok {
				continue
			}
			mergeAbout := strings.TrimSpace(mg.About)
			if mergeAbout == "" {
				mergeAbout = keep.About
			}
			if MatchesAnyTombstone(liveTombstones, keep.ID, keep.SourceInputID, content, mergeAbout) ||
				(keep.Quote != "" && MatchesAnyTombstone(liveTombstones, "", keep.SourceInputID, keep.Quote, mergeAbout)) {
				continue
			}
			// Never promote actor_private memories into agent_shared or merge across
			// visibility / actor boundaries.
			validRetires := make([]nori.CoreMemory, 0, len(mg.RetireIDs))
			crossBoundary := false
			for _, rawRID := range mg.RetireIDs {
				rid := strings.TrimSpace(rawRID)
				if rid == "" || rid == keepID || retired[rid] {
					continue
				}
				ret, ok := byID[rid]
				if !ok {
					continue
				}
				if ret.Visibility != keep.Visibility {
					crossBoundary = true
					break
				}
				if keep.Visibility == nori.VisibilityActorPrivate && ret.SourceActorID != keep.SourceActorID {
					crossBoundary = true
					break
				}
				if ret.Pinned || initialPinned[ret.ID] {
					continue
				}
				validRetires = append(validRetires, ret)
			}
			if crossBoundary {
				continue
			}

			updated := keep
			updated.Content = content
			if about := strings.TrimSpace(mg.About); about != "" {
				updated.About = about
			}
			if section := strings.TrimSpace(mg.Section); section != "" {
				updated.Section = section
			}
			// Strictly preserve original visibility and source actor.
			updated.Visibility = keep.Visibility
			updated.SourceActorID = keep.SourceActorID
			updated.Revision = keep.Revision + 1
			updated.UpdatedAt = now

			payload, err := json.Marshal(updated)
			if err != nil {
				return fmt.Errorf("memory: encode merged memory %q: %w", keep.ID, err)
			}
			stored, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   scope.NamespaceID,
				AgentID:       scope.AgentID,
				Kind:          store.KindCoreMemory,
				Key:           keep.ID,
				Visibility:    keep.Visibility,
				SourceActorID: keep.SourceActorID,
				Payload:       payload,
				CreatedAt:     keep.CreatedAt,
				UpdatedAt:     now,
			}, store.PutRecordOpts{ExpectedRevision: keep.Revision})
			if err != nil {
				if errors.Is(err, nori.ErrConflict) {
					continue
				}
				return err
			}
			updated.Revision = stored.Revision
			byID[keep.ID] = updated
			result.MergedCount++

			for _, ret := range validRetires {
				if err := tx.DeleteRecord(ctx, store.KindCoreMemory, ret.ID, ret.Revision); err != nil {
					if errors.Is(err, nori.ErrConflict) || errors.Is(err, nori.ErrNotFound) {
						continue
					}
					return err
				}
				retired[ret.ID] = true
				result.RetiredCount++
			}
		}

		for _, up := range parsed.CoreUpserts {
			replacesID := up.replacesTarget()
			content := strings.TrimSpace(up.Content)
			if content == "" || len(content) > MaxSingleMemoryBytes {
				continue
			}
			if replacesID != "" {
				if retired[replacesID] {
					continue
				}
				keep, ok := byID[replacesID]
				if !ok {
					continue
				}
				// Strictly forbid promoting actor_private into agent_shared or crossing actors.
				if up.Visibility != "" && up.Visibility != keep.Visibility {
					continue
				}
				if keep.Visibility == nori.VisibilityActorPrivate && up.SourceActorID != "" && up.SourceActorID != keep.SourceActorID {
					continue
				}
				updated := keep
				updated.Content = content
				if about := strings.TrimSpace(up.About); about != "" {
					updated.About = about
				}
				if section := strings.TrimSpace(up.Section); section != "" {
					updated.Section = section
				}
				if quote := strings.TrimSpace(up.Quote); quote != "" {
					updated.Quote = quote
				}
				if srcID := strings.TrimSpace(up.SourceInputID); srcID != "" {
					updated.SourceInputID = srcID
				}
				if up.Pinned != nil {
					updated.Pinned = *up.Pinned
				}
				if MatchesAnyTombstone(liveTombstones, keep.ID, updated.SourceInputID, updated.Content, updated.About) ||
					(updated.Quote != "" && MatchesAnyTombstone(liveTombstones, "", updated.SourceInputID, updated.Quote, updated.About)) {
					continue
				}
				updated.Visibility = keep.Visibility
				updated.SourceActorID = keep.SourceActorID
				updated.Revision = keep.Revision + 1
				updated.UpdatedAt = now

				payload, err := json.Marshal(updated)
				if err != nil {
					return fmt.Errorf("memory: encode dream upsert %q: %w", keep.ID, err)
				}
				stored, err := tx.PutRecord(ctx, store.Record{
					NamespaceID:   scope.NamespaceID,
					AgentID:       scope.AgentID,
					Kind:          store.KindCoreMemory,
					Key:           keep.ID,
					Visibility:    keep.Visibility,
					SourceActorID: keep.SourceActorID,
					Payload:       payload,
					CreatedAt:     keep.CreatedAt,
					UpdatedAt:     now,
				}, store.PutRecordOpts{ExpectedRevision: keep.Revision})
				if err != nil {
					if errors.Is(err, nori.ErrConflict) {
						continue
					}
					return err
				}
				updated.Revision = stored.Revision
				byID[keep.ID] = updated
				result.MergedCount++
			}
		}

		for _, rawRID := range parsed.RetireIDs {
			rid := strings.TrimSpace(rawRID)
			if rid == "" || retired[rid] {
				continue
			}
			ret, ok := byID[rid]
			if !ok || ret.Pinned || initialPinned[ret.ID] {
				continue
			}
			if err := tx.DeleteRecord(ctx, store.KindCoreMemory, ret.ID, ret.Revision); err != nil {
				if errors.Is(err, nori.ErrConflict) || errors.Is(err, nori.ErrNotFound) {
					continue
				}
				return err
			}
			retired[rid] = true
			result.RetiredCount++
		}

		if clearWake {
			if err := tx.ClearWake(ctx, nori.ConsolidateLane()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return DreamResult{}, err
	}

	return result, nil
}

func (s *Service) acquireConsolidateLease(ctx context.Context, scope nori.Scope, workerID string, ttl time.Duration) (nori.Lease, error) {
	var lease nori.Lease
	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		lease, err = tx.AcquireLease(ctx, nori.ConsolidateLane(), workerID, s.now(), ttl)
		return err
	})
	return lease, err
}

func (s *Service) startConsolidateHeartbeat(ctx context.Context, scope nori.Scope, token string, ttl time.Duration) func() {
	if ttl <= 0 {
		return func() {}
	}
	interval := ttl / 3
	if interval < minConsolidateHeartbeatInterval {
		interval = minConsolidateHeartbeatInterval
	}
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_ = s.verifyAndRenewConsolidateLease(hbCtx, scope, token, ttl)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

func (s *Service) verifyAndRenewConsolidateLease(ctx context.Context, scope nori.Scope, token string, ttl time.Duration) error {
	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		now := s.now()
		if _, err := tx.VerifyLease(ctx, nori.ConsolidateLane(), token, now); err != nil {
			return err
		}
		_, err := tx.RenewLease(ctx, nori.ConsolidateLane(), token, now, ttl)
		return err
	})
}

func (s *Service) clearConsolidateWake(ctx context.Context, scope nori.Scope, token string) error {
	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, nori.ConsolidateLane(), token, s.now()); err != nil {
			return err
		}
		return tx.ClearWake(ctx, nori.ConsolidateLane())
	})
}

func (s *Service) releaseConsolidateLease(ctx context.Context, scope nori.Scope, token string) {
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.store.WithTx(relCtx, scope, func(tx store.Tx) error {
		return tx.ReleaseLease(relCtx, nori.ConsolidateLane(), token)
	})
}

func listConversationRecords(ctx context.Context, tx store.Tx, kind, conversationID string) ([]store.Record, error) {
	recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
		Kind:      kind,
		KeyPrefix: conversationID + "/",
	})
	if err != nil {
		return nil, err
	}
	if len(recs) > 0 {
		return recs, nil
	}
	return tx.ListRecords(ctx, store.ListRecordsOpts{Kind: kind})
}

func stripUntrustedProactiveData(text string) string {
	stripped := untrustedProactiveDataRE.ReplaceAllString(text, "")
	return untrustedPeerDataRE.ReplaceAllString(stripped, "")
}

func redactMessageForPrompt(m nori.Message, sourceInputID string, tombstones []nori.MemoryTombstone) nori.Message {
	if redacted, changed := RedactForgottenSpans(m.Text, sourceInputID, tombstones); changed {
		m.Text = redacted
	}
	if len(m.Parts) > 0 {
		parts := make([]json.RawMessage, len(m.Parts))
		for i, part := range m.Parts {
			if rPart, changed := RedactForgottenJSON(part, sourceInputID, tombstones); changed {
				parts[i] = rPart
			} else {
				parts[i] = part
			}
		}
		m.Parts = parts
	}
	return m
}

func redactTurnForPrompt(t nori.Turn, tombstones []nori.MemoryTombstone) nori.Turn {
	if redacted, changed := RedactForgottenSpans(t.ReplyText, t.InputID, tombstones); changed {
		t.ReplyText = redacted
	}
	if len(t.Parts) > 0 {
		parts := make([]json.RawMessage, len(t.Parts))
		for i, part := range t.Parts {
			if rPart, changed := RedactForgottenJSON(part, t.InputID, tombstones); changed {
				parts[i] = rPart
			} else {
				parts[i] = part
			}
		}
		t.Parts = parts
	}
	if len(t.ToolCalls) > 0 {
		calls := make([]nori.ModelToolCall, len(t.ToolCalls))
		for i, tc := range t.ToolCalls {
			if rArgs, changed := RedactForgottenJSON(tc.Arguments, t.InputID, tombstones); changed {
				tc.Arguments = rArgs
			}
			calls[i] = tc
		}
		t.ToolCalls = calls
	}
	if len(t.Commands) > 0 {
		cmds := make([]nori.TaskCommand, len(t.Commands))
		for i, cmd := range t.Commands {
			if rText, changed := RedactForgottenSpans(cmd.Text, t.InputID, tombstones); changed {
				cmd.Text = rText
			}
			if rTitle, changed := RedactForgottenSpans(cmd.Title, t.InputID, tombstones); changed {
				cmd.Title = rTitle
			}
			if len(cmd.EditedArguments) > 0 {
				if rArgs, changed := RedactForgottenJSON(cmd.EditedArguments, t.InputID, tombstones); changed {
					cmd.EditedArguments = rArgs
				}
			}
			cmds[i] = cmd
		}
		t.Commands = cmds
	}
	return t
}

func trimWorkingMemoryToBudget(wm nori.WorkingMemory, maxBytes int) nori.WorkingMemory {
	if maxBytes <= 0 || WorkingMemoryBytes(wm) <= maxBytes {
		return wm
	}
	// First drop oldest items until within budget.
	for len(wm.Items) > 0 && WorkingMemoryBytes(wm) > maxBytes {
		wm.Items = wm.Items[1:]
	}
	// If gist alone still exceeds maxBytes, clip gist safely on a UTF-8 boundary.
	if len(wm.Gist) > maxBytes {
		wm.Gist = clipUTF8(wm.Gist, maxBytes)
	}
	return wm
}

func decodeModelJSON(resp nori.ModelResponse, dst any) error {
	if len(resp.ToolCalls) > 0 && len(resp.ToolCalls[0].Arguments) > 0 {
		if err := json.Unmarshal(resp.ToolCalls[0].Arguments, dst); err == nil {
			return nil
		}
	}
	raw := strings.TrimSpace(resp.Text)
	if raw == "" {
		return errors.New("empty structured JSON response")
	}
	if strings.HasPrefix(raw, "```") {
		if nl := strings.IndexByte(raw, '\n'); nl >= 0 {
			raw = raw[nl+1:]
		}
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "```")
		raw = strings.TrimSpace(raw)
	}
	if err := json.Unmarshal([]byte(raw), dst); err == nil {
		return nil
	}
	start := strings.IndexByte(raw, '{')
	end := strings.LastIndexByte(raw, '}')
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(raw[start:end+1]), dst); err == nil {
			return nil
		}
	}
	return fmt.Errorf("invalid structured JSON response")
}
