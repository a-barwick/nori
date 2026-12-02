package nori

import (
	"errors"
	"fmt"
)

const MaxIDLength = 128

var (
	ErrInvalidID            = errors.New("nori: invalid identifier")
	ErrMissingScope         = errors.New("nori: namespace_id and agent_id are required")
	ErrNotFound             = errors.New("nori: not found")
	ErrConflict             = errors.New("nori: revision conflict")
	ErrUnauthorized         = errors.New("nori: unauthorized")
	ErrLeaseHeld            = errors.New("nori: lease already held")
	ErrLeaseLost            = errors.New("nori: lease lost or expired")
	ErrQuotaExceeded        = errors.New("nori: quota exceeded")
	ErrRateLimited          = errors.New("nori: rate limit exceeded")
	ErrConcurrencyLimited   = errors.New("nori: in-flight concurrency limit exceeded")
	ErrDuplicateStorm       = errors.New("nori: duplicate request storm detected")
	ErrCircuitOpen          = errors.New("nori: model circuit breaker open")
	ErrLiveCallBlocked      = errors.New("nori: non-loopback model call blocked during tests")
	ErrNonRetryableEffect   = errors.New("nori: non-retryable external effect requires confirmation")
	ErrBusy                 = errors.New("nori: resource busy")
	ErrPaused               = errors.New("nori: execution paused")
	ErrTaintedActionBlocked = errors.New("nori: destructive action blocked in tainted task run")
	ErrApprovalRequired     = errors.New("nori: explicit approval required")
	ErrBudgetExceeded       = errors.New("nori: spending budget exceeded")
	ErrBuiltinProtected     = errors.New("nori: built-in skill cannot be deleted")
)

// Audience controls who participates in a conversation and which memories may
// be recalled or extracted within it.
type Audience string

const (
	AudiencePrivate Audience = "private"
	AudienceShared  Audience = "shared"
)

// Valid reports whether a is a known audience value.
func (a Audience) Valid() bool {
	return a == AudiencePrivate || a == AudienceShared
}

// Visibility controls where a Core Memory or Daily Log entry can be recalled.
type Visibility string

const (
	VisibilityActorPrivate Visibility = "actor_private"
	VisibilityAgentShared  Visibility = "agent_shared"
)

// Valid reports whether v is a known visibility value.
func (v Visibility) Valid() bool {
	return v == VisibilityActorPrivate || v == VisibilityAgentShared
}

// ValidID reports whether s matches ^[a-zA-Z0-9._-]{1,128}$ with zero slashes
// or colons so identifiers can embed directly in URL path segments.
func ValidID(s string) bool {
	if len(s) == 0 || len(s) > MaxIDLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '.' || c == '_' || c == '-'
		if !isAlpha && !isDigit && !isPunct {
			return false
		}
	}
	return true
}

// Scope identifies the tenant namespace, agent, and optional conversation/actor
// context for every storage and runtime operation.
type Scope struct {
	NamespaceID    string   `json:"namespace_id"`
	AgentID        string   `json:"agent_id"`
	ConversationID string   `json:"conversation_id,omitempty"`
	ActorID        string   `json:"actor_id,omitempty"`
	ActorName      string   `json:"actor_name,omitempty"`
	Audience       Audience `json:"audience,omitempty"`
	IsAdmin        bool     `json:"is_admin,omitempty"`
}

// Validate checks that required scope identifiers are present and valid.
func (s Scope) Validate() error {
	if s.NamespaceID == "" || s.AgentID == "" {
		return ErrMissingScope
	}
	if !ValidID(s.NamespaceID) {
		return fmt.Errorf("%w: namespace_id %q", ErrInvalidID, s.NamespaceID)
	}
	if !ValidID(s.AgentID) {
		return fmt.Errorf("%w: agent_id %q", ErrInvalidID, s.AgentID)
	}
	if s.ConversationID != "" && !ValidID(s.ConversationID) {
		return fmt.Errorf("%w: conversation_id %q", ErrInvalidID, s.ConversationID)
	}
	if s.ActorID != "" && !ValidID(s.ActorID) {
		return fmt.Errorf("%w: actor_id %q", ErrInvalidID, s.ActorID)
	}
	if s.Audience != "" && !s.Audience.Valid() {
		return fmt.Errorf("%w: audience %q", ErrInvalidID, s.Audience)
	}
	return nil
}

// EffectiveAudience returns AudiencePrivate when Audience is unset.
func (s Scope) EffectiveAudience() Audience {
	if s.Audience == "" {
		return AudiencePrivate
	}
	return s.Audience
}

// ConversationLane returns the per-conversation lease lane key.
func ConversationLane(conversationID string) string {
	return "conv:" + conversationID
}

// ConsolidateLane returns the per-agent memory consolidation and dreaming lane key.
func ConsolidateLane() string {
	return "consolidate"
}

// TaskLane returns the per-task lease lane key.
func TaskLane(taskID string) string {
	return "task:" + taskID
}

// ValidLaneKey reports whether lane is a well-formed lease/wake lane key.
func ValidLaneKey(lane string) bool {
	if lane == ConsolidateLane() {
		return true
	}
	if len(lane) > 5 && lane[:5] == "conv:" {
		return ValidID(lane[5:])
	}
	if len(lane) > 5 && lane[:5] == "task:" {
		return ValidID(lane[5:])
	}
	return ValidID(lane)
}
