package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/skills"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/store/postgres"
	"github.com/a-barwick/nori/internal/task"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/internal/worker"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

const (
	defaultTestPostgresURL = "postgres://nori@127.0.0.1:15432/postgres?sslmode=disable"

	pgToolIdemWrite = "pg_idem_write"
	pgToolExtSend   = "pg_ext_send"

	shortLeaseTTL         = 600 * time.Millisecond
	shortOutboxRetryDelay = 400 * time.Millisecond
)

func testPostgresAdminURL() string {
	if u := strings.TrimSpace(os.Getenv("NORI_TEST_POSTGRES_URL")); u != "" {
		return u
	}
	return defaultTestPostgresURL
}

func openDisposablePostgres(t testing.TB) *postgres.DisposableDB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adminURL := testPostgresAdminURL()
	db, err := postgres.OpenDisposable(ctx, adminURL)
	if err != nil {
		t.Fatalf("postgres.OpenDisposable(%q) failed (must not silently skip): %v", adminURL, err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		if err := db.Close(closeCtx); err != nil {
			t.Errorf("disposable postgres Close(%s) failed: %v", db.DBName, err)
		}
	})
	return db
}

// coordinatorServer runs in the parent test process and serves:
//   - /v1/chat/completions (OpenAI-compatible loopback stub LLM with deterministic SIGKILL barrier)
//   - /tool/idem           (records IdempotencyKey invocations + optional SIGKILL barrier)
//   - /tool/external       (records external non-retryable side-effect counter + optional SIGKILL barrier)
//   - /outbox              (records durable TurnObserver event deliveries + optional SIGKILL barrier)
type coordinatorServer struct {
	srv *httptest.Server

	mu            sync.Mutex
	crashMode     string // "", "mid_turn", "mid_tool_idem", "mid_tool_nonretry", "pre_outbox"
	crashEventID  string
	checkpointCh  chan string
	idemKeys      []string
	externalKeys  []string
	externalCount atomic.Int64
	outboxEvents  map[string]int
}

