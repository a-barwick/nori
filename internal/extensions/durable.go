package extensions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

// InvokeDurable executes tool with crash-safe idempotency persistence under
// store.KindToolCall keyed by sha256(task_id, step, call_id).
//
// Crash-recovery & safety guarantees:
//   - Always computes and injects call.IdempotencyKey and call.EffectClass.
//   - Blocks destructive tools when call.Tainted is true (nori.ErrTaintedActionBlocked).
//   - Returns cached ToolCallRecord immediately if already ToolCallSucceeded.
//   - Never replays an in-flight (ToolCallStarted) or previously blocked
//     EffectNonRetryableExternal tool unless confirmed is true; transitions the
//     record to ToolCallBlockedNonRetryable and returns nori.ErrNonRetryableEffect.
//   - Persists ToolCallStarted (CreateOnly) before invoking tool.Handler, and
//     persists ToolCallSucceeded or ToolCallFailed with CompletedAt afterward.
func InvokeDurable(
	ctx context.Context,
	st store.Store,
	call nori.ToolCallContext,
	tool nori.ExtensionTool,
	args json.RawMessage,
	confirmed bool,
) (nori.ToolCallRecord, error) {
	if st == nil {
		return nori.ToolCallRecord{}, errors.New("extensions: store is nil")
	}
	if call.TaskID == "" || call.CallID == "" {
		return nori.ToolCallRecord{}, fmt.Errorf("%w: task_id and call_id are required", nori.ErrInvalidID)
	}
	if !tool.EffectClass.Valid() {
		return nori.ToolCallRecord{}, fmt.Errorf("%w: invalid effect_class %q", nori.ErrInvalidID, tool.EffectClass)
	}
	if tool.Handler == nil {
		return nori.ToolCallRecord{}, fmt.Errorf("extensions: tool %q has nil handler", tool.Spec.Name)
	}

	key := nori.ToolIdempotencyKey(call.TaskID, call.Step, call.CallID)
	call.IdempotencyKey = key
	call.EffectClass = tool.EffectClass

	now := call.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	call.Now = now

	if call.Tainted && tool.Destructive {
		return nori.ToolCallRecord{}, nori.ErrTaintedActionBlocked
	}

	sourceActor := ""
	if nori.ValidID(call.Scope.ActorID) {
		sourceActor = call.Scope.ActorID
	}

	var record nori.ToolCallRecord
	var recordRev int64
	var cached bool
	var blocked bool

	err := st.WithTx(ctx, call.Scope, func(tx store.Tx) error {
		existingStoreRec, err := tx.GetRecord(ctx, store.KindToolCall, key)
		if err == nil {
			var existing nori.ToolCallRecord
			if err := json.Unmarshal(existingStoreRec.Payload, &existing); err != nil {
				return fmt.Errorf("extensions: unmarshal tool call %q: %w", key, err)
			}
			if existing.ToolName != tool.Spec.Name {
				return fmt.Errorf("%w: tool call %q recorded for tool %q, cannot reuse for %q",
					nori.ErrConflict, key, existing.ToolName, tool.Spec.Name)
			}

			switch existing.Status {
			case nori.ToolCallSucceeded:
				record = existing
				cached = true
				return nil

			case nori.ToolCallStarted:
				if tool.EffectClass == nori.EffectNonRetryableExternal && !confirmed {
					existing.Status = nori.ToolCallBlockedNonRetryable
					existing.Error = nori.ErrNonRetryableEffect.Error()
					payload, err := json.Marshal(existing)
					if err != nil {
						return fmt.Errorf("extensions: marshal blocked tool call: %w", err)
					}
					if _, err := tx.PutRecord(ctx, store.Record{
						NamespaceID:   call.Scope.NamespaceID,
						AgentID:       call.Scope.AgentID,
						Kind:          store.KindToolCall,
						Key:           key,
						Visibility:    nori.VisibilityAgentShared,
						SourceActorID: sourceActor,
						Payload:       payload,
						CreatedAt:     existing.CreatedAt,
						UpdatedAt:     now,
					}, store.PutRecordOpts{ExpectedRevision: existingStoreRec.Revision}); err != nil {
						return err
					}
					record = existing
					blocked = true
					return nil
				}
				record = existing
				recordRev = existingStoreRec.Revision
				return nil

			case nori.ToolCallBlockedNonRetryable:
				if !confirmed {
					record = existing
					blocked = true
					return nil
				}
				existing.Status = nori.ToolCallStarted
				existing.Error = ""
				existing.CompletedAt = nil
				if len(bytes.TrimSpace(args)) > 0 {
					newArgs := cloneRawJSON(args)
					if len(existing.OriginalArguments) == 0 && len(existing.Arguments) > 0 && !bytes.Equal(existing.Arguments, newArgs) {
						existing.OriginalArguments = cloneRawJSON(existing.Arguments)
					}
					existing.Arguments = newArgs
				}
				if len(existing.OriginalArguments) == 0 && len(bytes.TrimSpace(call.OriginalArguments)) > 0 && !bytes.Equal(call.OriginalArguments, existing.Arguments) {
					existing.OriginalArguments = cloneRawJSON(call.OriginalArguments)
				}
				payload, err := json.Marshal(existing)
				if err != nil {
					return fmt.Errorf("extensions: marshal resumed tool call: %w", err)
				}
				updated, err := tx.PutRecord(ctx, store.Record{
					NamespaceID:   call.Scope.NamespaceID,
					AgentID:       call.Scope.AgentID,
					Kind:          store.KindToolCall,
					Key:           key,
					Visibility:    nori.VisibilityAgentShared,
					SourceActorID: sourceActor,
					Payload:       payload,
					CreatedAt:     existing.CreatedAt,
					UpdatedAt:     now,
				}, store.PutRecordOpts{ExpectedRevision: existingStoreRec.Revision})
				if err != nil {
					return err
				}
				record = existing
				recordRev = updated.Revision
				return nil

			case nori.ToolCallFailed:
				if tool.EffectClass == nori.EffectNonRetryableExternal && !confirmed {
					existing.Status = nori.ToolCallBlockedNonRetryable
					existing.Error = nori.ErrNonRetryableEffect.Error()
					payload, err := json.Marshal(existing)
					if err != nil {
						return fmt.Errorf("extensions: marshal blocked failed tool call: %w", err)
					}
					if _, err := tx.PutRecord(ctx, store.Record{
						NamespaceID:   call.Scope.NamespaceID,
						AgentID:       call.Scope.AgentID,
						Kind:          store.KindToolCall,
						Key:           key,
						Visibility:    nori.VisibilityAgentShared,
						SourceActorID: sourceActor,
						Payload:       payload,
						CreatedAt:     existing.CreatedAt,
						UpdatedAt:     now,
					}, store.PutRecordOpts{ExpectedRevision: existingStoreRec.Revision}); err != nil {
						return err
					}
					record = existing
					blocked = true
					return nil
				}
				existing.Status = nori.ToolCallStarted
				existing.Error = ""
				existing.CompletedAt = nil
				if len(bytes.TrimSpace(args)) > 0 {
					newArgs := cloneRawJSON(args)
					if len(existing.OriginalArguments) == 0 && len(existing.Arguments) > 0 && !bytes.Equal(existing.Arguments, newArgs) {
						existing.OriginalArguments = cloneRawJSON(existing.Arguments)
					}
					existing.Arguments = newArgs
				}
				if len(existing.OriginalArguments) == 0 && len(bytes.TrimSpace(call.OriginalArguments)) > 0 && !bytes.Equal(call.OriginalArguments, existing.Arguments) {
					existing.OriginalArguments = cloneRawJSON(call.OriginalArguments)
				}
				payload, err := json.Marshal(existing)
				if err != nil {
					return fmt.Errorf("extensions: marshal retried tool call: %w", err)
				}
				updated, err := tx.PutRecord(ctx, store.Record{
					NamespaceID:   call.Scope.NamespaceID,
					AgentID:       call.Scope.AgentID,
					Kind:          store.KindToolCall,
					Key:           key,
					Visibility:    nori.VisibilityAgentShared,
					SourceActorID: sourceActor,
					Payload:       payload,
					CreatedAt:     existing.CreatedAt,
					UpdatedAt:     now,
				}, store.PutRecordOpts{ExpectedRevision: existingStoreRec.Revision})
				if err != nil {
					return err
				}
				record = existing
				recordRev = updated.Revision
				return nil

			default:
				return fmt.Errorf("extensions: unknown tool call status %q", existing.Status)
			}
		}

		if !errors.Is(err, nori.ErrNotFound) {
			return err
		}

		origArgs := cloneRawJSON(call.OriginalArguments)
		execArgs := cloneRawJSON(args)
		if bytes.Equal(origArgs, execArgs) {
			origArgs = nil
		}
		rec := nori.ToolCallRecord{
			IdempotencyKey:    key,
			TaskID:            call.TaskID,
			Step:              call.Step,
			CallID:            call.CallID,
			ToolName:          tool.Spec.Name,
			EffectClass:       tool.EffectClass,
			OriginalArguments: origArgs,
			Arguments:         execArgs,
			Status:            nori.ToolCallStarted,
			CreatedAt:         now,
		}
		payload, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("extensions: marshal started tool call: %w", err)
		}
		created, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   call.Scope.NamespaceID,
			AgentID:       call.Scope.AgentID,
			Kind:          store.KindToolCall,
			Key:           key,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true})
		if err != nil {
			return err
		}
		record = rec
		recordRev = created.Revision
		return nil
	})
	if err != nil {
		return nori.ToolCallRecord{}, err
	}
	if cached {
		return record, nil
	}
	if blocked {
		return record, nori.ErrNonRetryableEffect
	}

	var partsMu sync.Mutex
	var emittedParts []json.RawMessage
	execCall := nori.WithPartEmitter(call, func(part json.RawMessage) {
		cp := cloneRawJSON(part)
		if len(cp) == 0 {
			return
		}
		partsMu.Lock()
		emittedParts = append(emittedParts, cp)
		partsMu.Unlock()
	})

	result, handlerErr := tool.Handler(ctx, execCall, args)

	completedAt := now
	record.CompletedAt = &completedAt
	if handlerErr != nil {
		record.Status = nori.ToolCallFailed
		record.Error = handlerErr.Error()
		record.Result = nil
		record.Parts = nil
	} else {
		record.Status = nori.ToolCallSucceeded
		record.Error = ""
		record.Result = normalizeRawJSON(result)
		partsMu.Lock()
		if len(emittedParts) > 0 {
			record.Parts = make([]json.RawMessage, len(emittedParts))
			for i, p := range emittedParts {
				record.Parts[i] = cloneRawJSON(p)
			}
		} else {
			record.Parts = nil
		}
		partsMu.Unlock()
	}

	payload, err := json.Marshal(record)
	if err != nil {
		return record, fmt.Errorf("extensions: marshal completed tool call: %w", err)
	}

	persistErr := st.WithTx(ctx, call.Scope, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   call.Scope.NamespaceID,
			AgentID:       call.Scope.AgentID,
			Kind:          store.KindToolCall,
			Key:           key,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     record.CreatedAt,
			UpdatedAt:     completedAt,
		}, store.PutRecordOpts{ExpectedRevision: recordRev})
		return err
	})
	if persistErr != nil {
		return record, persistErr
	}
	if handlerErr != nil {
		return record, handlerErr
	}
	return record, nil
}

func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(trimmed))
	copy(out, trimmed)
	return out
}

func normalizeRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage("null")
	}
	out := make(json.RawMessage, len(trimmed))
	copy(out, trimmed)
	return out
}
