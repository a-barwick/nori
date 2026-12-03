package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/task"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

const (
	defaultLeaseTTL         = 30 * time.Second
	defaultPollInterval     = 50 * time.Millisecond
	defaultOutboxRetryDelay = 5 * time.Second
	defaultOutboxBatchLimit = 32
	outboxLaneKey           = "outbox"
)

// Config configures the cross-namespace WorkerPool.
type Config struct {
	Store            store.Store
	Conversations    *conversation.Runner
	Tasks            *task.Runner
	Memory           *memory.Service
	Surface          nori.Surface
	WorkerID         string
	Clock            func() time.Time
	LeaseTTL         time.Duration
	PollInterval     time.Duration
	OutboxRetryDelay time.Duration
	Concurrency      int
}

// Pool claims due wakes across namespaces without BYPASSRLS and dispatches
// conversation turns, background task steps, consolidation/dreaming, and
// durable outbox deliveries.
type Pool struct {
	cfg Config
}

// NewPool constructs a Pool with normalized defaults.
func NewPool(cfg Config) *Pool {
	if strings.TrimSpace(cfg.WorkerID) == "" {
		cfg.WorkerID = "worker_" + uuid.NewString()
	}
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.OutboxRetryDelay <= 0 {
		cfg.OutboxRetryDelay = defaultOutboxRetryDelay
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	return &Pool{cfg: cfg}
}

func (p *Pool) now() time.Time {
	return p.cfg.Clock().UTC()
}

// StepOnce claims at most one due wake via Store.ClaimDueWake, executes the
// corresponding lane handler inside an RLS-scoped context, and releases the
// lease cleanly upon normal completion.
func (p *Pool) StepOnce(ctx context.Context) (bool, error) {
	if p == nil || p.cfg.Store == nil {
		return false, errors.New("worker: pool store is nil")
	}

	claim, ok, err := p.cfg.Store.ClaimDueWake(ctx, p.now(), p.cfg.WorkerID, p.cfg.LeaseTTL)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	scope := nori.Scope{
		NamespaceID: claim.NamespaceID,
		AgentID:     claim.AgentID,
	}

	defer func() {
		if ctx.Err() != nil {
			return
		}
		_ = p.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
			return tx.ReleaseLease(ctx, claim.LaneKey, claim.LeaseToken)
		})
	}()

	switch {
	case strings.HasPrefix(claim.LaneKey, "conv:"):
		convID := strings.TrimPrefix(claim.LaneKey, "conv:")
		if p.cfg.Conversations == nil {
			_ = p.clearLaneWake(ctx, scope, claim.LaneKey, claim.LeaseToken)
			return false, nil
		}
		convScope := scope
		convScope.ConversationID = convID
		didWork, runErr := p.cfg.Conversations.RunLane(ctx, convScope, claim.LaneKey, claim.LeaseToken)
		if runErr != nil {
			return didWork, runErr
		}
		drained := p.tryDrainOutboxLeased(ctx, scope)
		return didWork || drained > 0, nil

	case strings.HasPrefix(claim.LaneKey, "task:"):
		taskID := strings.TrimPrefix(claim.LaneKey, "task:")
		if p.cfg.Tasks == nil {
			_ = p.clearLaneWake(ctx, scope, claim.LaneKey, claim.LeaseToken)
			return false, nil
		}
		didWork, stepErr := p.cfg.Tasks.StepLane(ctx, scope, taskID, claim.LeaseToken)
		if stepErr != nil {
			return didWork, stepErr
		}
		drained := p.tryDrainOutboxLeased(ctx, scope)
		return didWork || drained > 0, nil

	case claim.LaneKey == nori.ConsolidateLane():
		if p.cfg.Memory == nil {
			_ = p.clearLaneWake(ctx, scope, claim.LaneKey, claim.LeaseToken)
			return false, nil
		}
		if _, err := p.cfg.Memory.DreamWithLease(ctx, scope, p.cfg.Surface, claim.LeaseToken, p.cfg.LeaseTTL); err != nil {
			return false, err
		}
		return true, nil

	case claim.LaneKey == outboxLaneKey:
		drained, outErr := p.DrainOutboxOnce(ctx, scope)
		if outErr != nil {
			return drained > 0, outErr
		}
		return drained > 0, nil

	default:
		_ = p.clearLaneWake(ctx, scope, claim.LaneKey, claim.LeaseToken)
		return false, nil
	}
}

func (p *Pool) clearLaneWake(ctx context.Context, scope nori.Scope, laneKey, leaseToken string) error {
	return p.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, p.now()); err != nil {
			return err
		}
		return tx.ClearWake(ctx, laneKey)
	})
}

