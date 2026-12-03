package conversation

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

const (
	maxRecentHistoryMessages = 40
	recentDailyLogDays       = 7
	recentDailyLogLimit      = 30
	outboxLaneKey            = "outbox"
	minHeartbeatInterval     = 50 * time.Millisecond
)

// Runner executes multi-conversation outer turns with per-conversation leasing,
// audience-scoped memory recall, fail-open advisory context providers, outer
// tool dispatch, atomic turn settlement + outbox enqueue, and conversation promotion.
type Runner struct {
	cfg Config

	mu           sync.RWMutex
	taskCommands TaskCommandHandler
}

// NewRunner constructs a conversation Runner with normalized defaults.
func NewRunner(cfg Config) *Runner {
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	if cfg.ContextTimeout <= 0 {
		cfg.ContextTimeout = DefaultContextTimeout
	}
	if cfg.MaxDirectToolRounds <= 0 {
		cfg.MaxDirectToolRounds = defaultMaxDirectToolRounds
	}
	if cfg.Extensions == nil && len(cfg.Surface.Extensions) > 0 {
		cfg.Extensions = extensions.NewRegistry(cfg.Surface.Extensions...)
	}
	if cfg.Permissions == nil && cfg.Store != nil {
		cfg.Permissions = permissions.NewService(cfg.Store, cfg.Clock)
	}
	r := &Runner{
		cfg:          cfg,
		taskCommands: cfg.TaskCommands,
	}
	if r.taskCommands == nil {
		r.taskCommands = &defaultTaskCommandHandler{runner: r}
	}
	return r
}

// SetTaskCommandHandler injects a TaskCommandHandler (such as *task.Runner)
// without introducing circular package imports. Passing nil restores the
// built-in default handler.
func (r *Runner) SetTaskCommandHandler(h TaskCommandHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h == nil {
		r.taskCommands = &defaultTaskCommandHandler{runner: r}
		return
	}
	r.taskCommands = h
}

func (r *Runner) getTaskCommandHandler() TaskCommandHandler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.taskCommands
}

func (r *Runner) now() time.Time {
	return r.cfg.Clock().UTC()
}

func (r *Runner) newID(prefix string) string {
	if r.cfg.IDGen != nil {
		if id := strings.TrimSpace(r.cfg.IDGen()); nori.ValidID(id) {
			return id
		}
	}
	return prefix + "_" + uuid.NewString()
}

func prefixedID(prefix, id string) string {
	candidate := prefix + id
	if len(candidate) <= nori.MaxIDLength && nori.ValidID(candidate) {
		return candidate
	}
	sum := sha256.Sum256([]byte(candidate))
	return prefix + hex.EncodeToString(sum[:16])
}

func convRecordKey(conversationID, itemID string) string {
	return conversationID + "/" + itemID
}

// EnsureConversation loads an existing conversation or creates it if absent.
// For private conversations, it enforces single-actor OwnerActorID == scope.ActorID
// (unless scope.IsAdmin is true).
func (r *Runner) EnsureConversation(ctx context.Context, scope nori.Scope, audience nori.Audience) (nori.Conversation, error) {
	if err := scope.Validate(); err != nil {
		return nori.Conversation{}, err
	}
	if !nori.ValidID(scope.ConversationID) {
		return nori.Conversation{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, scope.ConversationID)
	}
	if audience == "" {
		audience = scope.EffectiveAudience()
	}
	if !audience.Valid() {
		return nori.Conversation{}, fmt.Errorf("%w: audience %q", nori.ErrInvalidID, audience)
	}

	var conv nori.Conversation
	err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		conv, err = r.ensureConversationTx(ctx, tx, scope, audience, r.now())
		return err
	})
	if err != nil {
		return nori.Conversation{}, err
	}
	return conv, nil
}

func (r *Runner) ensureConversationTx(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	audience nori.Audience,
	now time.Time,
) (nori.Conversation, error) {
	rec, err := tx.GetRecord(ctx, store.KindConversation, scope.ConversationID)
	if err == nil {
		var existing nori.Conversation
		if err := json.Unmarshal(rec.Payload, &existing); err != nil {
			return nori.Conversation{}, fmt.Errorf("conversation: decode conversation %q: %w", scope.ConversationID, err)
		}
		existing.Revision = rec.Revision
		if existing.Audience == nori.AudiencePrivate {
			if !scope.IsAdmin && (existing.OwnerActorID == "" || scope.ActorID == "" || scope.ActorID != existing.OwnerActorID) {
				return nori.Conversation{}, nori.ErrUnauthorized
			}
		}
		if audience != "" && existing.Audience != audience {
			if existing.Audience == nori.AudiencePrivate {
				return nori.Conversation{}, nori.ErrUnauthorized
			}
			return nori.Conversation{}, nori.ErrConflict
		}
		return existing, nil
	}
	if !errors.Is(err, nori.ErrNotFound) {
		return nori.Conversation{}, err
	}

	if audience == nori.AudiencePrivate && scope.ActorID == "" && !scope.IsAdmin {
		return nori.Conversation{}, fmt.Errorf("%w: actor_id is required for private conversation", nori.ErrUnauthorized)
	}

	conv := nori.Conversation{
		NamespaceID: scope.NamespaceID,
		AgentID:     scope.AgentID,
		ID:          scope.ConversationID,
		Audience:    audience,
		Status:      nori.ConversationActive,
		Revision:    1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if audience == nori.AudiencePrivate {
		conv.OwnerActorID = scope.ActorID
	}
	payload, err := json.Marshal(conv)
	if err != nil {
		return nori.Conversation{}, fmt.Errorf("conversation: encode conversation: %w", err)
	}
	stored, err := tx.PutRecord(ctx, store.Record{
		NamespaceID:   scope.NamespaceID,
		AgentID:       scope.AgentID,
		Kind:          store.KindConversation,
		Key:           conv.ID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: scope.ActorID,
		Payload:       payload,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, store.PutRecordOpts{CreateOnly: true})
	if err != nil {
		return nori.Conversation{}, err
	}
	conv.Revision = stored.Revision
	conv.CreatedAt = stored.CreatedAt
	conv.UpdatedAt = stored.UpdatedAt
	return conv, nil
}

func (r *Runner) bumpConversationRevisionTx(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	conv nori.Conversation,
	now time.Time,
) error {
	next := conv
	next.Revision = conv.Revision + 1
	next.UpdatedAt = now
	payload, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("conversation: encode conversation bump: %w", err)
	}
	_, err = tx.PutRecord(ctx, store.Record{
		NamespaceID:   scope.NamespaceID,
		AgentID:       scope.AgentID,
		Kind:          store.KindConversation,
		Key:           conv.ID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: scope.ActorID,
		Payload:       payload,
		CreatedAt:     conv.CreatedAt,
		UpdatedAt:     now,
	}, store.PutRecordOpts{ExpectedRevision: conv.Revision})
	return err
}

func validateModelOverride(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 128 {
		return "", fmt.Errorf("%w: model_override exceeds maximum length", nori.ErrInvalidID)
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b <= 0x20 || b == 0x7f {
			return "", fmt.Errorf("%w: model_override contains invalid control or whitespace character", nori.ErrInvalidID)
		}
	}
	return trimmed, nil
}

func validateReactionEmoji(raw string) (string, error) {
	emoji := strings.TrimSpace(raw)
	if emoji == "" || len(emoji) > 32 {
		return "", fmt.Errorf("%w: emoji must be between 1 and 32 bytes", nori.ErrInvalidID)
	}
	for i := 0; i < len(emoji); i++ {
		b := emoji[i]
		if b < 0x20 || b == 0x7f {
			return "", fmt.Errorf("%w: emoji contains invalid control character", nori.ErrInvalidID)
		}
	}
	return emoji, nil
}

// EnqueueInput validates scope and IDs, ensures the conversation exists with
// matching audience and private ownership, and in ONE atomic RLS transaction
// persists Input, pending Turn, user Message, turn.queued event, and lane wake.
func (r *Runner) EnqueueInput(ctx context.Context, scope nori.Scope, audience nori.Audience, input nori.Input) (nori.Turn, error) {
	if err := scope.Validate(); err != nil {
		return nori.Turn{}, err
	}
	convID := scope.ConversationID
	if convID == "" {
		convID = input.ConversationID
	}
	if !nori.ValidID(convID) {
		return nori.Turn{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, convID)
	}
	if !scope.IsAdmin && scope.ActorID != "" && input.ActorID != "" && input.ActorID != scope.ActorID {
		return nori.Turn{}, nori.ErrUnauthorized
	}
	actorID := input.ActorID
	if actorID == "" {
		actorID = scope.ActorID
	}
	if actorID != "" && !nori.ValidID(actorID) {
		return nori.Turn{}, fmt.Errorf("%w: actor_id %q", nori.ErrInvalidID, actorID)
	}
	actorName := input.ActorName
	if actorName == "" {
		actorName = scope.ActorName
	}
	if audience == "" {
		audience = scope.EffectiveAudience()
	}
	if !audience.Valid() {
		return nori.Turn{}, fmt.Errorf("%w: audience %q", nori.ErrInvalidID, audience)
	}

	txScope := scope
	txScope.ConversationID = convID
	if txScope.ActorID == "" {
		txScope.ActorID = actorID
	}
	txScope.ActorName = actorName
	txScope.Audience = audience

	now := r.now()
	if input.ID == "" {
		if input.IdempotencyKey != "" {
			sum := sha256.Sum256([]byte(convID + "\x00" + input.IdempotencyKey))
			input.ID = "in_" + hex.EncodeToString(sum[:16])
		} else {
			input.ID = r.newID("in")
		}
	}
	if !nori.ValidID(input.ID) {
		return nori.Turn{}, fmt.Errorf("%w: input_id %q", nori.ErrInvalidID, input.ID)
	}
	input.NamespaceID = txScope.NamespaceID
	input.AgentID = txScope.AgentID
	input.ConversationID = convID
	input.ActorID = actorID
	input.ActorName = actorName
	modelOverride, err := validateModelOverride(input.ModelOverride)
	if err != nil {
		return nori.Turn{}, err
	}
	input.ModelOverride = modelOverride
	input.Parts = cloneParts(input.Parts)
	input.Attachments = cloneAttachments(input.Attachments)
	input.Metadata = cloneValidJSON(input.Metadata)
	if input.Kind == "" {
		input.Kind = "user"
	}
	switch input.Kind {
	case "user", "task_notification", "work_request", "intro", "reaction":
	default:
		return nori.Turn{}, fmt.Errorf("%w: unsupported input kind %q", nori.ErrInvalidID, input.Kind)
	}
	if input.Priority == "" {
		input.Priority = "normal"
	}
	if input.CreatedAt.IsZero() {
		input.CreatedAt = now
	} else {
		input.CreatedAt = input.CreatedAt.UTC()
	}

	persistUserMsg := input.Kind != "intro" && input.Kind != "reaction"

	const maxEnqueueAttempts = 8
	var turn nori.Turn
	var lastErr error
	for attempt := 0; attempt < maxEnqueueAttempts; attempt++ {
		bumpingConv := false
		lastErr = r.cfg.Store.WithTx(ctx, txScope, func(tx store.Tx) error {
			conv, err := r.ensureConversationTx(ctx, tx, txScope, audience, now)
			if err != nil {
				return err
			}
			if conv.Audience == nori.AudiencePrivate && !scope.IsAdmin && (conv.OwnerActorID == "" || actorID == "" || actorID != conv.OwnerActorID) {
				return nori.ErrUnauthorized
			}
			if conv.Status == nori.ConversationArchived {
				return nori.ErrConflict
			}

			// Idempotency key check: if an input with the same IdempotencyKey already
			// created a turn in this conversation, return the existing turn.
			if input.IdempotencyKey != "" {
				inRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
					Kind:      store.KindInput,
					KeyPrefix: convID + "/",
				})
				if err != nil {
					return err
				}
				for _, rec := range inRecs {
					var existingIn nori.Input
					if err := json.Unmarshal(rec.Payload, &existingIn); err != nil {
						continue
					}
					if existingIn.IdempotencyKey == input.IdempotencyKey {
						tRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
							Kind:      store.KindTurn,
							KeyPrefix: convID + "/",
						})
						if err != nil {
							return err
						}
						for _, tr := range tRecs {
							var existingTurn nori.Turn
							if err := json.Unmarshal(tr.Payload, &existingTurn); err != nil {
								continue
							}
							if existingTurn.InputID == existingIn.ID {
								turn = existingTurn
								return nil
							}
						}
					}
				}
			}

			// Row-lock and bump conversation revision so first-visit EnsureIntroduction
			// and concurrent user turns serialize atomically under Read Committed.
			bumpingConv = true
			if err := r.bumpConversationRevisionTx(ctx, tx, txScope, conv, now); err != nil {
				return err
			}
			bumpingConv = false

			inPayload, err := json.Marshal(input)
			if err != nil {
				return fmt.Errorf("conversation: encode input: %w", err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   txScope.NamespaceID,
				AgentID:       txScope.AgentID,
				Kind:          store.KindInput,
				Key:           convRecordKey(convID, input.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: actorID,
				Payload:       inPayload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}

			turnID := r.newID("turn")
			var userMsg nori.Message
			if persistUserMsg {
				userMsg = nori.Message{
					ID:             r.newID("msg"),
					TurnID:         turnID,
					ConversationID: convID,
					ActorID:        actorID,
					ActorName:      actorName,
					Role:           nori.RoleUser,
					Text:           input.Text,
					Parts:          cloneParts(input.Parts),
					Attachments:    cloneAttachments(input.Attachments),
					Metadata:       cloneValidJSON(input.Metadata),
					Status:         nori.MessageCompleted,
					CreatedAt:      now,
				}
			}

			turn = nori.Turn{
				ID:             turnID,
				InputID:        input.ID,
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				ActorID:        actorID,
				ActorName:      actorName,
				Status:         nori.TurnPending,
				UserMessageID:  userMsg.ID,
				ModelOverride:  input.ModelOverride,
				CreatedAt:      now,
			}
			turnPayload, err := json.Marshal(turn)
			if err != nil {
				return fmt.Errorf("conversation: encode turn: %w", err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   txScope.NamespaceID,
				AgentID:       txScope.AgentID,
				Kind:          store.KindTurn,
				Key:           convRecordKey(convID, turn.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: actorID,
				Payload:       turnPayload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}

			if persistUserMsg {
				msgPayload, err := json.Marshal(userMsg)
				if err != nil {
					return fmt.Errorf("conversation: encode user message: %w", err)
				}
				if _, err := tx.PutRecord(ctx, store.Record{
					NamespaceID:   txScope.NamespaceID,
					AgentID:       txScope.AgentID,
					Kind:          store.KindMessage,
					Key:           convRecordKey(convID, userMsg.ID),
					Visibility:    nori.VisibilityAgentShared,
					SourceActorID: actorID,
					Payload:       msgPayload,
					CreatedAt:     now,
					UpdatedAt:     now,
				}, store.PutRecordOpts{CreateOnly: true}); err != nil {
					return err
				}
			}

			evMap := map[string]any{
				"turn_id":         turn.ID,
				"input_id":        input.ID,
				"conversation_id": convID,
				"actor_id":        actorID,
			}
			if persistUserMsg && userMsg.ID != "" {
				evMap["user_message_id"] = userMsg.ID
				if len(userMsg.Attachments) > 0 {
					evMap["attachments"] = userMsg.Attachments
				}
				if len(userMsg.Metadata) > 0 {
					evMap["metadata"] = userMsg.Metadata
				}
			}
			evPayload, err := json.Marshal(evMap)
			if err != nil {
				return fmt.Errorf("conversation: encode turn.queued payload: %w", err)
			}
			if _, err := tx.AppendEvent(ctx, nori.Event{
				ID:             r.newID("evt"),
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				TurnID:         turn.ID,
				Kind:           "turn.queued",
				Payload:        evPayload,
				CreatedAt:      now,
			}); err != nil {
				return err
			}

			return tx.ScheduleWake(ctx, nori.ConversationLane(convID), now, now, "turn_queued")
		})
		if lastErr == nil {
			return turn, nil
		}
		if errors.Is(lastErr, nori.ErrConflict) && bumpingConv && attempt+1 < maxEnqueueAttempts {
			continue
		}
		break
	}
	err = lastErr
	if err != nil {
		if errors.Is(err, nori.ErrConflict) && input.IdempotencyKey != "" {
			if existing, ok, lookupErr := r.findTurnByIdempotencyKey(ctx, txScope, convID, input.ID, input.IdempotencyKey); lookupErr == nil && ok {
				return existing, nil
			}
		}
		return nori.Turn{}, err
	}
	return turn, nil
}

func (r *Runner) findTurnByIdempotencyKey(ctx context.Context, scope nori.Scope, convID, inputID, idempotencyKey string) (nori.Turn, bool, error) {
	var found nori.Turn
	var ok bool
	err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		matchedInputID := ""
		if rec, err := tx.GetRecord(ctx, store.KindInput, convRecordKey(convID, inputID)); err == nil {
			var existingIn nori.Input
			if err := json.Unmarshal(rec.Payload, &existingIn); err == nil && existingIn.IdempotencyKey == idempotencyKey {
				matchedInputID = existingIn.ID
			}
		}
		if matchedInputID == "" {
			inRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
				Kind:      store.KindInput,
				KeyPrefix: convID + "/",
			})
			if err != nil {
				return err
			}
			for _, rec := range inRecs {
				var existingIn nori.Input
				if err := json.Unmarshal(rec.Payload, &existingIn); err != nil {
					continue
				}
				if existingIn.IdempotencyKey == idempotencyKey {
					matchedInputID = existingIn.ID
					break
				}
			}
		}
		if matchedInputID == "" {
			return nil
		}
		tRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind:      store.KindTurn,
			KeyPrefix: convID + "/",
		})
		if err != nil {
			return err
		}
		for _, tr := range tRecs {
			var existingTurn nori.Turn
			if err := json.Unmarshal(tr.Payload, &existingTurn); err != nil {
				continue
			}
			if existingTurn.InputID == matchedInputID {
				found = existingTurn
				ok = true
				return nil
			}
		}
		return nil
	})
	return found, ok, err
}

