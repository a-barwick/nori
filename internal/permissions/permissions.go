package permissions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

// Decision is the outcome of evaluating standing permission rules for a tool.
type Decision string

const (
	DecisionAllow Decision = "allow"
	DecisionDeny  Decision = "deny"
	DecisionAsk   Decision = "ask"
)

// Service manages and evaluates standing tool permission rules persisted in store.Store.
type Service struct {
	store store.Store
	clock func() time.Time
}

// NewService constructs a permissions Service backed by st and clock.
func NewService(st store.Store, clock func() time.Time) *Service {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		store: st,
		clock: clock,
	}
}

const maxReservationCASRetries = 8

// SaveRule validates and persists a standing permission rule for scope.
// UsedOperations is server-owned: re-saving an existing rule preserves its
// current usage count rather than resetting quota.
func (s *Service) SaveRule(ctx context.Context, scope nori.Scope, rule nori.PermissionRule) (nori.PermissionRule, error) {
	if s == nil || s.store == nil {
		return nori.PermissionRule{}, errors.New("permissions: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.PermissionRule{}, err
	}

	callerProvidedID := strings.TrimSpace(rule.ID) != ""
	now := s.clock().UTC()
	normalized, err := normalizeRule(rule, scope, now, false)
	if err != nil {
		return nori.PermissionRule{}, err
	}

	sourceActor := normalized.ActorID
	if sourceActor == "" && nori.ValidID(scope.ActorID) {
		sourceActor = scope.ActorID
	}

	var savedRule nori.PermissionRule
	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		candidate := normalized
		candidate.UsedOperations = 0

		baseID := candidate.ID
		var expectedRev int64
		for attempt := 0; attempt < 32; attempt++ {
			if attempt > 0 {
				candidate.ID = fmt.Sprintf("%s_%d", baseID, attempt+1)
			}
			existingRec, gErr := tx.GetRecord(ctx, store.KindPermissionRule, candidate.ID)
			if errors.Is(gErr, nori.ErrNotFound) {
				expectedRev = 0
				break
			}
			if gErr != nil {
				return gErr
			}
			var existing nori.PermissionRule
			if uErr := json.Unmarshal(existingRec.Payload, &existing); uErr != nil {
				return fmt.Errorf("permissions: unmarshal existing rule %q: %w", candidate.ID, uErr)
			}
			// If caller did not specify an ID and the deterministic ID belongs to
			// a rule whose core identity was later mutated via UpdateRule, pick
			// the next deterministic suffix instead of clobbering it.
			if !callerProvidedID && (existing.ToolName != candidate.ToolName || existing.Effect != candidate.Effect || existing.ActorID != candidate.ActorID) {
				continue
			}
			candidate.UsedOperations = existing.UsedOperations
			if !existing.CreatedAt.IsZero() && rule.CreatedAt.IsZero() {
				candidate.CreatedAt = existing.CreatedAt.UTC()
			}
			expectedRev = existingRec.Revision
			break
		}

		payload, mErr := json.Marshal(candidate)
		if mErr != nil {
			return fmt.Errorf("permissions: marshal rule: %w", mErr)
		}

		putOpts := store.PutRecordOpts{}
		if expectedRev > 0 {
			putOpts.ExpectedRevision = expectedRev
		}
		rec, txErr := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindPermissionRule,
			Key:           candidate.ID,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     candidate.CreatedAt,
			UpdatedAt:     candidate.UpdatedAt,
		}, putOpts)
		if txErr != nil {
			return txErr
		}
		candidate.Revision = rec.Revision
		savedRule = candidate
		return nil
	})
	if err != nil {
		return nori.PermissionRule{}, err
	}
	return savedRule, nil
}

