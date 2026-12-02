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

// SaveRule validates and persists a standing permission rule for scope.
func (s *Service) SaveRule(ctx context.Context, scope nori.Scope, rule nori.PermissionRule) (nori.PermissionRule, error) {
	if s == nil || s.store == nil {
		return nori.PermissionRule{}, errors.New("permissions: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.PermissionRule{}, err
	}

	normalized, err := normalizeRule(rule, scope, s.clock().UTC(), false)
	if err != nil {
		return nori.PermissionRule{}, err
	}

	payload, err := json.Marshal(normalized)
	if err != nil {
		return nori.PermissionRule{}, fmt.Errorf("permissions: marshal rule: %w", err)
	}

	sourceActor := normalized.ActorID
	if sourceActor == "" && nori.ValidID(scope.ActorID) {
		sourceActor = scope.ActorID
	}

	var storedRev int64
	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, txErr := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindPermissionRule,
			Key:           normalized.ID,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     normalized.CreatedAt,
			UpdatedAt:     normalized.UpdatedAt,
		}, store.PutRecordOpts{})
		if txErr != nil {
			return txErr
		}
		storedRev = rec.Revision
		return nil
	})
	if err != nil {
		return nori.PermissionRule{}, err
	}
	normalized.Revision = storedRev
	return normalized, nil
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
		if normalized.UsedOperations == 0 && existing.UsedOperations > 0 && rule.UsedOperations == 0 {
			normalized.UsedOperations = existing.UsedOperations
		}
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

// EvaluateWithRule evaluates standing permission rules and returns both the
// decision and the matched rule ID (if any).
func (s *Service) EvaluateWithRule(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (Decision, string, error) {
	rules, err := s.ListRules(ctx, scope)
	if err != nil {
		return "", "", err
	}

	now := s.clock().UTC()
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
		if rule.Effect == string(DecisionAllow) && hasNarrowScope(rule) {
			continue
		}

		if rule.ActorID != "" {
			if scope.ActorID == "" || rule.ActorID != scope.ActorID {
				continue
			}
			switch rule.Effect {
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

		switch rule.Effect {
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
		return DecisionDeny, actorDenyID, nil
	}
	if actorAskID != "" {
		return DecisionAsk, actorAskID, nil
	}
	if actorAllowID != "" {
		return DecisionAllow, actorAllowID, nil
	}
	if agentDenyID != "" {
		return DecisionDeny, agentDenyID, nil
	}
	if agentAskID != "" {
		return DecisionAsk, agentAskID, nil
	}
	if agentAllowID != "" {
		return DecisionAllow, agentAllowID, nil
	}
	if tool.NeedsApproval {
		return DecisionAsk, "", nil
	}
	return DecisionAllow, "", nil
}

// Evaluate determines whether tool execution is allowed, denied, or requires approval.
func (s *Service) Evaluate(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (Decision, error) {
	dec, _, err := s.EvaluateWithRule(ctx, scope, tool)
	return dec, err
}

// IncrementUsage increments UsedOperations on ruleID if present in scope.
func (s *Service) IncrementUsage(ctx context.Context, scope nori.Scope, ruleID string) error {
	if s == nil || s.store == nil || !nori.ValidID(ruleID) {
		return nil
	}
	now := s.clock().UTC()
	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindPermissionRule, ruleID)
		if err != nil {
			if errors.Is(err, nori.ErrNotFound) {
				return nil
			}
			return err
		}
		var rule nori.PermissionRule
		if err := json.Unmarshal(rec.Payload, &rule); err != nil {
			return err
		}
		rule.UsedOperations++
		rule.UpdatedAt = now
		payload, err := json.Marshal(rule)
		if err != nil {
			return err
		}
		_, err = tx.PutRecord(ctx, store.Record{
			NamespaceID:   rec.NamespaceID,
			AgentID:       rec.AgentID,
			Kind:          store.KindPermissionRule,
			Key:           rec.Key,
			Visibility:    rec.Visibility,
			SourceActorID: rec.SourceActorID,
			Payload:       payload,
			CreatedAt:     rec.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: rec.Revision})
		return err
	})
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
	return !isWildcard(rule.ConnectionIDs) || !isWildcard(rule.Recipients) || !isWildcard(rule.ResourceIDs)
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
	if len(rule.ConnectionIDs) > 0 || len(rule.Recipients) > 0 || len(rule.ResourceIDs) > 0 || rule.AutomationID != "" {
		extra, _ := json.Marshal([]any{rule.ConnectionIDs, rule.Recipients, rule.ResourceIDs, rule.AutomationID})
		base += "\x00" + string(extra)
	}
	sum := sha256.Sum256([]byte(base))
	return "perm_" + hex.EncodeToString(sum[:8])
}