var errConversationArchived = errors.New("conversation: archived")

// EnsureIntroduction atomically ensures the conversation exists and enqueues a
// single silent first-visit introduction turn if and only if the conversation
// has zero messages, zero inputs, and zero turns and is not archived.
func (r *Runner) EnsureIntroduction(ctx context.Context, scope nori.Scope, audience nori.Audience, prompt string) (bool, error) {
	if err := scope.Validate(); err != nil {
		return false, err
	}
	convID := strings.TrimSpace(scope.ConversationID)
	if !nori.ValidID(convID) {
		return false, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, scope.ConversationID)
	}
	if audience == "" {
		audience = scope.EffectiveAudience()
	}
	if !audience.Valid() {
		return false, fmt.Errorf("%w: audience %q", nori.ErrInvalidID, audience)
	}

	txScope := scope
	txScope.ConversationID = convID
	txScope.Audience = audience

	idemKey := "intro_" + convID
	sum := sha256.Sum256([]byte(convID + "\x00" + idemKey))
	inputID := "in_" + hex.EncodeToString(sum[:16])
	introPrompt := strings.TrimSpace(prompt)

	const maxIntroAttempts = 8
	for attempt := 0; attempt < maxIntroAttempts; attempt++ {
		now := r.now()
		created := false
		creatingIntro := false

		err := r.cfg.Store.WithTx(ctx, txScope, func(tx store.Tx) error {
			conv, err := r.ensureConversationTx(ctx, tx, txScope, audience, now)
			if err != nil {
				return err
			}
			if conv.Audience == nori.AudiencePrivate && !scope.IsAdmin && (conv.OwnerActorID == "" || txScope.ActorID == "" || txScope.ActorID != conv.OwnerActorID) {
				return nori.ErrUnauthorized
			}
			if conv.Status == nori.ConversationArchived {
				return nil
			}

			isEmpty := func() (bool, error) {
				msgRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
					Kind:      store.KindMessage,
					KeyPrefix: convID + "/",
					Limit:     1,
				})
				if err != nil {
					return false, err
				}
				if len(msgRecs) > 0 {
					return false, nil
				}
				inRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
					Kind:      store.KindInput,
					KeyPrefix: convID + "/",
					Limit:     1,
				})
				if err != nil {
					return false, err
				}
				if len(inRecs) > 0 {
					return false, nil
				}
				turnRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
					Kind:      store.KindTurn,
					KeyPrefix: convID + "/",
					Limit:     1,
				})
				if err != nil {
					return false, err
				}
				return len(turnRecs) == 0, nil
			}

			// Fast-path check before taking the conversation row lock.
			empty, err := isEmpty()
			if err != nil || !empty {
				return err
			}

			// Row-lock and bump conversation revision so a concurrent EnqueueInput or
			// PostAssistantMessage cannot commit a first message in parallel under Read Committed.
			if err := r.bumpConversationRevisionTx(ctx, tx, txScope, conv, now); err != nil {
				return err
			}

			// Re-verify emptiness after acquiring the row lock.
			empty, err = isEmpty()
			if err != nil || !empty {
				return err
			}

			actorID := txScope.ActorID
			if actorID == "" && conv.Audience == nori.AudiencePrivate {
				actorID = conv.OwnerActorID
			}

			input := nori.Input{
				ID:             inputID,
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				ActorID:        actorID,
				ActorName:      txScope.ActorName,
				Kind:           "intro",
				Text:           introPrompt,
				IdempotencyKey: idemKey,
				Priority:       "normal",
				CreatedAt:      now,
			}
			inPayload, err := json.Marshal(input)
			if err != nil {
				return fmt.Errorf("conversation: encode intro input: %w", err)
			}

			creatingIntro = true
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   txScope.NamespaceID,
				AgentID:       txScope.AgentID,
				Kind:          store.KindInput,
				Key:           convRecordKey(convID, input.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: actorID,
				Payload:       inPayload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}

			turn := nori.Turn{
				ID:             r.newID("turn"),
				InputID:        input.ID,
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				ActorID:        actorID,
				ActorName:      txScope.ActorName,
				Status:         nori.TurnPending,
				CreatedAt:      now,
			}
			turnPayload, err := json.Marshal(turn)
			if err != nil {
				return fmt.Errorf("conversation: encode intro turn: %w", err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   txScope.NamespaceID,
				AgentID:       txScope.AgentID,
				Kind:          store.KindTurn,
				Key:           convRecordKey(convID, turn.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: actorID,
				Payload:       turnPayload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}

			evPayload, err := json.Marshal(map[string]any{
				"turn_id":         turn.ID,
				"input_id":        input.ID,
				"conversation_id": convID,
				"actor_id":        actorID,
				"kind":            "intro",
			})
			if err != nil {
				return fmt.Errorf("conversation: encode intro turn.queued payload: %w", err)
			}
			if _, err := tx.AppendEvent(ctx, nori.Event{
				ID:             r.newID("evt"),
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				TurnID:         turn.ID,
				Kind:           "turn.queued",
				Payload:        evPayload,
				CreatedAt:      now,
			}); err != nil {
				return err
			}

			if err := tx.ScheduleWake(ctx, nori.ConversationLane(convID), now, now, "turn_queued"); err != nil {
				return err
			}
			created = true
			return nil
		})
		if err == nil {
			return created, nil
		}
		if errors.Is(err, nori.ErrConflict) {
			if creatingIntro {
				return false, nil
			}
			if attempt+1 < maxIntroAttempts {
				continue
			}
		}
		return false, err
	}
	return false, nori.ErrConflict
}

