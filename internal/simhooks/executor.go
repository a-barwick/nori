package simhooks

import (
	"context"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/skills"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/store/memstore"
	"github.com/a-barwick/nori/internal/task"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/internal/worker"
	"github.com/a-barwick/nori/pkg/nori"
)

// ExecutorConfig configures a single-threaded DeterministicExecutor.
type ExecutorConfig struct {
	Seed             uint64
	StartTime        time.Time
	Surface          nori.Surface
	Faults           FaultConfig
	WorkerID         string
	LeaseTTL         time.Duration
	OutboxRetryDelay time.Duration
	ContextTimeout   time.Duration
	MaxTaskSteps     int
	GuardConfig      llmguard.Config
}

// DeterministicExecutor coordinates VirtualClock, SeededRNG, memstore.Store,
// FaultStore, llmguard.Guard, QuotaGate, Permissions, Skills, Extensions,
// Memory, ConversationRunner, TaskRunner, and WorkerPool for seeded
// deterministic simulations.
type DeterministicExecutor struct {
	Seed          uint64
	Clock         *VirtualClock
	RNG           *SeededRNG
	MemStore      *memstore.Store
	FaultStore    *FaultStore
	Guard         *llmguard.Guard
	QuotaGate     nori.QuotaGate
	Permissions   *permissions.Service
	Skills        *skills.Service
	Extensions    *extensions.Registry
	Memory        *memory.Service
	Conversations *conversation.Runner
	Tasks         *task.Runner
	Worker        *worker.Pool
	StreamBroker  *worker.StreamBroker
	Events        *worker.EventStream
	Surface       nori.Surface
	WorkerID      string
	LeaseTTL      time.Duration
	OutboxRetry   time.Duration
}

// NewDeterministicExecutor constructs a fully wired deterministic simulation runtime.
func NewDeterministicExecutor(cfg ExecutorConfig) *DeterministicExecutor {
	clock := NewVirtualClock(cfg.StartTime)
	rng := NewSeededRNG(cfg.Seed)

	memSt := memstore.New()
	memSt.SetIDGenerator(func() string {
		return rng.ID("tok")
	})
	faultSt := NewFaultStore(memSt, rng, cfg.Faults)

	workerID := cfg.WorkerID
	if workerID == "" {
		workerID = "sim_worker_1"
	}
	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = 10 * time.Second
	}
	outboxRetry := cfg.OutboxRetryDelay
	if outboxRetry <= 0 {
		outboxRetry = 2 * time.Second
	}
	contextTimeout := cfg.ContextTimeout
	if contextTimeout <= 0 {
		contextTimeout = 20 * time.Millisecond
	}
	maxTaskSteps := cfg.MaxTaskSteps
	if maxTaskSteps <= 0 {
		maxTaskSteps = 12
	}

	surface := cfg.Surface
	if surface.QuotaGate == nil {
		rawQuota := usage.NewQuotaGate(faultSt, clock.Now)
		surface.QuotaGate = NewDeterministicQuotaGate(rawQuota, rng)
	}

	guardCfg := cfg.GuardConfig
	guardCfg.Now = clock.Now
	if guardCfg.GlobalMaxPerMinute <= 0 {
		guardCfg.GlobalMaxPerMinute = 100000
	}
	if guardCfg.GlobalMaxInFlight <= 0 {
		guardCfg.GlobalMaxInFlight = 256
	}
	if guardCfg.DuplicateMax <= 0 {
		guardCfg.DuplicateMax = 10000
	}
	if guardCfg.AbortBreakerThreshold <= 0 {
		guardCfg.AbortBreakerThreshold = 10000
	}
	if guardCfg.ProviderErrorBreakerThreshold <= 0 {
		guardCfg.ProviderErrorBreakerThreshold = 10000
	}
	guard := llmguard.New(guardCfg)

	idGen := func() string { return rng.ID("id") }

	permSvc := permissions.NewService(faultSt, clock.Now)
	skillSvc := skills.NewService(faultSt, clock.Now, surface.BuiltinSkills...)
	extReg := extensions.NewRegistry(surface.Extensions...)
	memSvc := memory.NewService(faultSt, guard, clock.Now, func() string { return rng.ID("mem") })

	broker := worker.NewStreamBroker()

	convRunner := conversation.NewRunner(conversation.Config{
		Store:           faultSt,
		Guard:           guard,
		Memory:          memSvc,
		Skills:          skillSvc,
		Permissions:     permSvc,
		Extensions:      extReg,
		Surface:         surface,
		Clock:           clock.Now,
		IDGen:           func() string { return rng.ID("conv") },
		LeaseTTL:        leaseTTL,
		ContextTimeout:  contextTimeout,
		EphemeralStream: broker,
	})

	taskRunner := task.NewRunner(task.Config{
		Store:          faultSt,
		Guard:          guard,
		Memory:         memSvc,
		Skills:         skillSvc,
		Permissions:    permSvc,
		Extensions:     extReg,
		Surface:        surface,
		Clock:          clock.Now,
		IDGen:          idGen,
		LeaseTTL:       leaseTTL,
		MaxSteps:       maxTaskSteps,
		ContextTimeout: contextTimeout,
	})
	convRunner.SetTaskCommandHandler(taskRunner)

	pool := worker.NewPool(worker.Config{
		Store:            faultSt,
		Conversations:    convRunner,
		Tasks:            taskRunner,
		Memory:           memSvc,
		Surface:          surface,
		WorkerID:         workerID,
		Clock:            clock.Now,
		LeaseTTL:         leaseTTL,
		PollInterval:     10 * time.Millisecond,
		OutboxRetryDelay: outboxRetry,
		Concurrency:      1,
	})

	return &DeterministicExecutor{
		Seed:          cfg.Seed,
		Clock:         clock,
		RNG:           rng,
		MemStore:      memSt,
		FaultStore:    faultSt,
		Guard:         guard,
		QuotaGate:     surface.QuotaGate,
		Permissions:   permSvc,
		Skills:        skillSvc,
		Extensions:    extReg,
		Memory:        memSvc,
		Conversations: convRunner,
		Tasks:         taskRunner,
		Worker:        pool,
		StreamBroker:  broker,
		Events:        worker.NewEventStreamWithBroker(faultSt, broker),
		Surface:       surface,
		WorkerID:      workerID,
		LeaseTTL:      leaseTTL,
		OutboxRetry:   outboxRetry,
	}
}