func newCoordinatorServer() *coordinatorServer {
	c := &coordinatorServer{
		checkpointCh: make(chan string, 16),
		outboxEvents: make(map[string]int),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", c.handleChatCompletions)
	mux.HandleFunc("/tool/idem", c.handleToolIdem)
	mux.HandleFunc("/tool/external", c.handleToolExternal)
	mux.HandleFunc("/outbox", c.handleOutbox)
	c.srv = httptest.NewServer(mux)
	return c
}

func (c *coordinatorServer) Close() {
	c.srv.CloseClientConnections()
	c.srv.Close()
}

func (c *coordinatorServer) URL() string {
	return c.srv.URL
}

func (c *coordinatorServer) SetCrashMode(mode string) {
	c.SetCrashModeForEvent(mode, "")
}

func (c *coordinatorServer) SetCrashModeForEvent(mode, eventID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.crashMode = mode
	c.crashEventID = eventID
	// Drain any stale signals.
	for {
		select {
		case <-c.checkpointCh:
		default:
			return
		}
	}
}

func (c *coordinatorServer) WaitCheckpoint(t *testing.T, expected string, timeout time.Duration) {
	t.Helper()
	select {
	case got := <-c.checkpointCh:
		if got != expected {
			t.Fatalf("expected checkpoint %q, got %q", expected, got)
		}
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for checkpoint %q", timeout, expected)
	}
}

func (c *coordinatorServer) consumeCrashMode(target string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.crashMode == target {
		c.crashMode = ""
		return true
	}
	return false
}

func (c *coordinatorServer) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var full strings.Builder
	var lastUser string
	toolMsgCount := 0
	for _, m := range req.Messages {
		full.WriteString(m.Content)
		full.WriteByte('\n')
		if m.Role == "user" {
			lastUser = m.Content
		}
		if m.Role == "tool" {
			toolMsgCount++
		}
	}
	fullText := full.String()
	isTaskScope := false
	for _, tl := range req.Tools {
		if tl.Function.Name == "complete" {
			isTaskScope = true
			break
		}
	}

	// Deterministic Checkpoint #1: Mid-turn SIGKILL right inside the model call!
	if !isTaskScope && strings.Contains(lastUser, "[pg:mid_turn]") && c.consumeCrashMode("mid_turn") {
		c.checkpointCh <- "mid_turn"
		<-r.Context().Done()
		return
	}

	type tcWire struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}

	var replyText string
	var toolCalls []tcWire

	if !isTaskScope {
		switch {
		case strings.Contains(lastUser, "[pg:mid_tool_idem]"):
			replyText = "Running idempotent write."
			tc := tcWire{ID: "call_disp_idem", Type: "function"}
			tc.Function.Name = "dispatch"
			tc.Function.Arguments = `{"request":"[pg_task:idem] Execute idempotent write"}`
			toolCalls = append(toolCalls, tc)
		case strings.Contains(lastUser, "[pg:mid_tool_nonretry]"):
			replyText = "Triggering external call."
			tc := tcWire{ID: "call_disp_nonretry", Type: "function"}
			tc.Function.Name = "dispatch"
			tc.Function.Arguments = `{"request":"[pg_task:nonretry] Execute non-retryable external call"}`
			toolCalls = append(toolCalls, tc)
		case strings.Contains(lastUser, "[pg:pre_outbox]"):
			replyText = "Settled cleanly for durable outbox."
		case strings.Contains(lastUser, "[pg:sse_reconnect]"):
			replyText = "Streamed across processes with zero gaps."
		default:
			replyText = "Recovered and settled cleanly."
		}
	} else {
		switch {
		case strings.Contains(fullText, "[pg_task:idem]"):
			if toolMsgCount == 0 {
				tc := tcWire{ID: "call_pg_idem_1", Type: "function"}
				tc.Function.Name = pgToolIdemWrite
				tc.Function.Arguments = `{"target":"record_1"}`
				toolCalls = append(toolCalls, tc)
			} else {
				tc := tcWire{ID: "call_pg_idem_done", Type: "function"}
				tc.Function.Name = "complete"
				tc.Function.Arguments = `{"answer":"Idempotent write succeeded after crash recovery."}`
				toolCalls = append(toolCalls, tc)
			}
		case strings.Contains(fullText, "[pg_task:nonretry]"):
			if toolMsgCount == 0 {
				tc := tcWire{ID: "call_pg_ext_1", Type: "function"}
				tc.Function.Name = pgToolExtSend
				tc.Function.Arguments = `{"target":"external_payment"}`
				toolCalls = append(toolCalls, tc)
			} else {
				tc := tcWire{ID: "call_pg_ext_done", Type: "function"}
				tc.Function.Name = "complete"
				tc.Function.Arguments = `{"answer":"External call completed."}`
				toolCalls = append(toolCalls, tc)
			}
		default:
			tc := tcWire{ID: "call_pg_default_done", Type: "function"}
			tc.Function.Name = "complete"
			tc.Function.Arguments = `{"answer":"Done."}`
			toolCalls = append(toolCalls, tc)
		}
	}

	// If streaming requested and plain text reply (no tool calls), emit multi-chunk SSE
	// so cross-process token.delta events are exercised over real Postgres LISTEN/NOTIFY!
	if req.Stream && len(toolCalls) == 0 && replyText != "" {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		words := strings.Split(replyText, " ")
		for i, word := range words {
			chunk := word
			if i < len(words)-1 {
				chunk += " "
			}
			ev := map[string]any{
				"model": req.Model,
				"choices": []map[string]any{{
					"delta": map[string]any{"content": chunk},
				}},
			}
			raw, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			if flusher != nil {
				flusher.Flush()
			}
		}
		finalEv := map[string]any{
			"model": req.Model,
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"delta":         map[string]any{},
			}},
			"usage": map[string]any{
				"prompt_tokens":     32,
				"completion_tokens": 12,
			},
		}
		raw, _ := json.Marshal(finalEv)
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	resp := map[string]any{
		"model": req.Model,
		"choices": []map[string]any{{
			"finish_reason": "stop",
			"message": map[string]any{
				"role":       "assistant",
				"content":    replyText,
				"tool_calls": toolCalls,
			},
		}},
		"usage": map[string]any{
			"prompt_tokens":     32,
			"completion_tokens": 12,
		},
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (c *coordinatorServer) handleToolIdem(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	c.mu.Lock()
	c.idemKeys = append(c.idemKeys, key)
	c.mu.Unlock()

	if c.consumeCrashMode("mid_tool_idem") {
		c.checkpointCh <- "mid_tool_idem"
		<-r.Context().Done()
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":              true,
		"idempotency_key": key,
	})
}

func (c *coordinatorServer) handleToolExternal(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	c.externalCount.Add(1)
	c.mu.Lock()
	c.externalKeys = append(c.externalKeys, key)
	c.mu.Unlock()

	if c.consumeCrashMode("mid_tool_nonretry") {
		c.checkpointCh <- "mid_tool_nonretry"
		<-r.Context().Done()
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":              true,
		"idempotency_key": key,
	})
}

func (c *coordinatorServer) consumeCrashModeForEvent(target, eventID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.crashMode != target {
		return false
	}
	if c.crashEventID != "" && c.crashEventID != eventID {
		return false
	}
	c.crashMode = ""
	c.crashEventID = ""
	return true
}

func (c *coordinatorServer) handleOutbox(w http.ResponseWriter, r *http.Request) {
	eventID := r.URL.Query().Get("event_id")
	if c.consumeCrashModeForEvent("pre_outbox", eventID) {
		// Hold response so parent SIGKILLs worker BEFORE TurnObserver returns nil
		// and BEFORE MarkOutboxDelivered executes!
		c.checkpointCh <- "pre_outbox"
		<-r.Context().Done()
		return
	}

	c.mu.Lock()
	c.outboxEvents[eventID]++
	c.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (c *coordinatorServer) IdemKeys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.idemKeys))
	copy(out, c.idemKeys)
	return out
}