// EnqueueReactionWake atomically coalesces a user emoji reaction into an
// existing pending unconsumed reaction turn for messageID, or enqueues a new
// silent reaction wake turn (with no visible RoleUser message) and schedules a
// conversation lane wake.
func (r *Runner) EnqueueReactionWake(ctx context.Context, scope nori.Scope, audience nori.Audience, messageID, emoji, excerpt string) (nori.Turn, error) {
	if err := scope.Validate(); err != nil {
		return nori.Turn{}, err
	}
	convID := strings.TrimSpace(scope.ConversationID)
	if !nori.ValidID(convID) {
		return nori.Turn{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, scope.ConversationID)
	}
	messageID = strings.TrimSpace(messageID)
	if !nori.ValidID(messageID) {
		return nori.Turn{}, fmt.Errorf("%w: message_id %q", nori.ErrInvalidID, messageID)
	}
	emoji, err := validateReactionEmoji(emoji)
	if err != nil {
		return nori.Turn{}, err
	}
	if audience == "" {
		audience = scope.EffectiveAudience()
	}
	if !audience.Valid() {
		return nori.Turn{}, fmt.Errorf("%w: audience %q", nori.ErrInvalidID, audience)
	}

	txScope := scope
	txScope.ConversationID = convID
	txScope.Audience = audience

	clippedExcerpt := clipReactionExcerpt(strings.TrimSpace(excerpt), 140)

	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		now := r.now()
		var turn nori.Turn
		coalescing := false

		err := r.cfg.Store.WithTx(ctx, txScope, func(tx store.Tx) error {
			conv, err := r.ensureConversationTx(ctx, tx, txScope, audience, now)
			if err != nil {
				return err
			}
			if conv.Audience == nori.AudiencePrivate && !scope.IsAdmin && (conv.OwnerActorID == "" || txScope.ActorID == "" || txScope.ActorID != conv.OwnerActorID) {
				return nori.ErrUnauthorized
			}
			if conv.Status == nori.ConversationArchived {
				return errConversationArchived
			}

			actorID := txScope.ActorID
			if actorID == "" && conv.Audience == nori.AudiencePrivate {
				actorID = conv.OwnerActorID
			}

			// Prefer the stored message text over caller-supplied excerpt whenever the
			// referenced message exists so a caller cannot spoof assistant text.
			effectiveExcerpt := clippedExcerpt
			if msgRec, gErr := tx.GetRecord(ctx, store.KindMessage, convRecordKey(convID, messageID)); gErr == nil {
				var targetMsg nori.Message
				if json.Unmarshal(msgRec.Payload, &targetMsg) == nil {
					effectiveExcerpt = clipReactionExcerpt(strings.TrimSpace(targetMsg.Text), 140)
				}
			} else if !errors.Is(gErr, nori.ErrNotFound) {
				return gErr
			}

			type pendingTurnEntry struct {
				turn nori.Turn
				rec  store.Record
			}
			turnRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
				Kind:      store.KindTurn,
				KeyPrefix: convID + "/",
			})
			if err != nil {
				return err
			}
			pendingByInputID := make(map[string]pendingTurnEntry)
			for _, rec := range turnRecs {
				var t nori.Turn
				if err := json.Unmarshal(rec.Payload, &t); err != nil {
					continue
				}
				if t.Status == nori.TurnPending && t.InputID != "" {
					pendingByInputID[t.InputID] = pendingTurnEntry{turn: t, rec: rec}
				}
			}

			if len(pendingByInputID) > 0 {
				inRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
					Kind:      store.KindInput,
					KeyPrefix: convID + "/",
				})
				if err != nil {
					return err
				}
				type reactionCandidate struct {
					input nori.Input
					rec   store.Record
					meta  map[string]any
					turn  pendingTurnEntry
				}
				var matched *reactionCandidate
				for _, rec := range inRecs {
					var existing nori.Input
					if err := json.Unmarshal(rec.Payload, &existing); err != nil {
						continue
					}
					if existing.Kind != "reaction" {
						continue
					}
					pt, ok := pendingByInputID[existing.ID]
					if !ok {
						continue
					}
					if conv.Audience == nori.AudienceShared {
						if actorID == "" || existing.ActorID == "" || existing.ActorID != actorID {
							continue
						}
					}
					var meta map[string]any
					if len(bytes.TrimSpace(existing.Metadata)) == 0 || json.Unmarshal(existing.Metadata, &meta) != nil || meta == nil {
						continue
					}
					if rmID, _ := meta["reaction_message_id"].(string); strings.TrimSpace(rmID) != messageID {
						continue
					}
					if matched == nil || existing.CreatedAt.After(matched.input.CreatedAt) ||
						(existing.CreatedAt.Equal(matched.input.CreatedAt) && existing.ID > matched.input.ID) {
						cand := reactionCandidate{
							input: existing,
							rec:   rec,
							meta:  meta,
							turn:  pt,
						}
						matched = &cand
					}
				}

				if matched != nil {
					coalescing = true
					finalExcerpt := effectiveExcerpt
					if finalExcerpt == "" {
						if prev, ok := matched.meta["excerpt"].(string); ok {
							finalExcerpt = prev
						}
					}
					matched.meta["reaction_message_id"] = messageID
					matched.meta["emoji"] = emoji
					matched.meta["excerpt"] = finalExcerpt
					matched.meta["updated_at"] = now.UTC().Format(time.RFC3339Nano)

					metaRaw, err := json.Marshal(matched.meta)
					if err != nil {
						return fmt.Errorf("conversation: encode coalesced reaction metadata: %w", err)
					}
					matched.input.Text = formatReactionInputText(messageID, emoji, finalExcerpt)
					matched.input.Metadata = metaRaw

					inPayload, err := json.Marshal(matched.input)
					if err != nil {
						return fmt.Errorf("conversation: encode coalesced reaction input: %w", err)
					}
					if _, err := tx.PutRecord(ctx, store.Record{
						NamespaceID:   txScope.NamespaceID,
						AgentID:       txScope.AgentID,
						Kind:          store.KindInput,
						Key:           matched.rec.Key,
						Visibility:    nori.VisibilityAgentShared,
						SourceActorID: matched.rec.SourceActorID,
						Payload:       inPayload,
						CreatedAt:     matched.rec.CreatedAt,
						UpdatedAt:     now,
					}, store.PutRecordOpts{ExpectedRevision: matched.rec.Revision}); err != nil {
						return err
					}
					// CAS-fence the pending turn record so coalescing never races with
					// a concurrent worker claiming the turn as TurnRunning.
					if _, err := tx.PutRecord(ctx, store.Record{
						NamespaceID:   txScope.NamespaceID,
						AgentID:       txScope.AgentID,
						Kind:          store.KindTurn,
						Key:           matched.turn.rec.Key,
						Visibility:    nori.VisibilityAgentShared,
						SourceActorID: matched.turn.rec.SourceActorID,
						Payload:       matched.turn.rec.Payload,
						CreatedAt:     matched.turn.rec.CreatedAt,
						UpdatedAt:     now,
					}, store.PutRecordOpts{ExpectedRevision: matched.turn.rec.Revision}); err != nil {
						return err
					}
					if err := tx.ScheduleWake(ctx, nori.ConversationLane(convID), now, now, "reaction_coalesced"); err != nil {
						return err
					}
					turn = matched.turn.turn
					return nil
				}
			}

			metaRaw, err := json.Marshal(map[string]any{
				"reaction_message_id": messageID,
				"emoji":               emoji,
				"excerpt":             effectiveExcerpt,
				"updated_at":          now.UTC().Format(time.RFC3339Nano),
			})
			if err != nil {
				return fmt.Errorf("conversation: encode reaction metadata: %w", err)
			}
			input := nori.Input{
				ID:             r.newID("in"),
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				ActorID:        actorID,
				ActorName:      txScope.ActorName,
				Kind:           "reaction",
				Text:           formatReactionInputText(messageID, emoji, effectiveExcerpt),
				Metadata:       metaRaw,
				Priority:       "normal",
				CreatedAt:      now,
			}
			inPayload, err := json.Marshal(input)
			if err != nil {
				return fmt.Errorf("conversation: encode reaction input: %w", err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   txScope.NamespaceID,
				AgentID:       txScope.AgentID,
				Kind:          store.KindInput,
				Key:           convRecordKey(convID, input.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: actorID,
				Payload:       inPayload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}

			turn = nori.Turn{
				ID:             r.newID("turn"),
				InputID:        input.ID,
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				ActorID:        actorID,
				ActorName:      txScope.ActorName,
				Status:         nori.TurnPending,
				CreatedAt:      now,
			}
			turnPayload, err := json.Marshal(turn)
			if err != nil {
				return fmt.Errorf("conversation: encode reaction turn: %w", err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   txScope.NamespaceID,
				AgentID:       txScope.AgentID,
				Kind:          store.KindTurn,
				Key:           convRecordKey(convID, turn.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: actorID,
				Payload:       turnPayload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}

			evPayload, err := json.Marshal(map[string]any{
				"turn_id":             turn.ID,
				"input_id":            input.ID,
				"conversation_id":     convID,
				"actor_id":            actorID,
				"kind":                "reaction",
				"reaction_message_id": messageID,
				"emoji":               emoji,
			})
			if err != nil {
				return fmt.Errorf("conversation: encode reaction turn.queued payload: %w", err)
			}
			if _, err := tx.AppendEvent(ctx, nori.Event{
				ID:             r.newID("evt"),
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				TurnID:         turn.ID,
				Kind:           "turn.queued",
				Payload:        evPayload,
				CreatedAt:      now,
			}); err != nil {
				return err
			}

			return tx.ScheduleWake(ctx, nori.ConversationLane(convID), now, now, "turn_queued")
		})
		if err == nil {
			return turn, nil
		}
		if errors.Is(err, errConversationArchived) {
			return nori.Turn{}, nori.ErrConflict
		}
		if errors.Is(err, nori.ErrConflict) && (coalescing || attempt == 0) && attempt+1 < maxAttempts {
			continue
		}
		return nori.Turn{}, err
	}
	return nori.Turn{}, nori.ErrConflict
}