// Advance moves the virtual clock forward by d.
func (e *DeterministicExecutor) Advance(d time.Duration) time.Time {
	return e.Clock.Advance(d)
}

// StepOnce claims and executes at most one due wake deterministically.
func (e *DeterministicExecutor) StepOnce(ctx context.Context) (bool, error) {
	return e.Worker.StepOnce(ctx)
}

// DrainOutbox attempts one outbox delivery batch for each scope.
func (e *DeterministicExecutor) DrainOutbox(ctx context.Context, scopes ...nori.Scope) (int, error) {
	total := 0
	for _, sc := range scopes {
		n, err := e.Worker.DrainOutboxOnce(ctx, sc)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// DrainUntilQuiescent disables faults, advances virtual time past any expired
// leases or retry delays, and steps the worker and outbox until no wakes or
// undelivered outbox rows remain (up to maxSteps iterations).
func (e *DeterministicExecutor) DrainUntilQuiescent(
	ctx context.Context,
	maxSteps int,
	stepAdvance time.Duration,
	scopes []nori.Scope,
) (int, error) {
	e.FaultStore.DisableFaults()
	if maxSteps <= 0 {
		maxSteps = 200
	}
	if stepAdvance <= 0 {
		stepAdvance = e.LeaseTTL + e.OutboxRetry + time.Second
	}

	steps := 0
	for steps < maxSteps {
		progress := false

		for steps < maxSteps {
			didWork, err := e.Worker.StepOnce(ctx)
			steps++
			if err != nil {
				return steps, err
			}
			if !didWork {
				break
			}
			progress = true
		}

		for _, sc := range scopes {
			delivered, err := e.Worker.DrainOutboxOnce(ctx, sc)
			if err != nil {
				return steps, err
			}
			if delivered > 0 {
				progress = true
			}
		}

		if !progress {
			// Advance past any lease expiry or outbox retry delay and probe once more.
			e.Clock.Advance(stepAdvance)

			didWork, err := e.Worker.StepOnce(ctx)
			steps++
			if err != nil {
				return steps, err
			}
			outboxProgress := false
			for _, sc := range scopes {
				delivered, err := e.Worker.DrainOutboxOnce(ctx, sc)
				if err != nil {
					return steps, err
				}
				if delivered > 0 {
					outboxProgress = true
				}
			}
			if !didWork && !outboxProgress {
				if e.isQuiescent(ctx, scopes) {
					return steps, nil
				}
			}
		}
	}
	return steps, nil
}

func (e *DeterministicExecutor) isQuiescent(ctx context.Context, scopes []nori.Scope) bool {
	now := e.Clock.Now()
	for _, sc := range scopes {
		adminScope := sc
		adminScope.IsAdmin = true
		quiescent := true
		err := e.MemStore.WithTx(ctx, adminScope, func(tx store.Tx) error {
			wakes, err := tx.ListDueWakes(ctx, now)
			if err != nil {
				return err
			}
			if len(wakes) > 0 {
				quiescent = false
				return nil
			}
			outbox, err := tx.ListOutbox(ctx, false)
			if err != nil {
				return err
			}
			if len(outbox) > 0 {
				quiescent = false
			}
			return nil
		})
		if err != nil || !quiescent {
			return false
		}
	}
	return true
}

// Digest returns the bit-for-bit deterministic SHA-256 hex digest of MemStore.
func (e *DeterministicExecutor) Digest() string {
	return e.MemStore.Digest()
}

// Close shuts down the underlying MemStore.
func (e *DeterministicExecutor) Close() error {
	return e.MemStore.Close()
}