// GetRule returns a single standing permission rule by ID.
func (s *Service) GetRule(ctx context.Context, scope nori.Scope, ruleID string) (nori.PermissionRule, error) {
	if s == nil || s.store == nil {
		return nori.PermissionRule{}, errors.New("permissions: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.PermissionRule{}, err
	}
	ruleID = strings.TrimSpace(ruleID)
	if !nori.ValidID(ruleID) {
		return nori.PermissionRule{}, fmt.Errorf("%w: rule_id %q", nori.ErrInvalidID, ruleID)
	}

	var out nori.PermissionRule
	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, txErr := tx.GetRecord(ctx, store.KindPermissionRule, ruleID)
		if txErr != nil {
			return txErr
		}
		if uErr := json.Unmarshal(rec.Payload, &out); uErr != nil {
			return fmt.Errorf("permissions: unmarshal rule %q: %w", ruleID, uErr)
		}
		out.Revision = rec.Revision
		return nil
	})
	if err != nil {
		return nori.PermissionRule{}, err
	}
	return out, nil
}

// UpdateRule validates and updates an existing standing permission rule by ID.
// If rule.Revision > 0, enforces optimistic concurrency against the stored revision.
func (s *Service) UpdateRule(ctx context.Context, scope nori.Scope, rule nori.PermissionRule) (nori.PermissionRule, error) {
	if s == nil || s.store == nil {
		return nori.PermissionRule{}, errors.New("permissions: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.PermissionRule{}, err
	}
	now := s.clock().UTC()
	normalized, err := normalizeRule(rule, scope, now, true)
	if err != nil {
		return nori.PermissionRule{}, err
	}
	expectedRev := rule.Revision

	var updated nori.PermissionRule
	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		existingRec, txErr := tx.GetRecord(ctx, store.KindPermissionRule, normalized.ID)
		if txErr != nil {
			return txErr
		}
		var existing nori.PermissionRule
		if uErr := json.Unmarshal(existingRec.Payload, &existing); uErr != nil {
			return fmt.Errorf("permissions: unmarshal rule %q: %w", normalized.ID, uErr)
		}
		if rule.CreatedAt.IsZero() && !existing.CreatedAt.IsZero() {
			normalized.CreatedAt = existing.CreatedAt.UTC()
		}
		// UsedOperations is server-owned and must never be overwritten by callers.
		normalized.UsedOperations = existing.UsedOperations
		normalized.UpdatedAt = now
		if expectedRev <= 0 {
			expectedRev = existingRec.Revision
		}

		payload, mErr := json.Marshal(normalized)
		if mErr != nil {
			return fmt.Errorf("permissions: marshal rule: %w", mErr)
		}
		sourceActor := normalized.ActorID
		if sourceActor == "" && nori.ValidID(scope.ActorID) {
			sourceActor = scope.ActorID
		}
		saved, pErr := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindPermissionRule,
			Key:           normalized.ID,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     normalized.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: expectedRev})
		if pErr != nil {
			return pErr
		}
		normalized.Revision = saved.Revision
		updated = normalized
		return nil
	})
	if err != nil {
		return nori.PermissionRule{}, err
	}
	return updated, nil
}

// DeleteRule removes a standing permission rule by ruleID.
func (s *Service) DeleteRule(ctx context.Context, scope nori.Scope, ruleID string) error {
	if s == nil || s.store == nil {
		return errors.New("permissions: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if !nori.ValidID(ruleID) {
		return fmt.Errorf("%w: rule_id %q", nori.ErrInvalidID, ruleID)
	}

	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		return tx.DeleteRecord(ctx, store.KindPermissionRule, ruleID, 0)
	})
}

// ListRules returns all standing permission rules for (namespace_id, agent_id)
// in deterministic ascending ID order.
func (s *Service) ListRules(ctx context.Context, scope nori.Scope) ([]nori.PermissionRule, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("permissions: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}

	var rules []nori.PermissionRule
	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind: store.KindPermissionRule,
		})
		if err != nil {
			return err
		}
		rules = make([]nori.PermissionRule, 0, len(recs))
		for _, rec := range recs {
			var rule nori.PermissionRule
			if err := json.Unmarshal(rec.Payload, &rule); err != nil {
				return fmt.Errorf("permissions: unmarshal rule %q: %w", rec.Key, err)
			}
			rule.Revision = rec.Revision
			rules = append(rules, rule)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rules, nil
}