// RunLane executes one pending (or crash-recovered running) turn on laneKey
// ("conv:<conversationID>") under an already-held leaseToken.
// Returns (true, nil) when a turn was processed, (false, nil) when no pending
// turns remain and the lane wake was cleared.
func (r *Runner) RunLane(ctx context.Context, scope nori.Scope, laneKey, leaseToken string) (bool, error) {
	if err := scope.Validate(); err != nil {
		return false, err
	}
	if !strings.HasPrefix(laneKey, "conv:") {
		return false, fmt.Errorf("%w: lane_key %q must have conv: prefix", nori.ErrInvalidID, laneKey)
	}
	convID := strings.TrimPrefix(laneKey, "conv:")
	if !nori.ValidID(convID) {
		return false, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, convID)
	}
	if r.cfg.Surface.ModelResolver == nil {
		return false, errors.New("conversation: surface.ModelResolver is required")
	}
	if r.cfg.Guard == nil {
		return false, errors.New("conversation: llmguard.Guard is required")
	}

	laneScope := nori.Scope{
		NamespaceID:    scope.NamespaceID,
		AgentID:        scope.AgentID,
		ConversationID: convID,
		ActorID:        scope.ActorID,
		ActorName:      scope.ActorName,
		Audience:       scope.Audience,
		IsAdmin:        scope.IsAdmin,
	}

	var (
		conv          nori.Conversation
		turn          nori.Turn
		turnFound     bool
		turnRevision  int64
		input         nori.Input
		recentHistory []nori.Message
		turnInputIDs  map[string]string
		activeTasks   []nori.TaskRun
	)

	// Step 1: Verify lease, claim earliest pending or crash-recovered running turn,
	// and snapshot conversation state.
	err := r.cfg.Store.WithTx(ctx, laneScope, func(tx store.Tx) error {
		now := r.now()
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}

		convRec, err := tx.GetRecord(ctx, store.KindConversation, convID)
		if errors.Is(err, nori.ErrNotFound) {
			return tx.ClearWake(ctx, laneKey)
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(convRec.Payload, &conv); err != nil {
			return fmt.Errorf("conversation: decode conversation %q: %w", convID, err)
		}
		conv.Revision = convRec.Revision

		turnRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind:      store.KindTurn,
			KeyPrefix: convID + "/",
		})
		if err != nil {
			return err
		}
		type turnEntry struct {
			turn nori.Turn
			rev  int64
		}
		turnInputIDs = make(map[string]string, len(turnRecs))
		var candidates []turnEntry
		for _, rec := range turnRecs {
			var t nori.Turn
			if err := json.Unmarshal(rec.Payload, &t); err != nil {
				return fmt.Errorf("conversation: decode turn %q: %w", rec.Key, err)
			}
			if t.ID != "" && t.InputID != "" {
				turnInputIDs[t.ID] = t.InputID
			}
			if t.Status == nori.TurnPending || t.Status == nori.TurnRunning {
				candidates = append(candidates, turnEntry{turn: t, rev: rec.Revision})
			}
		}
		if len(candidates) == 0 {
			return tx.ClearWake(ctx, laneKey)
		}
		slices.SortFunc(candidates, func(a, b turnEntry) int {
			if !a.turn.CreatedAt.Equal(b.turn.CreatedAt) {
				if a.turn.CreatedAt.Before(b.turn.CreatedAt) {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.turn.ID, b.turn.ID)
		})

		selected := candidates[0]
		turn = selected.turn
		turnRevision = selected.rev
		turnFound = true

		if turn.Status == nori.TurnPending {
			turn.Status = nori.TurnRunning
			payload, err := json.Marshal(turn)
			if err != nil {
				return fmt.Errorf("conversation: encode running turn: %w", err)
			}
			stored, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   laneScope.NamespaceID,
				AgentID:       laneScope.AgentID,
				Kind:          store.KindTurn,
				Key:           convRecordKey(convID, turn.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: turn.ActorID,
				Payload:       payload,
				CreatedAt:     turn.CreatedAt,
				UpdatedAt:     now,
			}, store.PutRecordOpts{ExpectedRevision: turnRevision})
			if err != nil {
				return err
			}
			turnRevision = stored.Revision

			evPayload, _ := json.Marshal(map[string]any{
				"turn_id":         turn.ID,
				"conversation_id": convID,
				"actor_id":        turn.ActorID,
			})
			if _, err := tx.AppendEvent(ctx, nori.Event{
				ID:             r.newID("evt"),
				NamespaceID:    laneScope.NamespaceID,
				AgentID:        laneScope.AgentID,
				ConversationID: convID,
				TurnID:         turn.ID,
				Kind:           "turn.started",
				Payload:        evPayload,
				CreatedAt:      now,
			}); err != nil {
				return err
			}
		}

		inRec, err := tx.GetRecord(ctx, store.KindInput, convRecordKey(convID, turn.InputID))
		if err == nil {
			if err := json.Unmarshal(inRec.Payload, &input); err != nil {
				return fmt.Errorf("conversation: decode input %q: %w", turn.InputID, err)
			}
		} else if !errors.Is(err, nori.ErrNotFound) {
			return err
		}

		msgRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind:      store.KindMessage,
			KeyPrefix: convID + "/",
		})
		if err != nil {
			return err
		}
		for _, rec := range msgRecs {
			var msg nori.Message
			if err := json.Unmarshal(rec.Payload, &msg); err != nil {
				return fmt.Errorf("conversation: decode message %q: %w", rec.Key, err)
			}
			// Exclude messages belonging to the currently executing turn so
			// CurrentInput is not duplicated in RecentHistory.
			if msg.TurnID == turn.ID {
				continue
			}
			recentHistory = append(recentHistory, msg)
		}
		slices.SortFunc(recentHistory, func(a, b nori.Message) int {
			if !a.CreatedAt.Equal(b.CreatedAt) {
				if a.CreatedAt.Before(b.CreatedAt) {
					return -1
				}
				return 1
			}
			if a.TurnID != "" && a.TurnID == b.TurnID && a.Role != b.Role {
				if a.Role == nori.RoleUser {
					return -1
				}
				if b.Role == nori.RoleUser {
					return 1
				}
			}
			return cmp.Compare(a.ID, b.ID)
		})
		if len(recentHistory) > maxRecentHistoryMessages {
			recentHistory = recentHistory[len(recentHistory)-maxRecentHistoryMessages:]
		}

		taskRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindTask})
		if err != nil {
			return err
		}
		for _, rec := range taskRecs {
			var tr nori.TaskRun
			if err := json.Unmarshal(rec.Payload, &tr); err != nil {
				return fmt.Errorf("conversation: decode task %q: %w", rec.Key, err)
			}
			if tr.Origin.ConversationID != convID {
				continue
			}
			if !tr.Status.IsActive() {
				continue
			}
			tr.Revision = rec.Revision
			activeTasks = append(activeTasks, tr)
		}
		slices.SortFunc(activeTasks, func(a, b nori.TaskRun) int {
			return cmp.Compare(a.ID, b.ID)
		})

		return nil
	})
	if err != nil {
		return false, err
	}
	if !turnFound {
		return false, nil
	}

	// Step 2: Load audience-scoped memory, daily logs, working memory, and skills.
	convAudience := conv.Audience
	if !convAudience.Valid() {
		convAudience = nori.AudiencePrivate
	}
	actorID := turn.ActorID
	if convAudience == nori.AudiencePrivate && conv.OwnerActorID != "" {
		actorID = conv.OwnerActorID
	}
	actorName := turn.ActorName
	if actorName == "" {
		actorName = input.ActorName
	}

	// Strict non-admin turn scope guarantees RLS never leaks actor_private
	// memories across actors or into shared conversations.
	turnScope := nori.Scope{
		NamespaceID:    laneScope.NamespaceID,
		AgentID:        laneScope.AgentID,
		ConversationID: convID,
		ActorID:        actorID,
		ActorName:      actorName,
		Audience:       convAudience,
		IsAdmin:        false,
	}

	var (
		coreMemories  []nori.CoreMemory
		dailyLogs     []nori.DailyLogEntry
		workingMemory *nori.WorkingMemory
		tombstones    []nori.MemoryTombstone
		enabledSkills []nori.Skill
	)
	if r.cfg.Memory != nil {
		coreMemories, err = r.cfg.Memory.ListCoreMemories(ctx, turnScope, convAudience)
		if err != nil {
			return false, err
		}
		fromDate := r.now().AddDate(0, 0, -recentDailyLogDays).Format("2006-01-02")
		dailyLogs, err = r.cfg.Memory.ListDailyLogs(ctx, turnScope, convAudience, fromDate, "", recentDailyLogLimit)
		if err != nil {
			return false, err
		}
		workingMemory, err = r.cfg.Memory.GetWorkingMemory(ctx, turnScope, convID)
		if err != nil {
			return false, err
		}
		tombstones, err = r.cfg.Memory.ListMemoryTombstones(ctx, turnScope, convAudience)
		if err != nil {
			return false, err
		}
		if len(tombstones) > 0 {
			workingMemory, _ = memory.ScrubWorkingMemory(workingMemory, tombstones)
			if len(dailyLogs) > 0 {
				filteredLogs := make([]nori.DailyLogEntry, 0, len(dailyLogs))
				for _, dl := range dailyLogs {
					matched := false
					for _, tomb := range tombstones {
						if memory.MatchesDailyLogEntry(tomb, dl) {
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
		}
	}
	if r.cfg.Skills != nil {
		enabledSkills, err = r.cfg.Skills.List(ctx, turnScope, true)
		if err != nil {
			return false, err
		}
	}

	promptHistory := recentHistory
	if len(tombstones) > 0 && len(recentHistory) > 0 {
		promptHistory = make([]nori.Message, len(recentHistory))
		for i, msg := range recentHistory {
			srcInputID := turnInputIDs[msg.TurnID]
			if redacted, changed := memory.RedactForgottenSpans(msg.Text, srcInputID, tombstones); changed {
				msg.Text = redacted
			}
			if len(msg.Parts) > 0 {
				parts := make([]json.RawMessage, len(msg.Parts))
				for j, part := range msg.Parts {
					if rPart, changed := memory.RedactForgottenJSON(part, srcInputID, tombstones); changed {
						parts[j] = rPart
					} else {
						parts[j] = part
					}
				}
				msg.Parts = parts
			}
			promptHistory[i] = msg
		}
	}

	// Step 3: Resolve advisory ContextProviders under ContextTimeout (fail-open).
	advisory := r.resolveAdvisoryContext(ctx, nori.ContextRequest{
		Scope:    turnScope,
		Audience: convAudience,
		Input:    input,
		Now:      r.now(),
	})

	// Step 4: Build prompt and invoke model through llmguard.
	modelOverride := strings.TrimSpace(input.ModelOverride)
	if modelOverride == "" {
		modelOverride = strings.TrimSpace(turn.ModelOverride)
	}
	resolved, err := r.cfg.Surface.ModelResolver.ResolveModel(ctx, nori.ModelTarget{
		NamespaceID:    turnScope.NamespaceID,
		AgentID:        turnScope.AgentID,
		ActorID:        turnScope.ActorID,
		ConversationID: convID,
		Scope:          nori.ScopeOuter,
		ModelOverride:  modelOverride,
	})
	if err != nil {
		return false, err
	}

	promptMessages := prompts.BuildConversationMessages(prompts.ConversationPromptInput{
		Surface:         r.cfg.Surface,
		Scope:           turnScope,
		Audience:        convAudience,
		Now:             r.now(),
		ModelName:       resolved.Model,
		CoreMemories:    coreMemories,
		DailyLogs:       dailyLogs,
		WorkingMemory:   workingMemory,
		ActiveTasks:     activeTasks,
		RecentHistory:   promptHistory,
		AdvisoryContext: advisory,
		Skills:          enabledSkills,
		CurrentInput:    input,
	})

	untrustedTurn := input.Kind == "task_notification" || input.Kind == "intro" || input.Kind == "reaction"
	var (
		outerTools   []nori.ToolSpec
		directByName map[string]nori.ExtensionTool
	)
	if !untrustedTurn {
		var directTools []nori.ExtensionTool
		if r.cfg.Extensions != nil {
			resolvedExts, extErr := r.cfg.Extensions.ResolveTools(ctx, turnScope)
			if extErr != nil {
				return false, extErr
			}
			coreNames := coreConversationToolNames()
			directByName = make(map[string]nori.ExtensionTool)
			for _, et := range resolvedExts {
				if !et.DirectTurnEligible() {
					continue
				}
				if coreNames[et.Spec.Name] {
					continue
				}
				directTools = append(directTools, et)
				directByName[et.Spec.Name] = et
			}
		}
		outerTools = prompts.ConversationToolsWithDirect(directTools)
	}

	modelReq := nori.ModelRequest{
		Scope:    nori.ScopeOuter,
		Model:    resolved.Model,
		Messages: promptMessages,
		Tools:    outerTools,
		Stream:   true,
		Metadata: map[string]string{
			"turn_id":         turn.ID,
			"conversation_id": convID,
		},
	}

	sanitizer := newStreamDeltaSanitizer(r.cfg.Surface.Formatting, untrustedTurn)
	var (
		deltaMu     sync.Mutex
		deltaSeq    int64
		deltaOffset int
	)
	emitEphemeralDelta := func(text string) {
		if text == "" || r.cfg.EphemeralStream == nil || ctx.Err() != nil {
			return
		}
		deltaMu.Lock()
		deltaSeq++
		seq := deltaSeq
		offset := deltaOffset
		deltaOffset += len(text)
		deltaMu.Unlock()

		payload, err := json.Marshal(map[string]any{
			"turn_id":         turn.ID,
			"conversation_id": convID,
			"delta":           text,
			"seq":             seq,
			"offset":          offset,
		})
		if err != nil {
			return
		}
		r.cfg.EphemeralStream.Publish(nori.Event{
			Seq:            0,
			ID:             r.newID("evt"),
			NamespaceID:    turnScope.NamespaceID,
			AgentID:        turnScope.AgentID,
			ConversationID: convID,
			TurnID:         turn.ID,
			Kind:           "token.delta",
			Payload:        payload,
			CreatedAt:      r.now(),
		})
	}
	onDelta := func(delta nori.ModelStreamDelta) {
		if ctx.Err() != nil {
			return
		}
		if delta.TextDelta != "" {
			emitEphemeralDelta(sanitizer.Push(delta.TextDelta))
		}
		if delta.Done {
			emitEphemeralDelta(sanitizer.Flush())
		}
	}

	var (
		collectedParts []json.RawMessage
		allToolCalls   []nori.ModelToolCall
		txToolCalls    []nori.ModelToolCall
		replyText      string
		tainted        bool
	)
	if input.Kind == "task_notification" && len(input.Parts) > 0 {
		collectedParts = appendValidParts(collectedParts, input.Parts)
	}

	workingMessages := make([]nori.ChatMessage, len(promptMessages))
	copy(workingMessages, promptMessages)

	stopHeartbeat := r.startLeaseHeartbeat(ctx, turnScope, laneKey, leaseToken)
	defer stopHeartbeat()

	var modelErr error
	for round := 0; round < r.cfg.MaxDirectToolRounds; round++ {
		step := round + 1
		roundReq := modelReq
		roundReq.Messages = workingMessages
		roundReq.Tools = outerTools

		sanitizer.Reset()
		var resp nori.ModelResponse
		resp, modelErr = r.cfg.Guard.Execute(ctx, turnScope, resolved, roundReq, r.cfg.Surface.QuotaGate, onDelta)
		if modelErr != nil {
			break
		}
		emitEphemeralDelta(sanitizer.Flush())

		if untrustedTurn || len(resp.ToolCalls) == 0 {
			replyText = resp.Text
			break
		}

		// Deterministically normalize call IDs.
		normalizedCalls := make([]nori.ModelToolCall, len(resp.ToolCalls))
		hasDirectCall := false
		for i, tc := range resp.ToolCalls {
			if strings.TrimSpace(tc.ID) == "" {
				tc.ID = fmt.Sprintf("call_%d_%d", step, i+1)
			}
			normalizedCalls[i] = tc
			if _, isDirect := directByName[tc.Name]; isDirect {
				hasDirectCall = true
			}
		}

		if !hasDirectCall {
			allToolCalls = append(allToolCalls, normalizedCalls...)
			txToolCalls = append(txToolCalls, normalizedCalls...)
			replyText = resp.Text
			break
		}

		// Execute DirectTurn extension tools inline under verified lane lease.
		if err := r.verifyAndRenewLaneLease(ctx, turnScope, laneKey, leaseToken); err != nil {
			stopHeartbeat()
			return false, err
		}

		allToolCalls = append(allToolCalls, normalizedCalls...)
		workingMessages = append(workingMessages, nori.ChatMessage{
			Role:      nori.RoleAssistant,
			Content:   resp.Text,
			ToolCalls: normalizedCalls,
		})

		for _, tc := range normalizedCalls {
			extTool, isDirect := directByName[tc.Name]
			if !isDirect {
				txToolCalls = append(txToolCalls, tc)
				receipt, _ := json.Marshal(map[string]string{
					"status": "accepted",
					"action": tc.Name,
				})
				workingMessages = append(workingMessages, nori.ChatMessage{
					Role:       nori.RoleTool,
					Name:       tc.Name,
					ToolCallID: tc.ID,
					Content:    string(receipt),
				})
				continue
			}

			// Defense-in-depth: never execute non-eligible tools inline.
			if !extTool.DirectTurnEligible() {
				errBody, _ := json.Marshal(map[string]any{
					"error": "tool is not eligible for direct execution; use dispatch",
					"tool":  tc.Name,
				})
				workingMessages = append(workingMessages, nori.ChatMessage{
					Role:       nori.RoleTool,
					Name:       tc.Name,
					ToolCallID: tc.ID,
					Content:    string(errBody),
				})
				continue
			}

			decision, permErr := r.evaluateDirectPermission(ctx, turnScope, extTool, turn.ID, tc.ID, step, tc.Arguments, tainted)
			if permErr != nil {
				stopHeartbeat()
				return false, permErr
			}
			if decision == permissions.DecisionDeny {
				errBody, _ := json.Marshal(map[string]any{
					"error": "permission denied",
					"tool":  tc.Name,
				})
				workingMessages = append(workingMessages, nori.ChatMessage{
					Role:       nori.RoleTool,
					Name:       tc.Name,
					ToolCallID: tc.ID,
					Content:    string(errBody),
				})
				continue
			}
			if decision == permissions.DecisionAsk {
				errBody, _ := json.Marshal(map[string]any{
					"error": "approval required; use dispatch for background execution",
					"tool":  tc.Name,
				})
				workingMessages = append(workingMessages, nori.ChatMessage{
					Role:       nori.RoleTool,
					Name:       tc.Name,
					ToolCallID: tc.ID,
					Content:    string(errBody),
				})
				continue
			}

			callCtx := nori.ToolCallContext{
				Scope:       turnScope,
				TaskID:      turn.ID,
				Step:        step,
				CallID:      tc.ID,
				EffectClass: extTool.EffectClass,
				Tainted:     tainted,
				Now:         r.now(),
			}
			rec, invErr := extensions.InvokeDurable(ctx, r.cfg.Store, callCtx, extTool, tc.Arguments, false)
			if ctx.Err() != nil {
				stopHeartbeat()
				return false, ctx.Err()
			}
			if errors.Is(invErr, nori.ErrTaintedActionBlocked) {
				errBody, _ := json.Marshal(map[string]any{
					"error": invErr.Error(),
					"code":  "tainted_action_blocked",
				})
				workingMessages = append(workingMessages, nori.ChatMessage{
					Role:       nori.RoleTool,
					Name:       tc.Name,
					ToolCallID: tc.ID,
					Content:    string(errBody),
				})
				continue
			}
			if invErr != nil {
				errBody, _ := json.Marshal(map[string]any{
					"error":        invErr.Error(),
					"operation_id": rec.IdempotencyKey,
				})
				workingMessages = append(workingMessages, nori.ChatMessage{
					Role:       nori.RoleTool,
					Name:       tc.Name,
					ToolCallID: tc.ID,
					Content:    string(errBody),
				})
				continue
			}

			if extTool.UntrustedOutput && rec.Status == nori.ToolCallSucceeded {
				tainted = true
			}
			if rec.Status == nori.ToolCallSucceeded && len(rec.Parts) > 0 {
				collectedParts = appendValidParts(collectedParts, rec.Parts)
			}
			workingMessages = append(workingMessages, formatDirectToolRecordMessage(tc.ID, tc.Name, rec))
		}

		if round+1 >= r.cfg.MaxDirectToolRounds {
			finalReq := modelReq
			finalReq.Messages = workingMessages
			finalReq.Tools = nil
			sanitizer.Reset()
			finalResp, finalErr := r.cfg.Guard.Execute(ctx, turnScope, resolved, finalReq, r.cfg.Surface.QuotaGate, onDelta)
			if finalErr != nil {
				modelErr = finalErr
				break
			}
			emitEphemeralDelta(sanitizer.Flush())
			replyText = finalResp.Text
		}
	}
	stopHeartbeat()
	if modelErr != nil {
		if shouldSettleTurnFailed(ctx, modelErr) {
			if settleErr := r.settleFailedTurn(ctx, turnScope, laneKey, leaseToken, turn, turnRevision, modelErr); settleErr != nil {
				return false, settleErr
			}
			return true, nil
		}
		return false, modelErr
	}

	toolCalls := allToolCalls
	if untrustedTurn {
		toolCalls = nil
		txToolCalls = nil
	}

	// Step 5: Execute memory outer tools (remember, forget) after verifying lease.
	var succeededMemoryTools []string
	if r.cfg.Memory != nil && len(txToolCalls) > 0 {
		if err := r.verifyAndRenewLaneLease(ctx, turnScope, laneKey, leaseToken); err != nil {
			return false, err
		}
		succeededMemoryTools = r.executeMemoryToolCalls(ctx, turnScope, convAudience, turn, txToolCalls)
	}

	// Step 6: Extract host-formatted parts (if configured), verify/renew lease,
	// and settle turn + task commands + assistant message + turn.completed event
	// + nori_outbox row in ONE atomic RLS transaction.
	replyText = strings.TrimSpace(replyText)
	if r.cfg.Surface.Formatting.ExtractParts != nil {
		cleaned, extracted := r.cfg.Surface.Formatting.ExtractParts(replyText)
		replyText = strings.TrimSpace(cleaned)
		collectedParts = appendValidParts(collectedParts, extracted)
	}
	needFallbackAck := !untrustedTurn && replyText == "" && len(txToolCalls) > 0 && !onlyReactToolCalls(txToolCalls)
	cmdHandler := r.getTaskCommandHandler()

	err = r.cfg.Store.WithTx(ctx, turnScope, func(tx store.Tx) error {
		now := r.now()
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		if _, err := tx.RenewLease(ctx, laneKey, leaseToken, now, r.cfg.LeaseTTL); err != nil {
			return err
		}

		// Reload latest turn revision to guard against concurrent settlement.
		curTurnRec, err := tx.GetRecord(ctx, store.KindTurn, convRecordKey(convID, turn.ID))
		if err != nil {
			return err
		}
		var curTurn nori.Turn
		if err := json.Unmarshal(curTurnRec.Payload, &curTurn); err != nil {
			return fmt.Errorf("conversation: decode turn %q: %w", turn.ID, err)
		}
		if curTurn.Status == nori.TurnCompleted || curTurn.Status == nori.TurnFailed || curTurn.Status == nori.TurnCancelled {
			return nil
		}

		commands, err := r.executeTxToolCalls(ctx, tx, cmdHandler, turnScope, convAudience, curTurn, input, txToolCalls, now)
		if err != nil {
			return err
		}

		// Compute fallback ack strictly from tool calls that actually succeeded
		// so we never claim work started when dispatch/steer/stop failed validation.
		settledReply := replyText
		if needFallbackAck {
			succeededTools := make([]string, 0, len(commands)+len(succeededMemoryTools))
			for _, cmd := range commands {
				if name := taskCommandToolName(cmd.Kind); name != "" {
					succeededTools = append(succeededTools, name)
				}
			}
			succeededTools = append(succeededTools, succeededMemoryTools...)
			if len(succeededTools) > 0 {
				settledReply = r.fallbackToolAck(succeededTools)
			}
		}

		runID := resolveAssistantRunID(commands, input.Metadata)
		resultIDs := extractAssistantResultIDs(collectedParts, input.Metadata)
		quietReaction := input.Kind == "reaction" &&
			settledReply == "" &&
			len(toolCalls) == 0 &&
			len(commands) == 0 &&
			len(collectedParts) == 0

		assistantMsgID := ""
		if !quietReaction {
			assistantMsgID = prefixedID("msg_asst_", curTurn.ID)
			assistantMsg := nori.Message{
				ID:             assistantMsgID,
				TurnID:         curTurn.ID,
				ConversationID: convID,
				ActorID:        turnScope.AgentID,
				Role:           nori.RoleAssistant,
				Text:           settledReply,
				Parts:          cloneParts(collectedParts),
				RunID:          runID,
				ResultIDs:      resultIDs,
				Status:         nori.MessageCompleted,
				CreatedAt:      now,
			}
			asstPayload, err := json.Marshal(assistantMsg)
			if err != nil {
				return fmt.Errorf("conversation: encode assistant message: %w", err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   turnScope.NamespaceID,
				AgentID:       turnScope.AgentID,
				Kind:          store.KindMessage,
				Key:           convRecordKey(convID, assistantMsgID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: curTurn.ActorID,
				Payload:       asstPayload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{}); err != nil {
				return err
			}
		}

		settledAt := now
		curTurn.Status = nori.TurnCompleted
		curTurn.AssistantMessageID = assistantMsgID
		curTurn.ReplyText = settledReply
		curTurn.Parts = cloneParts(collectedParts)
		curTurn.ToolCalls = toolCalls
		curTurn.Commands = commands
		curTurn.SettledAt = &settledAt

		turnPayload, err := json.Marshal(curTurn)
		if err != nil {
			return fmt.Errorf("conversation: encode settled turn: %w", err)
		}
		if _, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   turnScope.NamespaceID,
			AgentID:       turnScope.AgentID,
			Kind:          store.KindTurn,
			Key:           convRecordKey(convID, curTurn.ID),
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: curTurn.ActorID,
			Payload:       turnPayload,
			CreatedAt:     curTurn.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: curTurnRec.Revision}); err != nil {
			return err
		}

		completedPayloadMap := map[string]any{
			"turn_id":              curTurn.ID,
			"conversation_id":      convID,
			"actor_id":             curTurn.ActorID,
			"assistant_message_id": assistantMsgID,
			"reply_text":           settledReply,
			"commands":             commands,
		}
		if len(collectedParts) > 0 {
			completedPayloadMap["parts"] = collectedParts
		}
		if runID != "" {
			completedPayloadMap["run_id"] = runID
		}
		if len(resultIDs) > 0 {
			completedPayloadMap["result_ids"] = resultIDs
		}
		completedPayload, err := json.Marshal(completedPayloadMap)
		if err != nil {
			return fmt.Errorf("conversation: encode turn.completed payload: %w", err)
		}
		if _, err := tx.AppendEvent(ctx, nori.Event{
			ID:             r.newID("evt"),
			NamespaceID:    turnScope.NamespaceID,
			AgentID:        turnScope.AgentID,
			ConversationID: convID,
			TurnID:         curTurn.ID,
			Kind:           "turn.completed",
			Payload:        completedPayload,
			CreatedAt:      now,
		}); err != nil {
			return err
		}

		outboxPayloadMap := map[string]any{
			"turn_id":         curTurn.ID,
			"conversation_id": convID,
			"actor_id":        curTurn.ActorID,
			"reply_text":      settledReply,
			"commands":        commands,
		}
		if len(collectedParts) > 0 {
			outboxPayloadMap["parts"] = collectedParts
		}
		outboxPayload, err := json.Marshal(outboxPayloadMap)
		if err != nil {
			return fmt.Errorf("conversation: encode outbox payload: %w", err)
		}
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:             prefixedID("outbox_", curTurn.ID),
			NamespaceID:    turnScope.NamespaceID,
			AgentID:        turnScope.AgentID,
			ConversationID: convID,
			TurnID:         curTurn.ID,
			Kind:           "turn.settled",
			Payload:        outboxPayload,
			AvailableAt:    now,
			CreatedAt:      now,
		}); err != nil {
			return err
		}
		if len(r.cfg.Surface.TurnObservers) > 0 {
			if err := tx.ScheduleWake(ctx, outboxLaneKey, now, now, "turn_settled"); err != nil {
				return err
			}
		}

		return r.updateLaneWakeTx(ctx, tx, convID, laneKey, curTurn.ID, now)
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

// ExecuteTurnSync enqueues an input, acquires the conversation lane lease,
// runs pending turns until the enqueued turn settles, releases the lease,
// and returns the settled Turn.
func (r *Runner) ExecuteTurnSync(ctx context.Context, scope nori.Scope, audience nori.Audience, input nori.Input, workerID string) (nori.Turn, error) {
	if strings.TrimSpace(workerID) == "" {
		workerID = "sync-worker"
	}
	turn, err := r.EnqueueInput(ctx, scope, audience, input)
	if err != nil {
		return nori.Turn{}, err
	}

	convID := turn.ConversationID
	laneKey := nori.ConversationLane(convID)
	runScope := scope
	runScope.ConversationID = convID
	if runScope.ActorID == "" {
		runScope.ActorID = turn.ActorID
	}
	if runScope.Audience == "" {
		runScope.Audience = audience
	}

	var lease nori.Lease
	err = r.cfg.Store.WithTx(ctx, runScope, func(tx store.Tx) error {
		var err error
		lease, err = tx.AcquireLease(ctx, laneKey, workerID, r.now(), r.cfg.LeaseTTL)
		return err
	})
	if err != nil {
		return nori.Turn{}, err
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = r.cfg.Store.WithTx(relCtx, runScope, func(tx store.Tx) error {
			return tx.ReleaseLease(relCtx, laneKey, lease.Token)
		})
	}()

	for {
		processed, err := r.RunLane(ctx, runScope, laneKey, lease.Token)
		if err != nil {
			return nori.Turn{}, err
		}
		var latest nori.Turn
		err = r.cfg.Store.WithTx(ctx, runScope, func(tx store.Tx) error {
			rec, err := tx.GetRecord(ctx, store.KindTurn, convRecordKey(convID, turn.ID))
			if err != nil {
				return err
			}
			return json.Unmarshal(rec.Payload, &latest)
		})
		if err != nil {
			return nori.Turn{}, err
		}
		if latest.Status == nori.TurnCompleted || latest.Status == nori.TurnFailed || latest.Status == nori.TurnCancelled {
			return latest, nil
		}
		if !processed {
			return latest, nil
		}
	}
}

// PromoteConversation acquires conv:<fromConvID>'s lease, atomically re-parents
// all non-terminal TaskRuns whose Origin.ConversationID == fromConvID to toConvID,
// archives fromConvID, emits a conversation.promoted event, and releases the lease.
func (r *Runner) PromoteConversation(ctx context.Context, scope nori.Scope, fromConvID, toConvID, workerID string) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if !nori.ValidID(fromConvID) {
		return fmt.Errorf("%w: from_conversation_id %q", nori.ErrInvalidID, fromConvID)
	}
	if !nori.ValidID(toConvID) {
		return fmt.Errorf("%w: to_conversation_id %q", nori.ErrInvalidID, toConvID)
	}
	if fromConvID == toConvID {
		return fmt.Errorf("%w: from and to conversation IDs must differ", nori.ErrInvalidID)
	}
	if strings.TrimSpace(workerID) == "" {
		workerID = "promote-worker"
	}

	laneKey := nori.ConversationLane(fromConvID)
	var lease nori.Lease
	err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		lease, err = tx.AcquireLease(ctx, laneKey, workerID, r.now(), r.cfg.LeaseTTL)
		return err
	})
	if err != nil {
		return err
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = r.cfg.Store.WithTx(relCtx, scope, func(tx store.Tx) error {
			return tx.ReleaseLease(relCtx, laneKey, lease.Token)
		})
	}()

	return r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		now := r.now()
		if _, err := tx.VerifyLease(ctx, laneKey, lease.Token, now); err != nil {
			return err
		}

		fromRec, err := tx.GetRecord(ctx, store.KindConversation, fromConvID)
		if err != nil {
			return err
		}
		var fromConv nori.Conversation
		if err := json.Unmarshal(fromRec.Payload, &fromConv); err != nil {
			return fmt.Errorf("conversation: decode conversation %q: %w", fromConvID, err)
		}
		if fromConv.Audience == nori.AudiencePrivate && !scope.IsAdmin && (fromConv.OwnerActorID == "" || scope.ActorID == "" || scope.ActorID != fromConv.OwnerActorID) {
			return nori.ErrUnauthorized
		}

		// Ensure destination conversation exists with compatible ownership.
		toScope := scope
		toScope.ConversationID = toConvID
		if toScope.ActorID == "" && fromConv.OwnerActorID != "" {
			toScope.ActorID = fromConv.OwnerActorID
		}
		if _, err := r.ensureConversationTx(ctx, tx, toScope, fromConv.Audience, now); err != nil {
			return err
		}

		taskRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindTask})
		if err != nil {
			return err
		}
		var reparented []string
		for _, rec := range taskRecs {
			var tr nori.TaskRun
			if err := json.Unmarshal(rec.Payload, &tr); err != nil {
				return fmt.Errorf("conversation: decode task %q: %w", rec.Key, err)
			}
			if tr.Origin.ConversationID != fromConvID || tr.Status.IsTerminal() {
				continue
			}
			tr.Origin.ConversationID = toConvID
			tr.Revision = rec.Revision + 1
			tr.UpdatedAt = now
			payload, err := json.Marshal(tr)
			if err != nil {
				return fmt.Errorf("conversation: encode reparented task %q: %w", tr.ID, err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   scope.NamespaceID,
				AgentID:       scope.AgentID,
				Kind:          store.KindTask,
				Key:           rec.Key,
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: rec.SourceActorID,
				Payload:       payload,
				CreatedAt:     rec.CreatedAt,
				UpdatedAt:     now,
			}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); err != nil {
				return err
			}
			reparented = append(reparented, tr.ID)
		}
		slices.Sort(reparented)

		fromConv.Status = nori.ConversationArchived
		fromConv.Revision = fromRec.Revision + 1
		fromConv.UpdatedAt = now
		fromPayload, err := json.Marshal(fromConv)
		if err != nil {
			return fmt.Errorf("conversation: encode archived conversation: %w", err)
		}
		if _, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindConversation,
			Key:           fromConvID,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: fromRec.SourceActorID,
			Payload:       fromPayload,
			CreatedAt:     fromRec.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: fromRec.Revision}); err != nil {
			return err
		}

		if err := tx.ClearWake(ctx, laneKey); err != nil {
			return err
		}

		evPayload, err := json.Marshal(map[string]any{
			"from_conversation_id": fromConvID,
			"to_conversation_id":   toConvID,
			"reparented_task_ids":  reparented,
		})
		if err != nil {
			return fmt.Errorf("conversation: encode promoted payload: %w", err)
		}
		_, err = tx.AppendEvent(ctx, nori.Event{
			ID:             r.newID("evt"),
			NamespaceID:    scope.NamespaceID,
			AgentID:        scope.AgentID,
			ConversationID: toConvID,
			Kind:           "conversation.promoted",
			Payload:        evPayload,
			CreatedAt:      now,
		})
		return err
	})
}