// tryDrainOutboxLeased drains pending outbox rows ONLY when TurnObservers are
// registered and under an acquired outbox lane lease, so concurrent workers
// never double-deliver and observer/drain errors never fail an already-committed
// conversation or task step.
func (p *Pool) tryDrainOutboxLeased(ctx context.Context, scope nori.Scope) int {
	if len(p.cfg.Surface.TurnObservers) == 0 || ctx.Err() != nil {
		return 0
	}
	now := p.now()
	var leaseToken string
	var acquired bool
	_ = p.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		l, err := tx.AcquireLease(ctx, outboxLaneKey, p.cfg.WorkerID, now, p.cfg.LeaseTTL)
		if err != nil {
			return err
		}
		leaseToken = l.Token
		acquired = true
		return nil
	})
	if !acquired {
		return 0
	}
	defer func() {
		if ctx.Err() != nil {
			return
		}
		_ = p.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
			return tx.ReleaseLease(ctx, outboxLaneKey, leaseToken)
		})
	}()
	drained, _ := p.DrainOutboxOnce(ctx, scope)
	return drained
}

// DrainOutboxOnce claims up to 32 ready nori_outbox rows for scope, dispatches
// each event to every Surface.TurnObserver, and marks an event delivered only
// if all observers succeed.
func (p *Pool) DrainOutboxOnce(ctx context.Context, scope nori.Scope) (int, error) {
	if p == nil || p.cfg.Store == nil {
		return 0, errors.New("worker: pool store is nil")
	}
	if err := scope.Validate(); err != nil {
		return 0, err
	}

	now := p.now()
	var batch []nori.OutboxEvent
	if err := p.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		claimed, err := tx.ClaimOutboxBatch(ctx, now, p.cfg.OutboxRetryDelay, defaultOutboxBatchLimit)
		if err != nil {
			return err
		}
		batch = claimed
		if len(batch) > 0 {
			// Ensure a retry wake exists at retryAt in case this process crashes
			// or is SIGKILLed before MarkOutboxDelivered commits. Clear first so
			// ScheduleWake can move due_at forward past an earlier wake.
			retryAt := now.Add(p.cfg.OutboxRetryDelay)
			if err := tx.ClearWake(ctx, outboxLaneKey); err != nil {
				return err
			}
			return tx.ScheduleWake(ctx, outboxLaneKey, retryAt, now, "outbox_retry")
		}

		pending, err := tx.ListOutbox(ctx, false)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			return tx.ClearWake(ctx, outboxLaneKey)
		}
		earliest := pending[0].AvailableAt
		for _, ev := range pending[1:] {
			if ev.AvailableAt.Before(earliest) {
				earliest = ev.AvailableAt
			}
		}
		if err := tx.ClearWake(ctx, outboxLaneKey); err != nil {
			return err
		}
		return tx.ScheduleWake(ctx, outboxLaneKey, earliest, now, "outbox_retry")
	}); err != nil {
		return 0, err
	}

	if len(batch) == 0 {
		return 0, nil
	}

	delivered := 0
	anyFailed := false
	for _, ev := range batch {
		allOK := true
		for _, obs := range p.cfg.Surface.TurnObservers {
			if obs == nil {
				continue
			}
			if err := obs.OnTurnEvent(ctx, ev); err != nil {
				allOK = false
				anyFailed = true
				break
			}
		}
		if !allOK {
			continue
		}

		deliverNow := p.now()
		if err := p.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
			return tx.MarkOutboxDelivered(ctx, ev.ID, deliverNow)
		}); err != nil {
			return delivered, fmt.Errorf("worker: mark outbox %s delivered: %w", ev.ID, err)
		}
		delivered++
	}

	// Reconcile the outbox lane wake so zero stray wakes remain when converged.
	if ctx.Err() == nil {
		reconcileNow := p.now()
		_ = p.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
			remaining, err := tx.ListOutbox(ctx, false)
			if err != nil {
				return err
			}
			if len(remaining) == 0 {
				return tx.ClearWake(ctx, outboxLaneKey)
			}
			earliest := remaining[0].AvailableAt
			for _, ev := range remaining[1:] {
				if ev.AvailableAt.Before(earliest) {
					earliest = ev.AvailableAt
				}
			}
			if !anyFailed && earliest.After(reconcileNow) {
				// Respect future available_at on delayed items; clear first so
				// ScheduleWake can move due_at forward cleanly.
				if err := tx.ClearWake(ctx, outboxLaneKey); err != nil {
					return err
				}
				return tx.ScheduleWake(ctx, outboxLaneKey, earliest, reconcileNow, "outbox_retry")
			}
			if earliest.Before(reconcileNow) {
				earliest = reconcileNow
			}
			if err := tx.ClearWake(ctx, outboxLaneKey); err != nil {
				return err
			}
			return tx.ScheduleWake(ctx, outboxLaneKey, earliest, reconcileNow, "outbox_retry")
		})
	}

	return delivered, nil
}

// Run starts Concurrency worker loops polling at PollInterval until ctx is
// cancelled.
func (p *Pool) Run(ctx context.Context) error {
	if p == nil || p.cfg.Store == nil {
		return errors.New("worker: pool store is nil")
	}

	var wg sync.WaitGroup
	for i := 0; i < p.cfg.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.runLoop(ctx)
		}()
	}
	wg.Wait()
	return nil
}

func (p *Pool) runLoop(ctx context.Context) {
	timer := time.NewTimer(p.cfg.PollInterval)
	defer timer.Stop()

	for {
		if ctx.Err() != nil {
			return
		}

		didWork, err := p.StepOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if didWork && err == nil {
			continue
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(p.cfg.PollInterval)

		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}