func (c *coordinatorServer) ExternalKeys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.externalKeys))
	copy(out, c.externalKeys)
	return out
}

func (c *coordinatorServer) OutboxDeliveryCount(eventID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.outboxEvents[eventID]
}

// ============================================================================
// Subprocess helper (api and worker split-role OS processes)
// ============================================================================

type helperExtension struct {
	coordURL string
}

func (e *helperExtension) Name() string { return "pg_crash_ext" }

func (e *helperExtension) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	schema := json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"}}}`)
	return []nori.ExtensionTool{
		{
			Spec: nori.ToolSpec{
				Name:        pgToolIdemWrite,
				Description: "Idempotent write calling coordinator stub.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectIdempotentWrite,
			Handler: func(ctx context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.coordURL+"/tool/idem?key="+call.IdempotencyKey, nil)
				if err != nil {
					return nil, err
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return nil, err
				}
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				return json.RawMessage(body), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        pgToolExtSend,
				Description: "Non-retryable external call.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectNonRetryableExternal,
			Handler: func(ctx context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.coordURL+"/tool/external?key="+call.IdempotencyKey, nil)
				if err != nil {
					return nil, err
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return nil, err
				}
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				return json.RawMessage(body), nil
			},
		},
	}, nil
}

type helperTurnObserver struct {
	coordURL string
}

func (o *helperTurnObserver) Name() string { return "pg_outbox_observer" }

func (o *helperTurnObserver) OnTurnEvent(ctx context.Context, event nori.OutboxEvent) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/outbox?event_id=%s&turn_id=%s", o.coordURL, event.ID, event.TurnID), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("observer HTTP %d", resp.StatusCode)
	}
	return nil
}

type helperModelResolver struct {
	client nori.ModelClient
	url    string
}

func (r *helperModelResolver) ResolveModel(_ context.Context, _ nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client:        r.client,
		Provider:      "local",
		Model:         "inkling-2-mini:latest",
		BillingSource: nori.BillingLocal,
		EndpointURL:   r.url,
	}, nil
}

// TestSplitNodeHelperProcess is re-executed via os.Executable() as a separate
// OS process acting as either "api" or "worker" against real cold Postgres 18.
type helperPermEvaluator struct {
	mode string
}

func (e *helperPermEvaluator) Evaluate(_ context.Context, req nori.PermissionCheckRequest) (nori.PermissionCheckResult, error) {
	if e.mode == "ask" && req.ToolName == pgToolIdemWrite {
		return nori.PermissionCheckResult{
			Decision:     nori.PermissionAsk,
			Reason:       "approval",
			Kind:         "approval",
			Prompt:       "Approve recovery replay of pg_idem_write?",
			InputType:    "confirm",
			ActionDigest: "act_sigkill_eval_1",
			Metadata:     json.RawMessage(`{"editable_fields":["note"]}`),
		}, nil
	}
	return nori.PermissionCheckResult{Decision: nori.PermissionAllow}, nil
}