func (r *Runner) resolveAdvisoryContext(ctx context.Context, req nori.ContextRequest) map[string]json.RawMessage {
	providers := r.cfg.Surface.ContextProviders
	if len(providers) == 0 {
		return nil
	}

	pCtx, cancel := context.WithTimeout(ctx, r.cfg.ContextTimeout)
	defer cancel()

	type result struct {
		name string
		raw  json.RawMessage
		ok   bool
	}
	ch := make(chan result, len(providers))

	for _, p := range providers {
		if p == nil {
			ch <- result{}
			continue
		}
		go func(prov nori.ContextProvider) {
			var res result
			defer func() {
				if rec := recover(); rec != nil {
					res.ok = false
				}
				ch <- res
			}()
			res.name = prov.Name()
			raw, err := prov.Provide(pCtx, req)
			if err != nil || len(raw) == 0 || !json.Valid(raw) {
				return
			}
			res.raw = raw
			res.ok = true
		}(p)
	}

	advisory := make(map[string]json.RawMessage)
	received := 0
	for received < len(providers) {
		select {
		case res := <-ch:
			received++
			if res.ok && res.name != "" {
				advisory[res.name] = res.raw
			}
		case <-pCtx.Done():
			// Drain any results that already arrived before returning fail-open.
			for {
				select {
				case res := <-ch:
					if res.ok && res.name != "" {
						advisory[res.name] = res.raw
					}
				default:
					if len(advisory) == 0 {
						return nil
					}
					return advisory
				}
			}
		}
	}
	if len(advisory) == 0 {
		return nil
	}
	return advisory
}

