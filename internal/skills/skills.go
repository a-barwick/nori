package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

// Service manages reusable playbooks (skills) persisted per (namespace_id, agent_id).
type Service struct {
	store store.Store
	clock func() time.Time
}

// NewService constructs a skills Service backed by st and clock.
func NewService(st store.Store, clock func() time.Time) *Service {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		store: st,
		clock: clock,
	}
}

// Save creates or updates a skill keyed by skill.Slug.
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

// Get loads a skill by slug. Returns nori.ErrNotFound when absent.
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

	var skill nori.Skill
	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindSkill, slug)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(rec.Payload, &skill); err != nil {
			return fmt.Errorf("skills: unmarshal skill %q: %w", slug, err)
		}
		return nil
	})
	if err != nil {
		return nori.Skill{}, err
	}
	return skill, nil
}

// List returns all skills for scope in deterministic ascending slug order.
// When enabledOnly is true, disabled skills are omitted.
func (s *Service) List(ctx context.Context, scope nori.Scope, enabledOnly bool) ([]nori.Skill, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("skills: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}

	var out []nori.Skill
	err := s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind: store.KindSkill,
		})
		if err != nil {
			return err
		}
		out = make([]nori.Skill, 0, len(recs))
		for _, rec := range recs {
			var skill nori.Skill
			if err := json.Unmarshal(rec.Payload, &skill); err != nil {
				return fmt.Errorf("skills: unmarshal skill %q: %w", rec.Key, err)
			}
			if enabledOnly && !skill.Enabled {
				continue
			}
			out = append(out, skill)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Delete removes a skill by slug. Returns nori.ErrNotFound when absent.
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

	return s.store.WithTx(ctx, scope, func(tx store.Tx) error {
		return tx.DeleteRecord(ctx, store.KindSkill, slug, 0)
	})
}