func TestSplitNodeHelperProcess(t *testing.T) {
	if os.Getenv("NORI_SPLIT_HELPER") != "1" {
		return
	}

	role := os.Getenv("NORI_HELPER_ROLE")
	appURL := os.Getenv("NORI_HELPER_APP_URL")
	coordURL := os.Getenv("NORI_HELPER_COORD_URL")
	workerID := os.Getenv("NORI_HELPER_WORKER_ID")
	ns := os.Getenv("NORI_HELPER_NS")
	agent := os.Getenv("NORI_HELPER_AGENT")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := postgres.Open(ctx, postgres.Options{
		AppURL:    appURL,
		ListenURL: appURL,
		MaxConns:  8,
		MinConns:  1,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper(%s): postgres.Open failed: %v\n", role, err)
		os.Exit(2)
	}
	defer func() { _ = st.Close() }()

	nowFn := func() time.Time { return time.Now().UTC() }
	idGen := func() string { return "id_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16] }

	llmClient := llmguard.NewLocalInklingClient(coordURL+"/v1", "inkling-2-mini:latest", &http.Client{})
	surface := nori.Surface{
		Identity:      "Split-role Postgres test assistant.",
		ModelResolver: &helperModelResolver{client: llmClient, url: coordURL + "/v1"},
		QuotaGate:     usage.NewQuotaGate(st, nowFn),
		TurnObservers: []nori.TurnObserver{&helperTurnObserver{coordURL: coordURL}},
		Extensions:    []nori.Extension{&helperExtension{coordURL: coordURL}},
	}
	if evalMode := strings.TrimSpace(os.Getenv("NORI_HELPER_PERM_EVAL")); evalMode != "" {
		surface.PermissionEvaluator = &helperPermEvaluator{mode: evalMode}
	}

	guard := llmguard.New(llmguard.Config{
		Now:                nowFn,
		GlobalMaxPerMinute: 10000,
		GlobalMaxInFlight:  64,
		DuplicateMax:       1000,
	})
	permSvc := permissions.NewService(st, nowFn)
	skillSvc := skills.NewService(st, nowFn)
	extReg := extensions.NewRegistry(surface.Extensions...)
	memSvc := memory.NewService(st, guard, nowFn, idGen)

	convRunner := conversation.NewRunner(conversation.Config{
		Store:    st,
		Guard:    guard,
		Memory:   memSvc,
		Skills:   skillSvc,
		Surface:  surface,
		Clock:    nowFn,
		IDGen:    idGen,
		LeaseTTL: shortLeaseTTL,
	})
	taskRunner := task.NewRunner(task.Config{
		Store:       st,
		Guard:       guard,
		Memory:      memSvc,
		Skills:      skillSvc,
		Permissions: permSvc,
		Extensions:  extReg,
		Surface:     surface,
		Clock:       nowFn,
		IDGen:       idGen,
		LeaseTTL:    shortLeaseTTL,
		MaxSteps:    10,
	})
	convRunner.SetTaskCommandHandler(taskRunner)

	switch role {
	case "worker":
		pool := worker.NewPool(worker.Config{
			Store:            st,
			Conversations:    convRunner,
			Tasks:            taskRunner,
			Memory:           memSvc,
			Surface:          surface,
			WorkerID:         workerID,
			Clock:            nowFn,
			LeaseTTL:         shortLeaseTTL,
			PollInterval:     25 * time.Millisecond,
			OutboxRetryDelay: shortOutboxRetryDelay,
			Concurrency:      2,
		})

		// Periodic outbox drainer so pre-outbox crash recovery drains undelivered
		// rows durably even when no new conversation turns arrive.
		scope := nori.Scope{NamespaceID: ns, AgentID: agent, ActorID: "alice", Audience: nori.AudiencePrivate}
		go func() {
			ticker := time.NewTicker(60 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_, _ = pool.DrainOutboxOnce(ctx, scope)
				}
			}
		}()

		if err := pool.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "worker exit err: %v\n", err)
			os.Exit(3)
		}
		os.Exit(0)

	case "api":
		action := os.Getenv("NORI_HELPER_ACTION")
		convID := os.Getenv("NORI_HELPER_CONV_ID")
		actorID := os.Getenv("NORI_HELPER_ACTOR_ID")
		text := os.Getenv("NORI_HELPER_TEXT")
		lastEventID, _ := strconv.ParseInt(os.Getenv("NORI_HELPER_LAST_EVENT_ID"), 10, 64)
		stopAfterFirst := os.Getenv("NORI_HELPER_STOP_AFTER_FIRST") == "1"
		stopOnKind := os.Getenv("NORI_HELPER_STOP_ON_KIND")

		sc := nori.Scope{
			NamespaceID:    ns,
			AgentID:        agent,
			ConversationID: convID,
			ActorID:        actorID,
			Audience:       nori.AudiencePrivate,
		}

		switch action {
		case "enqueue":
			turn, err := convRunner.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
				ID:             idGen(),
				NamespaceID:    ns,
				AgentID:        agent,
				ConversationID: convID,
				ActorID:        actorID,
				Kind:           "user",
				Text:           text,
				CreatedAt:      nowFn(),
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "api enqueue failed: %v\n", err)
				os.Exit(4)
			}
			_ = json.NewEncoder(os.Stdout).Encode(turn)
			os.Exit(0)

		case "stream":
			es := worker.NewEventStream(st)
			streamCtx, streamCancel := context.WithTimeout(ctx, 20*time.Second)
			defer streamCancel()

			var collected []nori.Event
			err := es.ReplayAndStream(streamCtx, sc, convID, lastEventID, func(ev nori.Event) error {
				collected = append(collected, ev)
				if stopAfterFirst {
					streamCancel()
					return context.Canceled
				}
				if stopOnKind != "" && ev.Kind == stopOnKind {
					streamCancel()
					return context.Canceled
				}
				return nil
			})
			if err != nil && !errors.Is(err, context.Canceled) {
				fmt.Fprintf(os.Stderr, "api stream failed: %v\n", err)
				os.Exit(5)
			}
			_ = json.NewEncoder(os.Stdout).Encode(collected)
			os.Exit(0)

		default:
			fmt.Fprintf(os.Stderr, "unknown api action %q\n", action)
			os.Exit(6)
		}

	default:
		fmt.Fprintf(os.Stderr, "unknown helper role %q\n", role)
		os.Exit(7)
	}
}

type workerProc struct {
	cmd    *exec.Cmd
	stderr bytes.Buffer
	done   chan error
}