func (r *Runner) executeMemoryToolCalls(
	ctx context.Context,
	turnScope nori.Scope,
	audience nori.Audience,
	turn nori.Turn,
	calls []nori.ModelToolCall,
) []string {
	var succeeded []string
	for _, tc := range calls {
		switch tc.Name {
		case "remember":
			var args struct {
				Content          string `json:"content"`
				About            string `json:"about"`
				Section          string `json:"section"`
				Replaces         string `json:"replaces"`
				ReplacesID       string `json:"replaces_id"`
				Quote            string `json:"quote"`
				Pinned           *bool  `json:"pinned"`
				ExpectedRevision int64  `json:"expected_revision"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			replaces := strings.TrimSpace(args.ReplacesID)
			if replaces == "" {
				replaces = strings.TrimSpace(args.Replaces)
			}
			if _, err := r.cfg.Memory.Remember(ctx, turnScope, audience, memory.RememberRequest{
				Content:          args.Content,
				About:            args.About,
				Section:          args.Section,
				ReplacesID:       replaces,
				Quote:            args.Quote,
				SourceInputID:    turn.InputID,
				Pinned:           args.Pinned,
				ExpectedRevision: args.ExpectedRevision,
			}); err == nil {
				succeeded = append(succeeded, "remember")
			}
		case "forget":
			var args struct {
				MemoryID string `json:"memory_id"`
				ID       string `json:"id"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			memID := strings.TrimSpace(args.MemoryID)
			if memID == "" {
				memID = strings.TrimSpace(args.ID)
			}
			if memID == "" {
				continue
			}
			if err := r.cfg.Memory.Forget(ctx, turnScope, memID); err == nil {
				succeeded = append(succeeded, "forget")
			}
		}
	}
	return succeeded
}

func (r *Runner) executeTxToolCalls(
	ctx context.Context,
	tx store.Tx,
	handler TaskCommandHandler,
	turnScope nori.Scope,
	audience nori.Audience,
	turn nori.Turn,
	input nori.Input,
	calls []nori.ModelToolCall,
	now time.Time,
) ([]nori.TaskCommand, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	var commands []nori.TaskCommand

	attachmentsByID := make(map[string]nori.AttachmentMeta, len(input.Attachments))
	for _, a := range input.Attachments {
		attachmentsByID[a.ID] = a
	}

	for _, tc := range calls {
		switch tc.Name {
		case "dispatch":
			var args struct {
				Title       string   `json:"title"`
				Request     string   `json:"request"`
				For         string   `json:"for"`
				ForTaskID   string   `json:"for_task_id"`
				QuestionID  string   `json:"question_id"`
				Attachments []string `json:"attachments"`
				BudgetUSD   float64  `json:"budget_usd"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			forTaskID := strings.TrimSpace(args.ForTaskID)
			if forTaskID == "" {
				forTaskID = strings.TrimSpace(args.For)
			}
			var attached []nori.AttachmentMeta
			for _, id := range args.Attachments {
				if meta, ok := attachmentsByID[id]; ok {
					attached = append(attached, meta)
				}
			}
			if len(attached) == 0 && len(args.Attachments) == 0 && len(input.Attachments) > 0 {
				attached = input.Attachments
			}
			taskRun, err := handler.Dispatch(ctx, tx, turnScope, audience, turn, DispatchArgs{
				Title:       truncateTitle(args.Title),
				Request:     args.Request,
				ForTaskID:   forTaskID,
				QuestionID:  strings.TrimSpace(args.QuestionID),
				Attachments: attached,
				BudgetUSD:   args.BudgetUSD,
			})
			if err != nil {
				if isRecoverableToolErr(err) {
					continue
				}
				return nil, err
			}
			commands = append(commands, nori.TaskCommand{
				ID:         r.newID("cmd"),
				Kind:       nori.CmdDispatch,
				TaskID:     taskRun.ID,
				QuestionID: strings.TrimSpace(args.QuestionID),
				Text:       strings.TrimSpace(args.Request),
				Title:      taskRun.Title,
				ActorID:    turn.ActorID,
				Applied:    true,
				CreatedAt:  now,
			})

		case "steer":
			var args struct {
				TaskID    string `json:"task_id"`
				Text      string `json:"text"`
				Interrupt bool   `json:"interrupt"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			cmd, err := handler.Steer(ctx, tx, turnScope, strings.TrimSpace(args.TaskID), args.Text, args.Interrupt)
			if err != nil {
				if isRecoverableToolErr(err) {
					continue
				}
				return nil, err
			}
			commands = append(commands, cmd)

		case "answer":
			var args struct {
				TaskID     string `json:"task_id"`
				QuestionID string `json:"question_id"`
				Answer     string `json:"answer"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			cmd, err := handler.Answer(ctx, tx, turnScope, strings.TrimSpace(args.TaskID), strings.TrimSpace(args.QuestionID), args.Answer)
			if err != nil {
				if isRecoverableToolErr(err) {
					continue
				}
				return nil, err
			}
			commands = append(commands, cmd)

		case "stop":
			var args struct {
				TaskID string `json:"task_id"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			cmd, err := handler.Stop(ctx, tx, turnScope, strings.TrimSpace(args.TaskID))
			if err != nil {
				if isRecoverableToolErr(err) {
					continue
				}
				return nil, err
			}
			commands = append(commands, cmd)

		case "hold":
			var args struct {
				TaskID   string `json:"task_id"`
				Question string `json:"question"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			hold, err := handler.Hold(ctx, tx, turnScope, strings.TrimSpace(args.TaskID), args.Question)
			if err != nil {
				if isRecoverableToolErr(err) {
					continue
				}
				return nil, err
			}
			commands = append(commands, nori.TaskCommand{
				ID:        hold.ID,
				Kind:      nori.CmdHold,
				TaskID:    hold.TaskID,
				Text:      hold.Question,
				ActorID:   turn.ActorID,
				Applied:   true,
				CreatedAt: now,
			})

		case "react":
			var args struct {
				Emoji     string `json:"emoji"`
				MessageID string `json:"message_id"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			emoji := strings.TrimSpace(args.Emoji)
			if emoji == "" {
				continue
			}
			if err := r.applyReactionTx(ctx, tx, turnScope, turn, strings.TrimSpace(args.MessageID), emoji, now); err != nil {
				if isRecoverableToolErr(err) {
					continue
				}
				return nil, err
			}
		}
	}
	return commands, nil
}

func (r *Runner) applyReactionTx(
	ctx context.Context,
	tx store.Tx,
	turnScope nori.Scope,
	turn nori.Turn,
	messageID string,
	emoji string,
	now time.Time,
) error {
	var targetRec store.Record
	var found bool
	if messageID != "" {
		rec, err := tx.GetRecord(ctx, store.KindMessage, convRecordKey(turn.ConversationID, messageID))
		if err == nil {
			targetRec = rec
			found = true
		} else if !errors.Is(err, nori.ErrNotFound) {
			return err
		}
	}
	if !found {
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind:      store.KindMessage,
			KeyPrefix: turn.ConversationID + "/",
		})
		if err != nil {
			return err
		}
		for _, rec := range recs {
			var m nori.Message
			if err := json.Unmarshal(rec.Payload, &m); err != nil {
				continue
			}
			if m.TurnID == turn.ID && m.Role == nori.RoleUser {
				targetRec = rec
				found = true
				break
			}
		}
	}
	if !found {
		return nil
	}
	var msg nori.Message
	if err := json.Unmarshal(targetRec.Payload, &msg); err != nil {
		return err
	}
	msg.Reaction = &nori.MessageReaction{
		Emoji:     emoji,
		ActorID:   turnScope.AgentID,
		ActorRole: "assistant",
		UpdatedAt: now,
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if _, err := tx.PutRecord(ctx, store.Record{
		NamespaceID:   turnScope.NamespaceID,
		AgentID:       turnScope.AgentID,
		Kind:          store.KindMessage,
		Key:           targetRec.Key,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: targetRec.SourceActorID,
		Payload:       payload,
		CreatedAt:     targetRec.CreatedAt,
		UpdatedAt:     now,
	}, store.PutRecordOpts{ExpectedRevision: targetRec.Revision}); err != nil {
		return err
	}
	evPayload, _ := json.Marshal(map[string]any{
		"message_id": msg.ID,
		"emoji":      emoji,
		"turn_id":    turn.ID,
	})
	_, err = tx.AppendEvent(ctx, nori.Event{
		ID:             r.newID("evt"),
		NamespaceID:    turnScope.NamespaceID,
		AgentID:        turnScope.AgentID,
		ConversationID: turn.ConversationID,
		TurnID:         turn.ID,
		Kind:           "message.reaction",
		Payload:        evPayload,
		CreatedAt:      now,
	})
	return err
}

func (r *Runner) startLeaseHeartbeat(ctx context.Context, scope nori.Scope, laneKey, leaseToken string) func() {
	if r.cfg.LeaseTTL <= 0 {
		return func() {}
	}
	interval := r.cfg.LeaseTTL / 3
	if interval < minHeartbeatInterval {
		interval = minHeartbeatInterval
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
				_ = r.verifyAndRenewLaneLease(hbCtx, scope, laneKey, leaseToken)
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

func (r *Runner) verifyAndRenewLaneLease(ctx context.Context, scope nori.Scope, laneKey, leaseToken string) error {
	return r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		now := r.now()
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		_, err := tx.RenewLease(ctx, laneKey, leaseToken, now, r.cfg.LeaseTTL)
		return err
	})
}

func (r *Runner) settleFailedTurn(
	ctx context.Context,
	turnScope nori.Scope,
	laneKey, leaseToken string,
	turn nori.Turn,
	turnRevision int64,
	cause error,
) error {
	msgErr := &nori.MessageError{
		Code:      classifyErrorCode(cause),
		Message:   cause.Error(),
		Retryable: errors.Is(cause, nori.ErrRateLimited) || errors.Is(cause, nori.ErrCircuitOpen),
	}
	return r.cfg.Store.WithTx(ctx, turnScope, func(tx store.Tx) error {
		now := r.now()
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		curRec, err := tx.GetRecord(ctx, store.KindTurn, convRecordKey(turn.ConversationID, turn.ID))
		if err != nil {
			return err
		}
		var cur nori.Turn
		if err := json.Unmarshal(curRec.Payload, &cur); err != nil {
			return err
		}
		if cur.Status == nori.TurnCompleted || cur.Status == nori.TurnFailed || cur.Status == nori.TurnCancelled {
			return nil
		}
		settledAt := now
		cur.Status = nori.TurnFailed
		cur.Error = msgErr
		cur.SettledAt = &settledAt

		payload, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		if _, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   turnScope.NamespaceID,
			AgentID:       turnScope.AgentID,
			Kind:          store.KindTurn,
			Key:           curRec.Key,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: cur.ActorID,
			Payload:       payload,
			CreatedAt:     cur.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: curRec.Revision}); err != nil {
			return err
		}

		evPayload, _ := json.Marshal(map[string]any{
			"turn_id":         cur.ID,
			"conversation_id": cur.ConversationID,
			"error":           msgErr,
		})
		if _, err := tx.AppendEvent(ctx, nori.Event{
			ID:             r.newID("evt"),
			NamespaceID:    turnScope.NamespaceID,
			AgentID:        turnScope.AgentID,
			ConversationID: cur.ConversationID,
			TurnID:         cur.ID,
			Kind:           "turn.failed",
			Payload:        evPayload,
			CreatedAt:      now,
		}); err != nil {
			return err
		}

		outboxPayload, _ := json.Marshal(map[string]any{
			"turn_id":         cur.ID,
			"conversation_id": cur.ConversationID,
			"actor_id":        cur.ActorID,
			"reply_text":      "",
			"error":           msgErr,
		})
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:             prefixedID("outbox_", cur.ID),
			NamespaceID:    turnScope.NamespaceID,
			AgentID:        turnScope.AgentID,
			ConversationID: cur.ConversationID,
			TurnID:         cur.ID,
			Kind:           "turn.settled",
			Payload:        outboxPayload,
			AvailableAt:    now,
			CreatedAt:      now,
		}); err != nil {
			return err
		}
		if len(r.cfg.Surface.TurnObservers) > 0 {
			if err := tx.ScheduleWake(ctx, outboxLaneKey, now, now, "turn_settled"); err != nil {
				return err
			}
		}

		_ = turnRevision
		return r.updateLaneWakeTx(ctx, tx, cur.ConversationID, laneKey, cur.ID, now)
	})
}

