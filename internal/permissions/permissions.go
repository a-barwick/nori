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

	rule.ToolName = strings.TrimSpace(rule.ToolName)
	if rule.ToolName == "" {
		return nori.PermissionRule{}, fmt.Errorf("%w: tool_name is required", nori.ErrInvalidID)
	}
	rule.Effect = strings.TrimSpace(rule.Effect)
	if rule.Effect != string(DecisionAllow) && rule.Effect != string(DecisionDeny) {
		return nori.PermissionRule{}, fmt.Errorf("%w: effect must be allow or deny, got %q", nori.ErrInvalidID, rule.Effect)
	}
	rule.ActorID = strings.TrimSpace(rule.ActorID)
	if rule.ActorID != "" && !nori.ValidID(rule.ActorID) {
		return nori.PermissionRule{}, fmt.Errorf("%w: actor_id %q", nori.ErrInvalidID, rule.ActorID)
	}

	rule.ID = strings.TrimSpace(rule.ID)
	if rule.ID == "" {
		rule.ID = deterministicRuleID(rule.ToolName, rule.ActorID, rule.Effect)
	} else if !nori.ValidID(rule.ID) {
		return nori.PermissionRule{}, fmt.Errorf("%w: rule id %q", nori.ErrInvalidID, rule.ID)
	}

	now := s.clock().UTC()
	rule.NamespaceID = scope.NamespaceID
	rule.AgentID = scope.AgentID
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = now
	} else {
		rule.CreatedAt = rule.CreatedAt.UTC()
	}

	payload, err := json.Marshal(rule)
	if err != nil {
		return nori.PermissionRule{}, fmt.Errorf("permissions: marshal rule: %w", err)
	}

	sourceActor := rule.ActorID
	if sourceActor == "" && nori.ValidID(scope.ActorID) {
		sourceActor = scope.ActorID
	}

	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindPermissionRule,
			Key:           rule.ID,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     rule.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{})
		return err
	})
	if err != nil {
		return nori.PermissionRule{}, err
	}
	return rule, nil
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
			rules = append(rules, rule)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rules, nil
}

// Evaluate determines whether tool execution is allowed, denied, or requires approval.
// Precedence:
//  1. Actor-specific rules override agent-wide rules; within the matching tier,
//     explicit deny overrides allow.
//  2. If no actor-specific rule matches, agent-wide rules apply (explicit deny
//     overrides allow).
//  3. If no standing rule matches, defaults to DecisionAsk when tool.NeedsApproval
//     is true, otherwise DecisionAllow.
func (s *Service) Evaluate(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (Decision, error) {
	rules, err := s.ListRules(ctx, scope)
	if err != nil {
		return "", err
	}

	var actorAllow, actorDeny bool
	var agentAllow, agentDeny bool

	for _, rule := range rules {
		if rule.ToolName != tool.Spec.Name && rule.ToolName != "*" {
			continue
		}

		if rule.ActorID != "" {
			if scope.ActorID == "" || rule.ActorID != scope.ActorID {
				continue
			}
			switch rule.Effect {
			case string(DecisionDeny):
				actorDeny = true
			case string(DecisionAllow):
				actorAllow = true
			}
			continue
		}

		switch rule.Effect {
		case string(DecisionDeny):
			agentDeny = true
		case string(DecisionAllow):
			agentAllow = true
		}
	}

	if actorDeny {
		return DecisionDeny, nil
	}
	if actorAllow {
		return DecisionAllow, nil
	}
	if agentDeny {
		return DecisionDeny, nil
	}
	if agentAllow {
		return DecisionAllow, nil
	}
	if tool.NeedsApproval {
		return DecisionAsk, nil
	}
	return DecisionAllow, nil
}

func deterministicRuleID(toolName, actorID, effect string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s", toolName, actorID, effect)))
	return "perm_" + hex.EncodeToString(sum[:8])
}