// evaluateRules computes the permission decision from rules for (scope, tool, now).
//
// Semantics for narrow-scoped rules (those restricting AutomationID, ActionClasses,
// ConnectionIDs, Recipients, or ResourceIDs) when evaluated without a host
// argument-inspecting PermissionEvaluator:
//   - Narrow allow rules are ignored (fail-closed: the engine cannot verify arguments).
//   - Narrow deny and ask rules conservatively escalate to DecisionAsk (fail-safe:
//     the engine cannot prove the target does not match the narrow restriction).
//
// Tool-wide rules (!hasNarrowScope) apply normally with precedence:
// actor deny > actor ask > actor allow > agent deny > agent ask > agent allow > tool.NeedsApproval.
func evaluateRules(rules []nori.PermissionRule, scope nori.Scope, tool nori.ExtensionTool, now time.Time) (Decision, string) {
	var actorAllowID, actorAskID, actorDenyID string
	var agentAllowID, agentAskID, agentDenyID string

	for _, rule := range rules {
		if rule.ToolName != tool.Spec.Name && rule.ToolName != "*" {
			continue
		}
		if rule.ExpiresAt != nil && !rule.ExpiresAt.IsZero() && !now.Before(rule.ExpiresAt.UTC()) {
			continue
		}
		if rule.MaxOperations > 0 && rule.UsedOperations >= rule.MaxOperations {
			continue
		}

		effective := rule.Effect
		if hasNarrowScope(rule) {
			if rule.Effect == string(DecisionAllow) {
				continue
			}
			// Narrow deny/ask cannot be matched against arguments here; fail safe to ask.
			effective = string(DecisionAsk)
		}

		if rule.ActorID != "" {
			if scope.ActorID == "" || rule.ActorID != scope.ActorID {
				continue
			}
			switch effective {
			case string(DecisionDeny):
				if actorDenyID == "" {
					actorDenyID = rule.ID
				}
			case string(DecisionAsk):
				if actorAskID == "" {
					actorAskID = rule.ID
				}
			case string(DecisionAllow):
				if actorAllowID == "" {
					actorAllowID = rule.ID
				}
			}
			continue
		}

		switch effective {
		case string(DecisionDeny):
			if agentDenyID == "" {
				agentDenyID = rule.ID
			}
		case string(DecisionAsk):
			if agentAskID == "" {
				agentAskID = rule.ID
			}
		case string(DecisionAllow):
			if agentAllowID == "" {
				agentAllowID = rule.ID
			}
		}
	}

	if actorDenyID != "" {
		return DecisionDeny, actorDenyID
	}
	if actorAskID != "" {
		return DecisionAsk, actorAskID
	}
	if actorAllowID != "" {
		return DecisionAllow, actorAllowID
	}
	if agentDenyID != "" {
		return DecisionDeny, agentDenyID
	}
	if agentAskID != "" {
		return DecisionAsk, agentAskID
	}
	if agentAllowID != "" {
		return DecisionAllow, agentAllowID
	}
	if tool.NeedsApproval {
		return DecisionAsk, ""
	}
	return DecisionAllow, ""
}

