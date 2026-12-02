# Nori

Nori is a Go agent runtime for multi-conversation applications. One runtime serves both single-user threads and multi-participant channels, keeping background task work separated from interactive conversation turns.

## Architecture

A host application embeds `pkg/runtime` and supplies a `nori.Surface` describing identity, formatting, model resolution, quotas, advisory context providers, durable turn observers, and tool extensions.

```
Host application (Surface: Identity, ModelResolver, QuotaGate, ContextProviders, TurnObservers, Extensions)
        |
        v
   pkg/runtime.Runtime
        |-- ConversationRunner   outer chat loop, tool acks, task commands (dispatch/steer/answer/stop/hold)
        |-- TaskRunner           background step loop, idempotent tool records, taint blocking, approvals
        |-- Memory Service       3-layer audience-scoped memory (CoreMemory, DailyLogEntry, WorkingMemory)
        |-- WorkerPool & Stream  distributed lane leases, nori_outbox delivery, Last-Event-ID event replay
        |-- llmguard             rate limits, concurrency caps, duplicate storm detection, circuit breakers
        v
   Storage backend (Postgres 18 with FORCE RLS, or in-memory parity store)
```

### Core components

- **Two-loop execution (`ConversationRunner` and `TaskRunner`):** The outer loop handles conversation turns with only fast control tools (`dispatch`, `steer`, `answer`, `stop`, `hold`, `remember`, `forget`, `react`), so chat replies do not wait on multi-step tool work. Background work runs in `TaskRunner` steps on separate per-task leases.
- **Multi-tenant scope and Postgres 18 `FORCE RLS`:** Every record is keyed by `(namespace_id, agent_id, ...)` with identifiers validated against `^[a-zA-Z0-9._-]{1,128}$`. Migrations run as `nori_migrator`, while runtime queries execute as the non-owner, `NOBYPASSRLS` `nori_app` role inside transactions that set `app.current_namespace` and `app.current_agent`. `WorkerPool` claims due work through a narrow `SECURITY DEFINER` function (`nori_claim_due_wake`) that returns only `(namespace_id, agent_id, lane_key, lease_token)` with zero payload columns.
- **Audience-scoped 3-layer memory:** Every conversation declares `AudiencePrivate` or `AudienceShared`. Facts extracted from a `private` conversation receive `VisibilityActorPrivate` provenance tied to `source_actor_id` and are not recalled in `shared` channels. Facts extracted from a `shared` conversation receive `VisibilityAgentShared`. Compaction updates rolling `WorkingMemory` with verbatim user quotes, and `Dream` merges duplicate `CoreMemory` entries within each visibility partition.
- **Crash-safe tool execution and untrusted-data tainting:** Host extensions declare an `EffectClass` (`read`, `idempotent_write`, or `non_retryable_external`) and receive a deterministic `IdempotencyKey` computed as `sha256(task_id, step, call_id)`. Crash recovery replays `read` and `idempotent_write` calls while blocking automatic replay of `non_retryable_external` calls until confirmed. Reading output from any tool marked `UntrustedOutput` taints the task run and blocks tools marked `Destructive` for the remainder of that run.
- **Cross-process events and durable outbox:** Turn and task transitions append sequenced rows to `nori_events` for `Last-Event-ID` replay and emit Postgres `NOTIFY` wakeups. `TurnObserver` callbacks enqueue into `nori_outbox` inside the turn settlement transaction for at-least-once delivery with an `event_id` idempotency token.
- **Model guardrails and optional OTLP tracing:** `llmguard` enforces timeouts, per-target and global rate limits, concurrency caps, duplicate-request storm detection, circuit breakers, deterministic tool ordering, and pre-call `QuotaGate` reservations. OpenInference OTLP trace export defaults to disabled (`TracingOptions.Enabled = false`). When enabled, `RedactingExporter` strips non-allowlisted attributes, scrubs secrets and emails, and enforces a monthly span cap.

## Installation

Nori requires Go 1.26 or newer.

```bash
go get github.com/a-barwick/nori
```

## Quickstart

This example boots `Runtime` with the in-memory parity store and an OpenAI-compatible `/chat/completions` endpoint, then executes one synchronous conversation turn.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