func startWorkerProcess(t *testing.T, appURL, coordURL, ns, agent, workerID string, extraEnv ...string) *workerProc {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSplitNodeHelperProcess$")
	cmd.Env = append(os.Environ(),
		"NORI_SPLIT_HELPER=1",
		"NORI_HELPER_ROLE=worker",
		"NORI_HELPER_APP_URL="+appURL,
		"NORI_HELPER_COORD_URL="+coordURL,
		"NORI_HELPER_WORKER_ID="+workerID,
		"NORI_HELPER_NS="+ns,
		"NORI_HELPER_AGENT="+agent,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	wp := &workerProc{
		cmd:  cmd,
		done: make(chan error, 1),
	}
	cmd.Stderr = &wp.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start worker %s: %v", workerID, err)
	}
	go func() {
		wp.done <- cmd.Wait()
	}()
	t.Cleanup(func() {
		wp.KillAndWait()
	})
	return wp
}

func (w *workerProc) SIGKILLAndVerify(t *testing.T) {
	t.Helper()
	if w.cmd.Process == nil {
		return
	}
	if err := syscall.Kill(w.cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("syscall.Kill(SIGKILL): %v", err)
	}
	select {
	case err := <-w.done:
		if err == nil {
			t.Fatalf("expected worker to exit from SIGKILL, got nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for SIGKILLed worker exit")
	}
}

func (w *workerProc) KillAndWait() {
	if w == nil || w.cmd == nil || w.cmd.Process == nil {
		return
	}
	select {
	case <-w.done:
		return
	default:
	}
	_ = syscall.Kill(w.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
	}
}

func runAPIEnqueue(t *testing.T, appURL, coordURL, ns, agent, convID, actorID, text string) nori.Turn {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSplitNodeHelperProcess$")
	cmd.Env = append(os.Environ(),
		"NORI_SPLIT_HELPER=1",
		"NORI_HELPER_ROLE=api",
		"NORI_HELPER_ACTION=enqueue",
		"NORI_HELPER_APP_URL="+appURL,
		"NORI_HELPER_COORD_URL="+coordURL,
		"NORI_HELPER_NS="+ns,
		"NORI_HELPER_AGENT="+agent,
		"NORI_HELPER_CONV_ID="+convID,
		"NORI_HELPER_ACTOR_ID="+actorID,
		"NORI_HELPER_TEXT="+text,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("api enqueue subprocess failed: %v\nstderr=%s\nstdout=%s", err, stderr.String(), stdout.String())
	}
	var turn nori.Turn
	if err := json.Unmarshal(extractJSONPayload(stdout.Bytes()), &turn); err != nil {
		t.Fatalf("decode api enqueue turn: %v\nstdout=%s", err, stdout.String())
	}
	return turn
}

func runAPIStream(t *testing.T, appURL, coordURL, ns, agent, convID, actorID string, lastEventID int64, stopAfterFirst bool, stopOnKind string) []nori.Event {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	stopFlag := "0"
	if stopAfterFirst {
		stopFlag = "1"
	}
	cmd := exec.Command(exe, "-test.run=^TestSplitNodeHelperProcess$")
	cmd.Env = append(os.Environ(),
		"NORI_SPLIT_HELPER=1",
		"NORI_HELPER_ROLE=api",
		"NORI_HELPER_ACTION=stream",
		"NORI_HELPER_APP_URL="+appURL,
		"NORI_HELPER_COORD_URL="+coordURL,
		"NORI_HELPER_NS="+ns,
		"NORI_HELPER_AGENT="+agent,
		"NORI_HELPER_CONV_ID="+convID,
		"NORI_HELPER_ACTOR_ID="+actorID,
		"NORI_HELPER_LAST_EVENT_ID="+strconv.FormatInt(lastEventID, 10),
		"NORI_HELPER_STOP_AFTER_FIRST="+stopFlag,
		"NORI_HELPER_STOP_ON_KIND="+stopOnKind,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("api stream subprocess failed: %v\nstderr=%s\nstdout=%s", err, stderr.String(), stdout.String())
	}
	var events []nori.Event
	if err := json.Unmarshal(extractJSONPayload(stdout.Bytes()), &events); err != nil {
		t.Fatalf("decode api stream events: %v\nstdout=%s", err, stdout.String())
	}
	return events
}

// extractJSONPayload extracts the JSON object/array line emitted by the helper
// process, ignoring any Go test runner banner lines like "PASS".
func extractJSONPayload(out []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			return trimmed
		}
	}
	return out
}