// HasToolWideDeny reports whether an unexpired, unexhausted, tool-wide
// (non-narrow-scoped) explicit deny standing rule matches (scope, tool).
// Called before honoring a host PermissionEvaluator Allow decision so explicit
// user deny rules cannot be silently bypassed.
func (s *Service) HasToolWideDeny(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (bool, string, error) {
	if s == nil || s.store == nil {
		return false, "", nil
	}
	rules, err := s.ListRules(ctx, scope)
	if err != nil {
		return false, "", err
	}
	now := s.clock().UTC()
	var agentDenyID string
	for _, rule := range rules {
		if rule.Effect != string(DecisionDeny) {
			continue
		}
		if rule.ToolName != tool.Spec.Name && rule.ToolName != "*" {
			continue
		}
		if rule.ExpiresAt != nil && !rule.ExpiresAt.IsZero() && !now.Before(rule.ExpiresAt.UTC()) {
			continue
		}
		if rule.MaxOperations > 0 && rule.UsedOperations >= rule.MaxOperations {
			continue
		}
		if hasNarrowScope(rule) {
			continue
		}
		if rule.ActorID != "" {
			if scope.ActorID != "" && rule.ActorID == scope.ActorID {
				return true, rule.ID, nil
			}
			continue
		}
		if agentDenyID == "" {
			agentDenyID = rule.ID
		}
	}
	if agentDenyID != "" {
		return true, agentDenyID, nil
	}
	return false, "", nil
}

// EvaluateWithRule evaluates standing permission rules without mutating usage
// counters and returns both the decision and matched rule ID (if any).
func (s *Service) EvaluateWithRule(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (Decision, string, error) {
	rules, err := s.ListRules(ctx, scope)
	if err != nil {
		return "", "", err
	}
	dec, ruleID := evaluateRules(rules, scope, tool, s.clock().UTC())
	return dec, ruleID, nil
}

// EvaluateAndReserve evaluates standing permission rules and, when an allow
// rule with MaxOperations > 0 matches, atomically reserves one operation slot
// in the same store transaction (retrying on optimistic concurrency conflict).
func (s *Service) EvaluateAndReserve(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (Decision, string, error) {
	if s == nil || s.store == nil {
		return "", "", errors.New("permissions: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return "", "", err
	}

	for attempt := 0; attempt < maxReservationCASRetries; attempt++ {
		now := s.clock().UTC()
		var dec Decision
		var ruleID string
		err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
			recs, lErr := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindPermissionRule})
			if lErr != nil {
				return lErr
			}
			rules := make([]nori.PermissionRule, 0, len(recs))
			recByID := make(map[string]store.Record, len(recs))
			ruleByID := make(map[string]nori.PermissionRule, len(recs))
			for _, rec := range recs {
				var rule nori.PermissionRule
				if uErr := json.Unmarshal(rec.Payload, &rule); uErr != nil {
					return fmt.Errorf("permissions: unmarshal rule %q: %w", rec.Key, uErr)
				}
				rule.Revision = rec.Revision
				rules = append(rules, rule)
				recByID[rule.ID] = rec
				ruleByID[rule.ID] = rule
			}
			dec, ruleID = evaluateRules(rules, scope, tool, now)
			if dec != DecisionAllow || ruleID == "" {
				return nil
			}
			matched, ok := ruleByID[ruleID]
			if !ok || matched.MaxOperations <= 0 {
				return nil
			}
			if matched.UsedOperations >= matched.MaxOperations {
				return nori.ErrConflict
			}
			matched.UsedOperations++
			matched.UpdatedAt = now
			payload, mErr := json.Marshal(matched)
			if mErr != nil {
				return mErr
			}
			storedRec := recByID[ruleID]
			_, pErr := tx.PutRecord(ctx, store.Record{
				NamespaceID:   storedRec.NamespaceID,
				AgentID:       storedRec.AgentID,
				Kind:          store.KindPermissionRule,
				Key:           storedRec.Key,
				Visibility:    storedRec.Visibility,
				SourceActorID: storedRec.SourceActorID,
				Payload:       payload,
				CreatedAt:     storedRec.CreatedAt,
				UpdatedAt:     now,
			}, store.PutRecordOpts{ExpectedRevision: storedRec.Revision})
			return pErr
		})
		if errors.Is(err, nori.ErrConflict) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		return dec, ruleID, nil
	}
	return "", "", nori.ErrConflict
}