func main() {
	ctx := context.Background()

	st := runtime.NewMemStore()
	defer st.Close()

	resolver := runtime.NewOpenAICompatResolver(runtime.OpenAICompatConfig{
		BaseURL: "https://api.openai.com/v1", // or "http://127.0.0.1:11434/v1" for Ollama
		APIKey:  os.Getenv("OPENAI_API_KEY"),
		Model:   "gpt-4o-mini",
	})

	rt, err := runtime.New(st, nori.Surface{
		Identity:      "You are Nori, a concise assistant for the engineering team.",
		ModelResolver: resolver,
	}, runtime.Options{})
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	scope := nori.Scope{
		NamespaceID:    "org_acme",
		AgentID:        "nori",
		ConversationID: "thread_1",
		ActorID:        "user_1",
		ActorName:      "Sam",
		Audience:       nori.AudiencePrivate,
	}

	turn, err := rt.ExecuteTurnSync(ctx, scope, nori.AudiencePrivate, nori.Input{
		ID:   "in_1",
		Text: "Give me two dinner ideas using mushrooms and pasta.",
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(turn.ReplyText)
}
```

For asynchronous background task execution and outbox delivery, enqueue turns with `rt.EnqueueInput`, run one or more worker loops with `rt.RunWorker(ctx)`, and subscribe to committed events with `rt.ReplayAndStreamEvents`.

To connect an MCP server as a host extension, implement `runtime.MCPClient` and register `runtime.NewMCPExtension("my-mcp", client, nori.EffectRead, false)` inside `Surface.Extensions`.

To run against Postgres 18 instead of `NewMemStore()`, run `runtime.MigratePostgres(ctx, migratorURL)` as the `nori_migrator` database owner role, then call `runtime.OpenPostgres(ctx, runtime.PostgresConfig{...})` using the non-owner `nori_app` role.

## Packages

| Path | Role |
| --- | --- |
| `pkg/nori` | Public domain types (`Conversation`, `Turn`, `TaskRun`, `CoreMemory`, `Event`, `OutboxEvent`), error sentinels, and host `Surface` interfaces. |
| `pkg/runtime` | Public `Runtime` facade, Postgres 18 and `memstore` constructors, OpenAI-compatible client/resolver, and MCP extension adapter. |
| `cmd/nori-eval` | CLI for running Tier 1 deterministic voice lint and Tier 2 pairwise judge evaluations against `evals/personality/dataset.json`. |
| `evals/personality` | 40-scenario surface-neutral personality dataset, shared `voice_rules.json`, and `voice_lint.py` rule engine. |
| `sim` | Seeded deterministic simulation test suite (virtual clock, fault injection, state digest determinism). |
| `tests/conformance` | Dual-backend conformance tests (`memstore` and disposable Postgres 18), `llmguard`, and observability redaction tests. |
| `tests/postgres` | Split-role `SIGKILL` crash-recovery tests and hot-namespace concurrency benchmarks against Postgres 18. |

## Verification

Nori does not use package-level unit tests (`internal/**/*_test.go`, `pkg/**/*_test.go`, `cmd/**/*_test.go` are rejected by `make check`). Behavior is verified at public boundaries with deterministic simulations, conformance tests, crash tests, and voice lint checks.

### Static checks and deterministic simulations (no Postgres required)

```bash
make check
make dst
```

`make check` verifies zero unit test files, `gofmt`, `go vet`, and the `voice_lint.py --self-test` suite (40 clean reference outputs and 19 seeded anti-patterns). `make dst` runs 500 seeded simulation runs of 120 steps each with storage/lease fault injection and bit-for-bit state digest checks.

You can also run the non-Postgres conformance tests directly:

```bash
GOWORK=off go test -race -count=1 ./tests/conformance -run 'TestStoreConformance_Memstore|TestLLMGuard|TestObservability|TestRuntimeAdapters'
```

### Postgres 18 conformance and crash recovery tests

Start a disposable local Postgres 18 container on port `15432`:

```bash
docker run --rm --name nori-pg18 \
  -e POSTGRES_USER=nori \
  -e POSTGRES_HOST_AUTH_METHOD=trust \
  -p 127.0.0.1:15432:5432 \
  -d postgres:18
```

Then run the dual-backend conformance suite and split-role `SIGKILL` crash tests:

```bash
make test-conformance
make test-postgres
```

Each test creates an isolated `nori_test_<hex>` database owned by `nori_migrator`, runs migrations, connects as the non-owner `NOBYPASSRLS` `nori_app` role, and drops the database on cleanup. Override the admin DSN with `NORI_TEST_POSTGRES_URL` if Postgres runs on another address.

### Personality evaluations

`cmd/nori-eval` evaluates `internal/prompts/` against the 40 scenarios in `evals/personality/dataset.json` using Tier 1 rules (`voice_lint.py`) and an optional Tier 2 pairwise judge. By default it targets a loopback OpenAI-compatible server at `NORI_LOCAL_MODEL_URL` (`http://127.0.0.1:11434/v1`):

```bash
make eval-personality
```

Pass `--model-url`, `--candidate-model`, `--skip-judge`, or `--allow-cloud` to target another OpenAI-compatible server.

Install the repository `pre-push` hook with `make install-hooks`. It runs `make check` and requires an `Eval-Run: evals/runs/<timestamp>.json` commit trailer referencing a passing 40-scenario report whenever `internal/prompts/` or `evals/personality/voice_rules.json` changes.

## License

MIT. See [LICENSE](LICENSE).