func (r *Runner) updateLaneWakeTx(ctx context.Context, tx store.Tx, convID, laneKey, settledTurnID string, now time.Time) error {
	turnRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
		Kind:      store.KindTurn,
		KeyPrefix: convID + "/",
	})
	if err != nil {
		return err
	}
	remaining := 0
	for _, rec := range turnRecs {
		var t nori.Turn
		if err := json.Unmarshal(rec.Payload, &t); err != nil {
			continue
		}
		if t.ID == settledTurnID {
			continue
		}
		if t.Status == nori.TurnPending || t.Status == nori.TurnRunning {
			remaining++
		}
	}
	if remaining == 0 {
		return tx.ClearWake(ctx, laneKey)
	}
	return tx.ScheduleWake(ctx, laneKey, now, now, "pending_turns_remaining")
}

func shouldSettleTurnFailed(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var httpErr *llmguard.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode >= 400 && httpErr.StatusCode < 500 && httpErr.StatusCode != 429 {
		return true
	}
	return errors.Is(err, nori.ErrQuotaExceeded) ||
		errors.Is(err, nori.ErrBudgetExceeded) ||
		errors.Is(err, nori.ErrLiveCallBlocked)
}

func classifyErrorCode(err error) string {
	var httpErr *llmguard.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode >= 400 && httpErr.StatusCode < 500 {
		return fmt.Sprintf("http_%d", httpErr.StatusCode)
	}
	switch {
	case errors.Is(err, nori.ErrQuotaExceeded):
		return "quota_exceeded"
	case errors.Is(err, nori.ErrBudgetExceeded):
		return "budget_exceeded"
	case errors.Is(err, nori.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, nori.ErrCircuitOpen):
		return "circuit_open"
	case errors.Is(err, nori.ErrLiveCallBlocked):
		return "live_call_blocked"
	default:
		return "model_error"
	}
}

func isRecoverableToolErr(err error) bool {
	return errors.Is(err, nori.ErrNotFound) ||
		errors.Is(err, nori.ErrBusy) ||
		errors.Is(err, nori.ErrInvalidID) ||
		errors.Is(err, nori.ErrUnauthorized)
}

func onlyReactToolCalls(calls []nori.ModelToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, tc := range calls {
		if tc.Name != "react" {
			return false
		}
	}
	return true
}

const maxDispatchedTitleLen = 160

func truncateTitle(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxDispatchedTitleLen {
		return s
	}
	return strings.TrimSpace(string(runes[:maxDispatchedTitleLen]))
}

func taskCommandToolName(kind nori.TaskCommandKind) string {
	switch kind {
	case nori.CmdDispatch:
		return "dispatch"
	case nori.CmdSteer:
		return "steer"
	case nori.CmdAnswer:
		return "answer"
	case nori.CmdStop:
		return "stop"
	case nori.CmdHold:
		return "hold"
	default:
		return ""
	}
}

// fallbackToolAck returns a zero-cost, concise fallback acknowledgment when a
// model emits non-silent outer tool calls with empty text and those tool calls
// succeed. Hosts may override wording via Surface.Formatting.FallbackToolAck.
func (r *Runner) fallbackToolAck(toolNames []string) string {
	if r != nil && r.cfg.Surface.Formatting.FallbackToolAck != nil {
		if custom := strings.TrimSpace(r.cfg.Surface.Formatting.FallbackToolAck(toolNames)); custom != "" {
			return custom
		}
	}
	return defaultToolAck(toolNames)
}

func defaultToolAck(toolNames []string) string {
	var (
		dispatchCount int
		hasSteer      bool
		hasAnswer     bool
		hasStop       bool
		hasHold       bool
		hasRemember   bool
		hasForget     bool
	)
	for _, name := range toolNames {
		switch name {
		case "dispatch":
			dispatchCount++
		case "steer":
			hasSteer = true
		case "answer":
			hasAnswer = true
		case "stop":
			hasStop = true
		case "hold":
			hasHold = true
		case "remember":
			hasRemember = true
		case "forget":
			hasForget = true
		}
	}
	switch {
	case dispatchCount > 1:
		return "Starting those now."
	case dispatchCount == 1:
		return "Working on that now."
	case hasStop:
		return "Stopping that now."
	case hasSteer:
		return "Updating that now."
	case hasAnswer:
		return "Passing that along."
	case hasHold:
		return "Noted—checking that next."
	case hasRemember:
		return "Saved."
	case hasForget:
		return "Removed."
	default:
		return "Handling that now."
	}
}