func pollUntil(t *testing.T, timeout time.Duration, desc string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if err != nil {
			lastErr = err
		} else if ok {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s (lastErr=%v)", timeout, desc, lastErr)
}

func TestPostgresSplitRole_SIGKILLCrashRecovery(t *testing.T) {
	db := openDisposablePostgres(t)
	coord := newCoordinatorServer()
	t.Cleanup(coord.Close)

	const (
		agent = "nori"
		actor = "alice"
	)
	scopeFor := func(ns string) nori.Scope {
		return nori.Scope{
			NamespaceID: ns,
			AgentID:     agent,
			ActorID:     actor,
			Audience:    nori.AudiencePrivate,
		}
	}

	// =========================================================================
	// Checkpoint 1: Mid-turn SIGKILL + cross-process SSE Last-Event-ID reconnect
	// =========================================================================
	t.Run("MidTurnSIGKILL_And_CrossProcessSSEReconnect", func(t *testing.T) {
		ns := "ns_sigkill_midturn"
		convID := "conv_mid_turn"
		coord.SetCrashMode("mid_turn")

		// 1. Start worker #1 OS process.
		w1 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_mid_1")

		// 2. Separate api OS process enqueues the turn.
		turn := runAPIEnqueue(t, db.AppURL, coord.URL(), ns, agent, convID, actor, "Hello [pg:mid_turn]")

		// 3. Separate api OS process connects to EventStream, reads FIRST event (turn.queued, seq=S), then disconnects!
		firstBatch := runAPIStream(t, db.AppURL, coord.URL(), ns, agent, convID, actor, 0, true, "")
		if len(firstBatch) != 1 || firstBatch[0].Seq <= 0 {
			t.Fatalf("expected 1 initial event with Seq > 0, got %+v", firstBatch)
		}
		firstSeq := firstBatch[0].Seq

		// 4. Wait until worker #1 holds conv:* lease and is mid-model-call -> send real OS SIGKILL!
		coord.WaitCheckpoint(t, "mid_turn", 10*time.Second)
		w1.SIGKILLAndVerify(t)

		// 5. Wait past short lease TTL so expired lease can be reclaimed.
		time.Sleep(shortLeaseTTL + 200*time.Millisecond)

		// 6. Start fresh worker #2 OS process -> steals expired lease via nori_claim_due_wake and settles turn!
		w2 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_mid_2")
		defer w2.KillAndWait()

		// 7. Reconnect api OS process with lastEventID = firstSeq and stream until turn.completed!
		resumed := runAPIStream(t, db.AppURL, coord.URL(), ns, agent, convID, actor, firstSeq, false, "turn.completed")
		if len(resumed) == 0 {
			t.Fatalf("expected resumed events after Last-Event-ID=%d", firstSeq)
		}

		// Assert strict ascending Seq > firstSeq with zero duplicates and turn.completed delivered.
		prevSeq := firstSeq
		seenIDs := map[string]bool{firstBatch[0].ID: true}
		sawCompleted := false
		for _, ev := range resumed {
			if ev.Seq <= prevSeq {
				t.Fatalf("non-ascending SSE event Seq after reconnect: %d after %d", ev.Seq, prevSeq)
			}
			if seenIDs[ev.ID] {
				t.Fatalf("duplicate SSE event ID %q across reconnect", ev.ID)
			}
			seenIDs[ev.ID] = true
			prevSeq = ev.Seq
			if ev.Kind == "turn.completed" && ev.TurnID == turn.ID {
				sawCompleted = true
			}
		}
		if !sawCompleted {
			t.Fatalf("never received turn.completed for turn %s after Last-Event-ID reconnect; events=%+v", turn.ID, resumed)
		}
	})

	// =========================================================================
	// Checkpoint 2A: Mid-tool SIGKILL on EffectIdempotentWrite (replays with same IdempotencyKey)
	// =========================================================================
	t.Run("MidToolSIGKILL_IdempotentWrite", func(t *testing.T) {
		ns := "ns_sigkill_idem"
		scope := scopeFor(ns)
		convID := "conv_mid_tool_idem"
		coord.SetCrashMode("mid_tool_idem")

		w1 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_idem_1")
		_ = runAPIEnqueue(t, db.AppURL, coord.URL(), ns, agent, convID, actor, "Run idem [pg:mid_tool_idem]")

		// Wait for ToolCallStarted to be persisted and tool handler to hit coordinator -> SIGKILL worker #1!
		coord.WaitCheckpoint(t, "mid_tool_idem", 10*time.Second)
		w1.SIGKILLAndVerify(t)

		time.Sleep(shortLeaseTTL + 200*time.Millisecond)

		// Fresh worker #2 replays EffectIdempotentWrite with identical IdempotencyKey and completes task!
		w2 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_idem_2")
		defer w2.KillAndWait()

		pollUntil(t, 15*time.Second, "idempotent write task completion", func() (bool, error) {
			var done bool
			err := db.Store.WithTx(context.Background(), scope, func(tx store.Tx) error {
				recs, err := tx.ListRecords(context.Background(), store.ListRecordsOpts{Kind: store.KindTask, Limit: 100})
				if err != nil {
					return err
				}
				for _, rec := range recs {
					var tk nori.TaskRun
					if err := json.Unmarshal(rec.Payload, &tk); err != nil {
						return err
					}
					if tk.Origin.ConversationID == convID && tk.Status == nori.TaskCompleted {
						done = true
					}
				}
				return nil
			})
			return done, err
		})

		keys := coord.IdemKeys()
		if len(keys) < 2 {
			t.Fatalf("expected EffectIdempotentWrite tool to execute before SIGKILL and replay after recovery, got %d calls (%v)", len(keys), keys)
		}
		if keys[0] == "" || keys[0] != keys[1] {
			t.Fatalf("expected identical IdempotencyKey across crash recovery, got key1=%q key2=%q", keys[0], keys[1])
		}
	})

	// =========================================================================
	// Checkpoint 2B: Mid-tool SIGKILL on EffectNonRetryableExternal (NEVER replayed!)
	// =========================================================================
	t.Run("MidToolSIGKILL_NonRetryableExternal", func(t *testing.T) {
		ns := "ns_sigkill_nonretry"
		scope := scopeFor(ns)
		convID := "conv_mid_tool_nonretry"
		coord.SetCrashMode("mid_tool_nonretry")

		w1 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_nr_1")
		_ = runAPIEnqueue(t, db.AppURL, coord.URL(), ns, agent, convID, actor, "Run external [pg:mid_tool_nonretry]")

		// Wait for external side-effect counter to hit 1 BEFORE ToolCallSucceeded commits -> SIGKILL!
		coord.WaitCheckpoint(t, "mid_tool_nonretry", 10*time.Second)
		w1.SIGKILLAndVerify(t)

		if got := coord.externalCount.Load(); got != 1 {
			t.Fatalf("expected external side-effect counter == 1 before recovery, got %d", got)
		}

		time.Sleep(shortLeaseTTL + 200*time.Millisecond)

		// Fresh worker #2 recovers the task -> MUST NOT re-invoke pg_ext_send!
		// Must transition ToolCallRecord to ToolCallBlockedNonRetryable and TaskRun to TaskNeedsInput!
		w2 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_nr_2")
		defer w2.KillAndWait()

		var blockedTask nori.TaskRun
		var blockedTool nori.ToolCallRecord
		pollUntil(t, 15*time.Second, "non-retryable tool blocked + task needs_input", func() (bool, error) {
			var readyTask, readyTool bool
			err := db.Store.WithTx(context.Background(), scope, func(tx store.Tx) error {
				tRecs, err := tx.ListRecords(context.Background(), store.ListRecordsOpts{Kind: store.KindTask, Limit: 100})
				if err != nil {
					return err
				}
				for _, rec := range tRecs {
					var tk nori.TaskRun
					if err := json.Unmarshal(rec.Payload, &tk); err != nil {
						return err
					}
					if tk.Origin.ConversationID == convID && tk.Status == nori.TaskNeedsInput && tk.CurrentQuestion != nil {
						blockedTask = tk
						readyTask = true
					}
				}
				tcRecs, err := tx.ListRecords(context.Background(), store.ListRecordsOpts{Kind: store.KindToolCall, Limit: 100})
				if err != nil {
					return err
				}
				for _, rec := range tcRecs {
					var tc nori.ToolCallRecord
					if err := json.Unmarshal(rec.Payload, &tc); err != nil {
						return err
					}
					if tc.ToolName == pgToolExtSend && tc.Status == nori.ToolCallBlockedNonRetryable {
						blockedTool = tc
						readyTool = true
					}
				}
				return nil
			})
			return readyTask && readyTool, err
		})

		// Wait briefly and verify counter remains STRICTLY == 1!
		time.Sleep(300 * time.Millisecond)
		if got := coord.externalCount.Load(); got != 1 {
			t.Fatalf("EffectNonRetryableExternal side-effect counter MUST remain strictly == 1, got %d (keys=%v)", got, coord.ExternalKeys())
		}
		if blockedTool.Status != nori.ToolCallBlockedNonRetryable {
			t.Fatalf("expected ToolCallBlockedNonRetryable, got %s", blockedTool.Status)
		}
		if blockedTask.Status != nori.TaskNeedsInput || blockedTask.CurrentQuestion == nil {
			t.Fatalf("expected TaskNeedsInput requesting confirmation, got status=%s q=%+v", blockedTask.Status, blockedTask.CurrentQuestion)
		}
	})

	// =========================================================================
	// Checkpoint 2C: Mid-tool SIGKILL recovery MUST enforce PermissionEvaluator
	// =========================================================================
	t.Run("MidToolSIGKILL_PermissionEvaluatorRecovery", func(t *testing.T) {
		ns := "ns_sigkill_permeval"
		scope := scopeFor(ns)
		convID := "conv_mid_tool_permeval"
		coord.SetCrashMode("mid_tool_idem")

		beforeCount := len(coord.IdemKeys())
		w1 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_pe_1")
		_ = runAPIEnqueue(t, db.AppURL, coord.URL(), ns, agent, convID, actor, "Run idem [pg:mid_tool_idem]")

		// Wait for ToolCallStarted to commit and tool handler to hit coordinator -> SIGKILL worker #1!
		coord.WaitCheckpoint(t, "mid_tool_idem", 10*time.Second)
		w1.SIGKILLAndVerify(t)

		afterKillCount := len(coord.IdemKeys())
		if afterKillCount != beforeCount+1 {
			t.Fatalf("expected 1 pg_idem_write call before SIGKILL, got %d", afterKillCount-beforeCount)
		}

		time.Sleep(shortLeaseTTL + 200*time.Millisecond)

		// Fresh worker #2 runs with PermissionEvaluator returning PermissionAsk + ActionDigest + Metadata.
		// Recovery MUST consult PermissionEvaluator, MUST NOT auto-replay pg_idem_write, and MUST pause!
		w2 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_pe_2", "NORI_HELPER_PERM_EVAL=ask")
		defer w2.KillAndWait()

		var pausedTask nori.TaskRun
		pollUntil(t, 15*time.Second, "permission evaluator pause on SIGKILL recovery", func() (bool, error) {
			var found bool
			err := db.Store.WithTx(context.Background(), scope, func(tx store.Tx) error {
				recs, err := tx.ListRecords(context.Background(), store.ListRecordsOpts{Kind: store.KindTask, Limit: 100})
				if err != nil {
					return err
				}
				for _, rec := range recs {
					var tk nori.TaskRun
					if err := json.Unmarshal(rec.Payload, &tk); err != nil {
						return err
					}
					if tk.Origin.ConversationID == convID && tk.Status == nori.TaskNeedsInput && tk.CurrentQuestion != nil {
						pausedTask = tk
						found = true
					}
				}
				return nil
			})
			return found, err
		})

		time.Sleep(250 * time.Millisecond)
		if got := len(coord.IdemKeys()); got != afterKillCount {
			t.Fatalf("SIGKILL recovery bypassed PermissionEvaluator and replayed pg_idem_write (%d -> %d)", afterKillCount, got)
		}
		if pausedTask.CurrentQuestion == nil || pausedTask.CurrentQuestion.ActionDigest != "act_sigkill_eval_1" {
			t.Fatalf("SIGKILL recovery lost PermissionEvaluator ActionDigest: q=%+v", pausedTask.CurrentQuestion)
		}
		if !strings.Contains(string(pausedTask.CurrentQuestion.Metadata), "editable_fields") {
			t.Fatalf("SIGKILL recovery lost PermissionEvaluator Metadata: %s", string(pausedTask.CurrentQuestion.Metadata))
		}
	})

	// =========================================================================
	// Checkpoint 3: Pre-outbox SIGKILL (after settlement tx commit, before MarkOutboxDelivered)
	// =========================================================================
	t.Run("PreOutboxSIGKILL_DurableDelivery", func(t *testing.T) {
		ns := "ns_sigkill_outbox"
		scope := scopeFor(ns)
		convID := "conv_pre_outbox"

		// Enqueue BEFORE starting worker #1 so we can arm the pre_outbox barrier on the exact event_id!
		turn := runAPIEnqueue(t, db.AppURL, coord.URL(), ns, agent, convID, actor, "Settle outbox [pg:pre_outbox]")
		expectedEventID := "outbox_" + turn.ID
		coord.SetCrashModeForEvent("pre_outbox", expectedEventID)

		w1 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_ob_1")

		// Worker settles turn + commits nori_outbox row in same tx, then invokes TurnObserver
		// which hits the pre_outbox barrier for expectedEventID -> SIGKILL BEFORE MarkOutboxDelivered!
		coord.WaitCheckpoint(t, "pre_outbox", 10*time.Second)
		w1.SIGKILLAndVerify(t)

		// Confirm outbox row exists durably in Postgres and is still undelivered!
		var foundUndelivered bool
		if err := db.Store.WithTx(context.Background(), scope, func(tx store.Tx) error {
			rows, err := tx.ListOutbox(context.Background(), false)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.ID == expectedEventID && row.DeliveredAt == nil {
					foundUndelivered = true
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("inspect undelivered outbox after SIGKILL: %v", err)
		}
		if !foundUndelivered {
			t.Fatalf("expected undelivered outbox row %q in Postgres after pre-outbox SIGKILL", expectedEventID)
		}

		// Wait past short outbox retry delay, start fresh worker #2 -> delivers exact event_id!
		time.Sleep(shortOutboxRetryDelay + 200*time.Millisecond)
		w2 := startWorkerProcess(t, db.AppURL, coord.URL(), ns, agent, "worker_ob_2")
		defer w2.KillAndWait()

		pollUntil(t, 15*time.Second, "durable outbox delivery after recovery", func() (bool, error) {
			if coord.OutboxDeliveryCount(expectedEventID) == 0 {
				return false, nil
			}
			var delivered bool
			err := db.Store.WithTx(context.Background(), scope, func(tx store.Tx) error {
				rows, err := tx.ListOutbox(context.Background(), true)
				if err != nil {
					return err
				}
				for _, row := range rows {
					if row.ID == expectedEventID && row.DeliveredAt != nil {
						delivered = true
					}
				}
				return nil
			})
			return delivered, err
		})
	})
}
