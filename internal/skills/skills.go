package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

// Service manages reusable playbooks (skills) persisted per (namespace_id, agent_id),
// merging optional host-supplied built-in skills with stored overrides.
type Service struct {
	store    store.Store
	clock    func() time.Time
	builtins map[string]nori.Skill
}

// NewService constructs a skills Service backed by st, clock, and optional
// host-supplied built-in skills.
func NewService(st store.Store, clock func() time.Time, builtins ...nori.Skill) *Service {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	builtinMap := make(map[string]nori.Skill, len(builtins))
	for _, b := range builtins {
		slug := strings.TrimSpace(b.Slug)
		if !nori.ValidID(slug) {
			continue
		}
		b.Slug = slug
		b.Name = strings.TrimSpace(b.Name)
		if b.Name == "" {
			b.Name = slug
		}
		b.Description = strings.TrimSpace(b.Description)
		b.Builtin = true
		b.Customized = false
		builtinMap[slug] = b
	}
	return &Service{
		store:    st,
		clock:    clock,
		builtins: builtinMap,
	}
}

func isCustomizedFromBuiltin(skill, builtin nori.Skill) bool {
	return skill.Name != builtin.Name ||
		skill.Description != builtin.Description ||
		skill.Body != builtin.Body ||
		skill.Enabled != builtin.Enabled
}

// Save creates or updates a skill keyed by skill.Slug. For built-in slugs,
// Save persists a tenant-scoped override and computes Builtin=true and Customized.
func (s *Service) Save(ctx context.Context, scope nori.Scope, skill nori.Skill) (nori.Skill, error) {
	if s == nil || s.store == nil {
		return nori.Skill{}, errors.New("skills: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.Skill{}, err
	}

	skill.Slug = strings.TrimSpace(skill.Slug)
	if !nori.ValidID(skill.Slug) {
		return nori.Skill{}, fmt.Errorf("%w: skill slug %q", nori.ErrInvalidID, skill.Slug)
	}
	skill.Name = strings.TrimSpace(skill.Name)
	if skill.Name == "" {
		skill.Name = skill.Slug
	}
	skill.Description = strings.TrimSpace(skill.Description)
	now := s.clock().UTC()
	skill.UpdatedAt = now

	if builtin, isBuiltin := s.builtins[skill.Slug]; isBuiltin {
		skill.Builtin = true
		skill.Customized = isCustomizedFromBuiltin(skill, builtin)
	} else {
		skill.Builtin = false
		skill.Customized = false
	}

	payload, err := json.Marshal(skill)
	if err != nil {
		return nori.Skill{}, fmt.Errorf("skills: marshal skill: %w", err)
	}

	sourceActor := ""
	if nori.ValidID(scope.ActorID) {
		sourceActor = scope.ActorID
	}

	err = s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindSkill,
			Key:           skill.Slug,
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: sourceActor,
			Payload:       payload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{})
		return err
	})
	if err != nil {
		return nori.Skill{}, err
	}
	return skill, nil
}

// Get loads a skill by slug, merging any stored override with host-supplied
// built-in defaults. Returns nori.ErrNotFound when absent.
func (s *Service) Get(ctx context.Context, scope nori.Scope, slug string) (nori.Skill, error) {
	if s == nil || s.store == nil {
		return nori.Skill{}, errors.New("skills: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.Skill{}, err
	}
	slug = strings.TrimSpace(slug)
	if !nori.ValidID(slug) {
		return nori.Skill{}, fmt.Errorf("%w: skill slug %q", nori.ErrInvalidID, slug)
	}

	builtin, isBuiltin := s.builtins[slug]

	var skill nori.Skill
	var foundStored bool
	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindSkill, slug)
		if errors.Is(err, nori.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(rec.Payload, &skill); err != nil {
			return fmt.Errorf("skills: unmarshal skill %q: %w", slug, err)
		}
		foundStored = true
		return nil
	})
	if err != nil {
		return nori.Skill{}, err
	}

	if foundStored {
		if isBuiltin {
			skill.Builtin = true
			skill.Customized = isCustomizedFromBuiltin(skill, builtin)
		} else {
			skill.Builtin = false
			skill.Customized = false
		}
		return skill, nil
	}
	if isBuiltin {
		return builtin, nil
	}
	return nori.Skill{}, nori.ErrNotFound
}

// List returns all skills for scope in deterministic ascending slug order,
// merging host-supplied built-in skills with stored overrides.
// When enabledOnly is true, disabled skills are omitted.
func (s *Service) List(ctx context.Context, scope nori.Scope, enabledOnly bool) ([]nori.Skill, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("skills: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}

	merged := make(map[string]nori.Skill, len(s.builtins))
	for slug, b := range s.builtins {
		merged[slug] = b
	}

	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind: store.KindSkill,
		})
		if err != nil {
			return err
		}
		for _, rec := range recs {
			var skill nori.Skill
			if err := json.Unmarshal(rec.Payload, &skill); err != nil {
				return fmt.Errorf("skills: unmarshal skill %q: %w", rec.Key, err)
			}
			if builtin, isBuiltin := s.builtins[skill.Slug]; isBuiltin {
				skill.Builtin = true
				skill.Customized = isCustomizedFromBuiltin(skill, builtin)
			} else {
				skill.Builtin = false
				skill.Customized = false
			}
			merged[skill.Slug] = skill
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]nori.Skill, 0, len(merged))
	for _, skill := range merged {
		if enabledOnly && !skill.Enabled {
			continue
		}
		out = append(out, skill)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

// Delete removes a user-defined skill by slug. Returns nori.ErrBuiltinProtected
// for built-in slugs and nori.ErrNotFound when absent.
func (s *Service) Delete(ctx context.Context, scope nori.Scope, slug string) error {
	if s == nil || s.store == nil {
		return errors.New("skills: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	slug = strings.TrimSpace(slug)
	if !nori.ValidID(slug) {
		return fmt.Errorf("%w: skill slug %q", nori.ErrInvalidID, slug)
	}
	if _, isBuiltin := s.builtins[slug]; isBuiltin {
		return nori.ErrBuiltinProtected
	}

	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		return tx.DeleteRecord(ctx, store.KindSkill, slug, 0)
	})
}

// Reset reverts a customized built-in skill back to its host-supplied default
// by deleting any stored override record. Returns nori.ErrNotFound if slug is
// not a registered built-in skill.
func (s *Service) Reset(ctx context.Context, scope nori.Scope, slug string) (nori.Skill, error) {
	if s == nil || s.store == nil {
		return nori.Skill{}, errors.New("skills: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.Skill{}, err
	}
	slug = strings.TrimSpace(slug)
	if !nori.ValidID(slug) {
		return nori.Skill{}, fmt.Errorf("%w: skill slug %q", nori.ErrInvalidID, slug)
	}
	builtin, isBuiltin := s.builtins[slug]
	if !isBuiltin {
		return nori.Skill{}, nori.ErrNotFound
	}

	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, store.KindSkill, slug, 0); err != nil && !errors.Is(err, nori.ErrNotFound) {
			return err
		}
		return nil
	})
	if err != nil {
		return nori.Skill{}, err
	}
	return builtin, nil
}