// PostAssistantMessage atomically ensures the target conversation exists,
// appends an assistant Message (with optional opaque Parts and host
// FormattingConfig.ExtractParts extraction), and emits a message.created SSE
// event inside one RLS-scoped transaction.
func (r *Runner) PostAssistantMessage(
	ctx context.Context,
	scope nori.Scope,
	audience nori.Audience,
	text string,
	parts []json.RawMessage,
) (nori.Message, error) {
	if err := scope.Validate(); err != nil {
		return nori.Message{}, err
	}
	convID := strings.TrimSpace(scope.ConversationID)
	if !nori.ValidID(convID) {
		return nori.Message{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, scope.ConversationID)
	}
	if audience == "" {
		audience = scope.EffectiveAudience()
	}
	if !audience.Valid() {
		return nori.Message{}, fmt.Errorf("%w: audience %q", nori.ErrInvalidID, audience)
	}

	var mergedParts []json.RawMessage
	for _, p := range parts {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) == 0 {
			continue
		}
		if !json.Valid(trimmed) {
			return nori.Message{}, fmt.Errorf("%w: invalid json part", nori.ErrInvalidID)
		}
		mergedParts = appendValidParts(mergedParts, []json.RawMessage{trimmed})
	}

	replyText := strings.TrimSpace(text)
	if r.cfg.Surface.Formatting.ExtractParts != nil {
		cleaned, extracted := r.cfg.Surface.Formatting.ExtractParts(replyText)
		replyText = strings.TrimSpace(cleaned)
		mergedParts = appendValidParts(mergedParts, extracted)
	}
	if replyText == "" && len(mergedParts) == 0 {
		return nori.Message{}, fmt.Errorf("%w: assistant message text or parts required", nori.ErrInvalidID)
	}

	txScope := scope
	txScope.ConversationID = convID
	txScope.Audience = audience

	now := r.now()
	var msg nori.Message

	var err error
	for attempt := 0; attempt < 8; attempt++ {
		bumpingConv := false
		err = r.cfg.Store.WithTx(ctx, txScope, func(tx store.Tx) error {
			conv, err := r.ensureConversationTx(ctx, tx, txScope, audience, now)
			if err != nil {
				return err
			}
			if conv.Audience == nori.AudiencePrivate && !scope.IsAdmin && (conv.OwnerActorID == "" || scope.ActorID == "" || scope.ActorID != conv.OwnerActorID) {
				return nori.ErrUnauthorized
			}
			if conv.Status == nori.ConversationArchived {
				return nori.ErrConflict
			}

			bumpingConv = true
			if err := r.bumpConversationRevisionTx(ctx, tx, txScope, conv, now); err != nil {
				return err
			}
			bumpingConv = false

			msg = nori.Message{
				ID:             r.newID("msg"),
				ConversationID: convID,
				ActorID:        txScope.AgentID,
				Role:           nori.RoleAssistant,
				Text:           replyText,
				Parts:          cloneParts(mergedParts),
				Status:         nori.MessageCompleted,
				CreatedAt:      now,
			}
			payload, err := json.Marshal(msg)
			if err != nil {
				return fmt.Errorf("conversation: encode assistant message: %w", err)
			}
			if _, err := tx.PutRecord(ctx, store.Record{
				NamespaceID:   txScope.NamespaceID,
				AgentID:       txScope.AgentID,
				Kind:          store.KindMessage,
				Key:           convRecordKey(convID, msg.ID),
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: txScope.ActorID,
				Payload:       payload,
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}

			evMap := map[string]any{
				"message_id":      msg.ID,
				"conversation_id": convID,
				"actor_id":        msg.ActorID,
				"role":            msg.Role,
				"text":            msg.Text,
			}
			if len(msg.Parts) > 0 {
				evMap["parts"] = msg.Parts
			}
			evPayload, err := json.Marshal(evMap)
			if err != nil {
				return fmt.Errorf("conversation: encode message.created payload: %w", err)
			}
			_, err = tx.AppendEvent(ctx, nori.Event{
				ID:             r.newID("evt"),
				NamespaceID:    txScope.NamespaceID,
				AgentID:        txScope.AgentID,
				ConversationID: convID,
				Kind:           "message.created",
				Payload:        evPayload,
				CreatedAt:      now,
			})
			return err
		})
		if err == nil {
			break
		}
		if errors.Is(err, nori.ErrConflict) && bumpingConv && attempt+1 < 8 {
			continue
		}
		break
	}
	if err != nil {
		return nori.Message{}, err
	}
	msg.Parts = cloneParts(msg.Parts)
	return msg, nil
}

// ListMessages returns persisted messages for conversationID in chronological
// order, optionally returning only the last limit messages when limit > 0.
func (r *Runner) ListMessages(ctx context.Context, scope nori.Scope, conversationID string, limit int) ([]nori.Message, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	convID := strings.TrimSpace(conversationID)
	if convID == "" {
		convID = strings.TrimSpace(scope.ConversationID)
	}
	if !nori.ValidID(convID) {
		return nil, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, convID)
	}

	var out []nori.Message
	err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		convRec, err := tx.GetRecord(ctx, store.KindConversation, convID)
		if err == nil {
			var conv nori.Conversation
			if uErr := json.Unmarshal(convRec.Payload, &conv); uErr != nil {
				return fmt.Errorf("conversation: decode conversation %q: %w", convID, uErr)
			}
			if conv.Audience == nori.AudiencePrivate && !scope.IsAdmin && (conv.OwnerActorID == "" || scope.ActorID == "" || scope.ActorID != conv.OwnerActorID) {
				return nori.ErrUnauthorized
			}
		} else if !errors.Is(err, nori.ErrNotFound) {
			return err
		}

		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind:      store.KindMessage,
			KeyPrefix: convID + "/",
		})
		if err != nil {
			return err
		}
		out = make([]nori.Message, 0, len(recs))
		for _, rec := range recs {
			var m nori.Message
			if uErr := json.Unmarshal(rec.Payload, &m); uErr != nil {
				return fmt.Errorf("conversation: decode message %q: %w", rec.Key, uErr)
			}
			out = append(out, m)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b nori.Message) int {
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.Before(b.CreatedAt) {
				return -1
			}
			return 1
		}
		if a.TurnID != "" && a.TurnID == b.TurnID && a.Role != b.Role {
			if a.Role == nori.RoleUser {
				return -1
			}
			if b.Role == nori.RoleUser {
				return 1
			}
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func coreConversationToolNames() map[string]bool {
	core := prompts.ConversationTools()
	names := make(map[string]bool, len(core))
	for _, t := range core {
		names[t.Name] = true
	}
	return names
}

func (r *Runner) evaluateDirectPermission(
	ctx context.Context,
	scope nori.Scope,
	tool nori.ExtensionTool,
	turnID, callID string,
	step int,
	args json.RawMessage,
	tainted bool,
) (permissions.Decision, error) {
	if r.cfg.Permissions != nil {
		denied, _, err := r.cfg.Permissions.HasToolWideDeny(ctx, scope, tool)
		if err != nil {
			return "", err
		}
		if denied {
			return permissions.DecisionDeny, nil
		}
	}
	if r.cfg.Surface.PermissionEvaluator != nil {
		res, err := r.cfg.Surface.PermissionEvaluator.Evaluate(ctx, nori.PermissionCheckRequest{
			Scope:          scope,
			ConversationID: scope.ConversationID,
			TurnID:         turnID,
			Tool:           tool,
			ToolName:       tool.Spec.Name,
			CallID:         callID,
			Step:           step,
			EffectClass:    tool.EffectClass,
			Arguments:      args,
			Tainted:        tainted,
		})
		if err != nil {
			return "", err
		}
		switch res.Decision {
		case nori.PermissionAllow:
			if res.RuleID != "" && r.cfg.Permissions != nil {
				reserved, rErr := r.cfg.Permissions.ReserveRuleUsage(ctx, scope, res.RuleID)
				if rErr != nil {
					return "", rErr
				}
				if !reserved {
					return permissions.DecisionAsk, nil
				}
			}
			return permissions.DecisionAllow, nil
		case nori.PermissionDeny:
			return permissions.DecisionDeny, nil
		case nori.PermissionAsk:
			return permissions.DecisionAsk, nil
		}
	}
	if r.cfg.Permissions != nil {
		dec, _, err := r.cfg.Permissions.EvaluateAndReserve(ctx, scope, tool)
		return dec, err
	}
	if tool.NeedsApproval {
		return permissions.DecisionAsk, nil
	}
	return permissions.DecisionAllow, nil
}

func formatDirectToolRecordMessage(callID, toolName string, rec nori.ToolCallRecord) nori.ChatMessage {
	payload := map[string]any{
		"operation_id": rec.IdempotencyKey,
		"status":       rec.Status,
	}
	if len(rec.Result) > 0 {
		payload["result"] = rec.Result
	}
	if rec.Error != "" {
		payload["error"] = rec.Error
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(`{}`)
	}
	return nori.ChatMessage{
		Role:       nori.RoleTool,
		ToolCallID: callID,
		Name:       toolName,
		Content:    string(raw),
	}
}

func cloneParts(in []json.RawMessage) []json.RawMessage {
	return appendValidParts(nil, in)
}

func appendValidParts(dst []json.RawMessage, parts []json.RawMessage) []json.RawMessage {
	for _, p := range parts {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			continue
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, trimmed); err == nil {
			cp := make(json.RawMessage, buf.Len())
			copy(cp, buf.Bytes())
			dst = append(dst, cp)
			continue
		}
		cp := make(json.RawMessage, len(trimmed))
		copy(cp, trimmed)
		dst = append(dst, cp)
	}
	return dst
}

func cloneAttachments(in []nori.AttachmentMeta) []nori.AttachmentMeta {
	if len(in) == 0 {
		return nil
	}
	out := make([]nori.AttachmentMeta, len(in))
	copy(out, in)
	return out
}

func cloneValidJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || !json.Valid(trimmed) {
		return nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err == nil {
		cp := make(json.RawMessage, buf.Len())
		copy(cp, buf.Bytes())
		return cp
	}
	cp := make(json.RawMessage, len(trimmed))
	copy(cp, trimmed)
	return cp
}

func clipReactionExcerpt(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}

func formatReactionInputText(messageID, emoji, excerpt string) string {
	if excerpt != "" {
		return fmt.Sprintf("Reacted %s to message %s: %q", emoji, messageID, excerpt)
	}
	return fmt.Sprintf("Reacted %s to message %s", emoji, messageID)
}

func extractMetadataString(meta json.RawMessage, key string) string {
	if len(bytes.TrimSpace(meta)) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(meta, &obj); err != nil || obj == nil {
		return ""
	}
	s, ok := obj[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func extractMetadataStringSlice(meta json.RawMessage, key string) []string {
	if len(bytes.TrimSpace(meta)) == 0 {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(meta, &obj); err != nil || obj == nil {
		return nil
	}
	raw, ok := obj[key]
	if !ok {
		return nil
	}
	var elems []any
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil
	}
	var out []string
	for _, elem := range elems {
		if s, ok := elem.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

const maxAssistantResultIDs = 64

func resolveAssistantRunID(commands []nori.TaskCommand, inputMeta json.RawMessage) string {
	for _, cmd := range commands {
		if cmd.Kind == nori.CmdDispatch {
			if id := strings.TrimSpace(cmd.TaskID); nori.ValidID(id) {
				return id
			}
		}
	}
	if id := extractMetadataString(inputMeta, "run_id"); nori.ValidID(id) {
		return id
	}
	return ""
}

func extractAssistantResultIDs(parts []json.RawMessage, inputMeta json.RawMessage) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		if len(out) >= maxAssistantResultIDs {
			return
		}
		id := strings.TrimSpace(raw)
		if !nori.ValidID(id) {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}

	for _, part := range parts {
		var obj map[string]any
		if err := json.Unmarshal(part, &obj); err != nil || obj == nil {
			continue
		}
		if typ, ok := obj["type"].(string); ok {
			switch strings.ToLower(strings.TrimSpace(typ)) {
			case "artifact", "image", "result":
				if id, ok := obj["id"].(string); ok {
					add(id)
				}
			}
		}
		if rid, ok := obj["result_id"].(string); ok {
			add(rid)
		}
	}

	for _, id := range extractMetadataStringSlice(inputMeta, "result_ids") {
		add(id)
	}
	return out
}