// ReserveRuleUsage atomically verifies that ruleID is still unexpired and under
// MaxOperations and increments UsedOperations inside a single CAS transaction.
// Returns (true, nil) when the rule has no quota cap or a slot was reserved,
// and (false, nil) when the rule is missing, expired, or quota-exhausted.
func (s *Service) ReserveRuleUsage(ctx context.Context, scope nori.Scope, ruleID string) (bool, error) {
	if s == nil || s.store == nil || !nori.ValidID(ruleID) {
		return true, nil
	}
	if err := scope.Validate(); err != nil {
		return false, err
	}

	for attempt := 0; attempt < maxReservationCASRetries; attempt++ {
		now := s.clock().UTC()
		reserved := false
		err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
			rec, gErr := tx.GetRecord(ctx, store.KindPermissionRule, ruleID)
			if gErr != nil {
				if errors.Is(gErr, nori.ErrNotFound) {
					reserved = false
					return nil
				}
				return gErr
			}
			var rule nori.PermissionRule
			if uErr := json.Unmarshal(rec.Payload, &rule); uErr != nil {
				return uErr
			}
			if rule.ExpiresAt != nil && !rule.ExpiresAt.IsZero() && !now.Before(rule.ExpiresAt.UTC()) {
				reserved = false
				return nil
			}
			if rule.MaxOperations <= 0 {
				reserved = true
				return nil
			}
			if rule.UsedOperations >= rule.MaxOperations {
				reserved = false
				return nil
			}
			rule.UsedOperations++
			rule.UpdatedAt = now
			payload, mErr := json.Marshal(rule)
			if mErr != nil {
				return mErr
			}
			if _, pErr := tx.PutRecord(ctx, store.Record{
				NamespaceID:   rec.NamespaceID,
				AgentID:       rec.AgentID,
				Kind:          store.KindPermissionRule,
				Key:           rec.Key,
				Visibility:    rec.Visibility,
				SourceActorID: rec.SourceActorID,
				Payload:       payload,
				CreatedAt:     rec.CreatedAt,
				UpdatedAt:     now,
			}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); pErr != nil {
				return pErr
			}
			reserved = true
			return nil
		})
		if errors.Is(err, nori.ErrConflict) {
			continue
		}
		if err != nil {
			return false, err
		}
		return reserved, nil
	}
	return false, nori.ErrConflict
}

// Evaluate determines whether tool execution is allowed, denied, or requires approval.
func (s *Service) Evaluate(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (Decision, error) {
	dec, _, err := s.EvaluateWithRule(ctx, scope, tool)
	return dec, err
}

// IncrementUsage atomically reserves one operation on ruleID if present in scope.
func (s *Service) IncrementUsage(ctx context.Context, scope nori.Scope, ruleID string) error {
	_, err := s.ReserveRuleUsage(ctx, scope, ruleID)
	return err
}

func normalizeRule(rule nori.PermissionRule, scope nori.Scope, now time.Time, requireID bool) (nori.PermissionRule, error) {
	rule.ToolName = strings.TrimSpace(rule.ToolName)
	if rule.ToolName == "" {
		return nori.PermissionRule{}, fmt.Errorf("%w: tool_name is required", nori.ErrInvalidID)
	}
	rule.Effect = strings.TrimSpace(rule.Effect)
	if rule.Effect != string(DecisionAllow) && rule.Effect != string(DecisionAsk) && rule.Effect != string(DecisionDeny) {
		return nori.PermissionRule{}, fmt.Errorf("%w: effect must be allow, ask, or deny, got %q", nori.ErrInvalidID, rule.Effect)
	}
	rule.ActorID = strings.TrimSpace(rule.ActorID)
	if rule.ActorID != "" && !nori.ValidID(rule.ActorID) {
		return nori.PermissionRule{}, fmt.Errorf("%w: actor_id %q", nori.ErrInvalidID, rule.ActorID)
	}
	if rule.MaxOperations < 0 {
		return nori.PermissionRule{}, fmt.Errorf("%w: max_operations must be >= 0", nori.ErrInvalidID)
	}
	if rule.UsedOperations < 0 {
		return nori.PermissionRule{}, fmt.Errorf("%w: used_operations must be >= 0", nori.ErrInvalidID)
	}

	rule.Title = strings.TrimSpace(rule.Title)
	rule.AutomationID = strings.TrimSpace(rule.AutomationID)
	rule.ActionClasses = cleanStringSlice(rule.ActionClasses)
	rule.ConnectionIDs = cleanStringSlice(rule.ConnectionIDs)
	rule.Recipients = cleanStringSlice(rule.Recipients)
	rule.ResourceIDs = cleanStringSlice(rule.ResourceIDs)
	rule.Summary = strings.TrimSpace(rule.Summary)
	if rule.ExpiresAt != nil {
		t := rule.ExpiresAt.UTC()
		rule.ExpiresAt = &t
	}

	rule.ID = strings.TrimSpace(rule.ID)
	if rule.ID == "" {
		if requireID {
			return nori.PermissionRule{}, fmt.Errorf("%w: rule id is required", nori.ErrInvalidID)
		}
		rule.ID = deterministicRuleID(rule)
	} else if !nori.ValidID(rule.ID) {
		return nori.PermissionRule{}, fmt.Errorf("%w: rule id %q", nori.ErrInvalidID, rule.ID)
	}

	rule.NamespaceID = scope.NamespaceID
	rule.AgentID = scope.AgentID
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = now
	} else {
		rule.CreatedAt = rule.CreatedAt.UTC()
	}
	rule.UpdatedAt = now
	if rule.Summary == "" {
		rule.Summary = summarizeRule(rule)
	}
	return rule, nil
}

func cleanStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func hasNarrowScope(rule nori.PermissionRule) bool {
	if rule.AutomationID != "" {
		return true
	}
	isWildcard := func(vals []string) bool {
		if len(vals) == 0 {
			return true
		}
		for _, v := range vals {
			if v == "*" {
				return true
			}
		}
		return false
	}
	return !isWildcard(rule.ActionClasses) ||
		!isWildcard(rule.ConnectionIDs) ||
		!isWildcard(rule.Recipients) ||
		!isWildcard(rule.ResourceIDs)
}

func summarizeRule(r nori.PermissionRule) string {
	verb := "Allow"
	switch r.Effect {
	case string(DecisionDeny):
		verb = "Deny"
	case string(DecisionAsk):
		verb = "Ask before"
	}
	tool := r.ToolName
	if tool == "*" {
		tool = "any tool"
	}
	s := fmt.Sprintf("%s %s", verb, tool)
	if len(r.ConnectionIDs) > 0 {
		s += " on " + strings.Join(r.ConnectionIDs, ", ")
	}
	if len(r.ResourceIDs) > 0 {
		s += ", resources " + strings.Join(r.ResourceIDs, ", ")
	}
	if len(r.Recipients) > 0 {
		s += ", to " + strings.Join(r.Recipients, ", ")
	}
	if r.AutomationID != "" {
		s += ", for automation " + r.AutomationID
	}
	if r.MaxOperations > 0 {
		s += fmt.Sprintf(", max %d operations", r.MaxOperations)
	}
	if r.ExpiresAt != nil {
		s += ", until " + r.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return s + "."
}

func deterministicRuleID(rule nori.PermissionRule) string {
	base := fmt.Sprintf("%s\x00%s\x00%s", rule.ToolName, rule.ActorID, rule.Effect)
	var expStr string
	if rule.ExpiresAt != nil && !rule.ExpiresAt.IsZero() {
		expStr = rule.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	if len(rule.ActionClasses) > 0 || len(rule.ConnectionIDs) > 0 || len(rule.Recipients) > 0 || len(rule.ResourceIDs) > 0 || rule.AutomationID != "" || expStr != "" || rule.MaxOperations > 0 {
		extra, _ := json.Marshal([]any{rule.ActionClasses, rule.ConnectionIDs, rule.Recipients, rule.ResourceIDs, rule.AutomationID, expStr, rule.MaxOperations})
		base += "\x00" + string(extra)
	}
	sum := sha256.Sum256([]byte(base))
	return "perm_" + hex.EncodeToString(sum[:8])
}
