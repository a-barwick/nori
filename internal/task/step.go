package task

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const outboxLaneKey = "outbox"

type completeArgs struct {
	Title    string `json:"title"`
	Answer   string `json:"answer"`
	Evidence []struct {
		OperationID string `json:"operation_id"`
		Summary     string `json:"summary"`
	} `json:"evidence"`
	Unmet []string `json:"unmet"`
}

type requestInputArgs struct {
	Prompt      string                    `json:"prompt"`
	Question    string                    `json:"question"`
	Reason      string                    `json:"reason"`
	Kind        string                    `json:"kind"`
	InputType   string                    `json:"input_type"`
	Input       string                    `json:"input"`
	Options     json.RawMessage           `json:"options"`
	OptionItems []nori.TaskQuestionOption `json:"option_items"`
	Metadata    json.RawMessage           `json:"metadata"`
}

type requestWorkArgs struct {
	Prompt string `json:"prompt"`
}

type skillLoadArgs struct {
	Slug string `json:"slug"`
}

// StepLane executes a single durable step for taskID under the held leaseToken
// on nori.TaskLane(taskID).
func (r *Runner) StepLane(ctx context.Context, scope nori.Scope, taskID, leaseToken string) (bool, error) {
	if r == nil || r.cfg.Store == nil {
		return false, errors.New("task: runner store is nil")
	}
	if err := scope.Validate(); err != nil {
		return false, err
	}
	if !nori.ValidID(taskID) {
		return false, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}

	laneKey := nori.TaskLane(taskID)
	now := r.now()

	var (
		tr       nori.TaskRun
		taskRev  int64
		st       taskState
		stateRev int64
		notFound bool
		terminal bool
	)

	if err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		loaded, rev, err := getTaskTx(ctx, tx, taskID)
		if err != nil {
			if errors.Is(err, nori.ErrNotFound) {
				notFound = true
				return tx.ClearWake(ctx, laneKey)
			}
			return err
		}
		if loaded.Status.IsTerminal() {
			terminal = true
			return tx.ClearWake(ctx, laneKey)
		}
		loadedState, sRev, err := getTaskStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		tr = loaded
		taskRev = rev
		st = loadedState
		stateRev = sRev
		return nil
	}); err != nil {
		return false, err
	}
	if notFound || terminal {
		return false, nil
	}

	taskScope := buildTaskScope(tr)

	// 1. Apply pending commands in FIFO order.
	var (
		stopRequested      bool
		resumePausedTool   *pausedToolCall
		hasApprovalAnswer  bool
		approvalGranted    bool
		appliedAnyCommands bool
	)
	if len(tr.PendingCommands) > 0 {
		appliedAnyCommands = true
		for _, cmd := range tr.PendingCommands {
			cmd.Applied = true
			cmd.Incorporated = true
			tr.AppliedCommands = append(tr.AppliedCommands, cmd)

			switch cmd.Kind {
			case nori.CmdStop:
				stopRequested = true
			case nori.CmdSteer:
				prefix := "[Steer]"
				if cmd.Interrupt {
					prefix = "[Interrupt Steer]"
					st.PausedTool = nil
					tr.CurrentQuestion = nil
					if tr.Status == nori.TaskNeedsInput {
						tr.Status = nori.TaskRunning
					}
				}
				st.History = append(st.History, nori.ChatMessage{
					Role:    nori.RoleUser,
					Content: fmt.Sprintf("%s %s", prefix, cmd.Text),
				})
				tr.Progress = "steered"
			case nori.CmdContinue:
				msg := strings.TrimSpace(cmd.Text)
				if msg == "" {
					msg = "Budget or step allowance increased; resume where you left off without repeating completed external actions."
				}
				st.History = append(st.History, nori.ChatMessage{
					Role:    nori.RoleUser,
					Content: fmt.Sprintf("[Continue] %s", msg),
				})
				if tr.Status == nori.TaskPartial {
					tr.Status = nori.TaskRunning
				}
				tr.Progress = "continuing"
			case nori.CmdAnswer:
				isPausedApproval := st.PausedTool != nil &&
					(st.PausedTool.QuestionID == cmd.QuestionID ||
						(tr.CurrentQuestion != nil && tr.CurrentQuestion.ID == cmd.QuestionID &&
							(tr.CurrentQuestion.Kind == "approval" || tr.CurrentQuestion.ToolName != "")))
				if isPausedApproval {
					pCopy := *st.PausedTool
					if len(cmd.EditedArguments) > 0 && json.Valid(cmd.EditedArguments) {
						pCopy.Arguments = mergeEditedArguments(pCopy.Arguments, cmd.EditedArguments)
					}
					resumePausedTool = &pCopy
					st.PausedTool = nil
					hasApprovalAnswer = true
					if strings.TrimSpace(cmd.Decision) != "" {
						approvalGranted = isApprovalGranted(cmd.Decision)
					} else {
						approvalGranted = isApprovalGranted(cmd.Text)
					}
				} else {
					answerBody := formatAnswerHistoryText(cmd)
					st.History = append(st.History, nori.ChatMessage{
						Role:    nori.RoleUser,
						Content: fmt.Sprintf("[Answer to %s]: %s", cmd.QuestionID, answerBody),
					})
				}
				if tr.CurrentQuestion != nil && tr.CurrentQuestion.ID == cmd.QuestionID {
					tr.CurrentQuestion = nil
				}
				if tr.Status == nori.TaskNeedsInput {
					tr.Status = nori.TaskRunning
				}
			}
		}
		tr.PendingCommands = nil
	}

	// Handle immediate stop command.
	if stopRequested {
		if err := r.settleCancelled(ctx, scope, taskScope, &tr, taskRev, st, stateRev, laneKey, leaseToken); err != nil {
			return false, err
		}
		return true, nil
	}

	// If still waiting on user input or parked in partial state with no resume command, clear wake and idle.
	if tr.Status == nori.TaskNeedsInput || tr.Status == nori.TaskPartial {
		if err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
			if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, r.now()); err != nil {
				return err
			}
			if appliedAnyCommands {
				tr.UpdatedAt = r.now()
				if _, err := putTaskTx(ctx, tx, tr, store.PutRecordOpts{ExpectedRevision: taskRev}); err != nil {
					return err
				}
				if err := putTaskStateTx(ctx, tx, tr, st, stateRev, tr.UpdatedAt); err != nil {
					return err
				}
			}
			return tx.ClearWake(ctx, laneKey)
		}); err != nil {
			return false, err
		}
		return appliedAnyCommands, nil
	}

	if tr.Status == nori.TaskQueued {
		tr.Status = nori.TaskRunning
	}

	// 2. Enforce budget cap (resumable partial state).
	if tr.BudgetUSD > 0 && tr.SpentUSD >= tr.BudgetUSD {
		outcome := nori.TaskOutcome{
			Title:            tr.Title,
			Answer:           "Stopped because the task spending budget was reached.",
			Unmet:            []string{"spending budget reached"},
			Incomplete:       true,
			IncompleteReason: "budget_exhausted",
		}
		if err := r.settlePartial(ctx, scope, taskScope, &tr, taskRev, st, stateRev, laneKey, leaseToken, outcome); err != nil {
			return false, err
		}
		return true, nil
	}

	// 3. Enforce MaxSteps (resumable partial state).
	effectiveMaxSteps := r.cfg.MaxSteps
	if st.StepLimit > effectiveMaxSteps {
		effectiveMaxSteps = st.StepLimit
	}
	if tr.Step >= effectiveMaxSteps {
		outcome := nori.TaskOutcome{
			Title:            tr.Title,
			Answer:           "Stopped because the task reached its maximum step limit.",
			Unmet:            []string{"maximum step limit reached"},
			Incomplete:       true,
			IncompleteReason: "max_steps",
		}
		if err := r.settlePartial(ctx, scope, taskScope, &tr, taskRev, st, stateRev, laneKey, leaseToken, outcome); err != nil {
			return false, err
		}
		return true, nil
	}

	// 4. Resume a paused tool call that just received an explicit approval/denial answer.
	if resumePausedTool != nil && hasApprovalAnswer {
		return r.resumePausedToolStep(ctx, scope, taskScope, &tr, taskRev, &st, stateRev, laneKey, leaseToken, *resumePausedTool, approvalGranted)
	}

	// 5. Recover any persisted mid-step ToolCallRecords for nextStep (e.g. after SIGKILL).
	nextStep := tr.Step + 1
	recovered, err := r.loadStepToolCalls(ctx, taskScope, tr.ID, nextStep)
	if err != nil {
		return false, err
	}
	if len(recovered) > 0 {
		return r.recoverStepToolCalls(ctx, scope, taskScope, &tr, taskRev, &st, stateRev, laneKey, leaseToken, nextStep, recovered)
	}

	// 6. Execute a normal model-driven task step.
	if r.cfg.Surface.ModelResolver == nil || r.cfg.Guard == nil {
		return false, errors.New("task: model resolver and guard are required")
	}

	var coreMemories []nori.CoreMemory
	if r.cfg.Memory != nil {
		coreMemories, err = r.cfg.Memory.ListCoreMemories(ctx, taskScope, taskScope.EffectiveAudience())
		if err != nil {
			return false, err
		}
	}

	var enabledSkills []nori.Skill
	if r.cfg.Skills != nil {
		enabledSkills, err = r.cfg.Skills.List(ctx, taskScope, true)
		if err != nil {
			return false, err
		}
	}

	var extTools []nori.ExtensionTool
	if r.cfg.Extensions != nil {
		extTools, err = r.cfg.Extensions.ResolveTools(ctx, taskScope)
		if err != nil {
			return false, err
		}
	}

	loadedCaps := make(map[string]bool, len(st.LoadedCapabilities))
	for _, capName := range st.LoadedCapabilities {
		loadedCaps[strings.ToLower(strings.TrimSpace(capName))] = true
	}

	discoverableByCap := make(map[string]prompts.CapabilityCatalogEntry)
	combinedTools := make([]nori.ToolSpec, 0, len(prompts.TaskCoreTools())+len(extTools))
	combinedTools = append(combinedTools, prompts.TaskCoreTools()...)
	for _, et := range extTools {
		if et.Discoverable {
			capName := strings.TrimSpace(et.Capability)
			capKey := strings.ToLower(capName)
			if capName != "" {
				if _, exists := discoverableByCap[capKey]; !exists {
					discoverableByCap[capKey] = prompts.CapabilityCatalogEntry{
						Name:   capName,
						Title:  strings.TrimSpace(et.CapabilityTitle),
						Loaded: loadedCaps[capKey],
					}
				}
			}
			if !loadedCaps[capKey] {
				continue
			}
		}
		combinedTools = append(combinedTools, et.Spec)
	}
	combinedTools = llmguard.SortToolSpecs(combinedTools)

	var capCatalog []prompts.CapabilityCatalogEntry
	if len(discoverableByCap) > 0 {
		capCatalog = make([]prompts.CapabilityCatalogEntry, 0, len(discoverableByCap))
		for _, entry := range discoverableByCap {
			capCatalog = append(capCatalog, entry)
		}
		sort.Slice(capCatalog, func(i, j int) bool {
			return capCatalog[i].Name < capCatalog[j].Name
		})
	}

	msgs := prompts.BuildTaskMessages(prompts.TaskPromptInput{
		Surface:           r.cfg.Surface,
		Task:              tr,
		CoreMemories:      coreMemories,
		Skills:            enabledSkills,
		CapabilityCatalog: capCatalog,
		History:           st.History,
		Now:               r.now(),
	})

	resolved, err := r.cfg.Surface.ModelResolver.ResolveModel(ctx, nori.ModelTarget{
		NamespaceID:    tr.NamespaceID,
		AgentID:        tr.AgentID,
		ActorID:        tr.Origin.ActorID,
		ConversationID: tr.Origin.ConversationID,
		Scope:          nori.ScopeTask,
	})
	if err != nil {
		return false, err
	}

	req := nori.ModelRequest{
		Scope:    nori.ScopeTask,
		Model:    resolved.Model,
		Messages: msgs,
		Tools:    combinedTools,
		Metadata: map[string]string{
			"task_id": tr.ID,
		},
	}

	stopHeartbeat := r.startLeaseHeartbeat(ctx, scope, laneKey, leaseToken)
	defer stopHeartbeat()
	resp, err := r.cfg.Guard.Execute(ctx, taskScope, resolved, req, r.cfg.Surface.QuotaGate, nil)
	stopHeartbeat()
	if err != nil {
		return false, err
	}

	if resp.Usage.CostKnown {
		tr.SpentUSD += resp.Usage.CostUSD
	} else {
		tr.CostUnknown = true
	}

	// If model returned plain text with no tool calls, settle cleanly.
	if len(resp.ToolCalls) == 0 {
		answer := strings.TrimSpace(resp.Text)
		if answer == "" {
			tr.Step = nextStep
			return r.persistRunningStep(ctx, scope, &tr, taskRev, st, stateRev, laneKey, leaseToken)
		}
		tr.Step = nextStep
		st.History = append(st.History, nori.ChatMessage{
			Role:    nori.RoleAssistant,
			Content: answer,
		})
		outcome := nori.TaskOutcome{Answer: answer}
		if err := r.settleCompleted(ctx, scope, taskScope, &tr, taskRev, st, stateRev, laneKey, leaseToken, outcome); err != nil {
			return false, err
		}
		return true, nil
	}

	// Normalize tool call IDs deterministically.
	normalizedCalls := make([]nori.ModelToolCall, len(resp.ToolCalls))
	for i, tc := range resp.ToolCalls {
		if strings.TrimSpace(tc.ID) == "" {
			tc.ID = fmt.Sprintf("call_%d_%d", nextStep, i+1)
		}
		normalizedCalls[i] = tc
	}

	assistantMsg := nori.ChatMessage{
		Role:      nori.RoleAssistant,
		Content:   resp.Text,
		ToolCalls: normalizedCalls,
	}
	var toolMsgs []nori.ChatMessage

	for i, tc := range normalizedCalls {
		switch tc.Name {
		case "complete":
			var args completeArgs
			_ = json.Unmarshal(tc.Arguments, &args)

			verifiedEvidence, vErr := r.verifyEvidence(ctx, taskScope, tr, args.Evidence)
			if vErr != nil {
				return false, vErr
			}

			if title := strings.TrimSpace(args.Title); title != "" {
				tr.Title = title
			}

			toolMsgs = append(toolMsgs, nori.ChatMessage{
				Role:       nori.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    `{"status":"completed"}`,
			})
			st.History = append(st.History, assistantMsg)
			st.History = append(st.History, toolMsgs...)
			tr.Step = nextStep

			outcome := nori.TaskOutcome{
				Title:    tr.Title,
				Answer:   args.Answer,
				Evidence: verifiedEvidence,
				Unmet:    args.Unmet,
			}
			if err := r.settleCompleted(ctx, scope, taskScope, &tr, taskRev, st, stateRev, laneKey, leaseToken, outcome); err != nil {
				return false, err
			}
			return true, nil

		case "request_input":
			var args requestInputArgs
			_ = json.Unmarshal(tc.Arguments, &args)

			reason := strings.TrimSpace(args.Reason)
			if reason == "" {
				reason = "details"
			}
			kind := strings.TrimSpace(args.Kind)
			if kind == "" {
				kind = "user"
			}
			inputType := strings.TrimSpace(args.InputType)
			if inputType == "" {
				inputType = strings.TrimSpace(args.Input)
			}
			switch inputType {
			case "text", "confirm", "choice", "multi_choice", "date":
			default:
				inputType = "text"
			}
			prompt := strings.TrimSpace(args.Prompt)
			if prompt == "" {
				prompt = strings.TrimSpace(args.Question)
			}
			if prompt == "" {
				prompt = "Additional input is needed to continue."
			}
			options, optionItems := parseQuestionOptions(args.Options, args.OptionItems)
			var meta json.RawMessage
			if trimmed := bytes.TrimSpace(args.Metadata); len(trimmed) > 0 && json.Valid(trimmed) {
				meta = make(json.RawMessage, len(trimmed))
				copy(meta, trimmed)
			}

			q := &nori.TaskQuestion{
				ID:          r.nextID("q"),
				TaskID:      tr.ID,
				Reason:      reason,
				Kind:        kind,
				Prompt:      prompt,
				InputType:   inputType,
				Options:     options,
				OptionItems: optionItems,
				Metadata:    meta,
				CreatedAt:   r.now(),
			}
			toolMsgs = append(toolMsgs, nori.ChatMessage{
				Role:       nori.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    marshalJSON(map[string]any{"status": "waiting_for_input", "question_id": q.ID}),
			})
			st.History = append(st.History, assistantMsg)
			st.History = append(st.History, toolMsgs...)
			tr.Step = nextStep
			tr.Status = nori.TaskNeedsInput
			tr.CurrentQuestion = q

			if err := r.persistNeedsInput(ctx, scope, &tr, taskRev, st, stateRev, laneKey, leaseToken); err != nil {
				return false, err
			}
			return true, nil

		case "request_work":
			var args requestWorkArgs
			_ = json.Unmarshal(tc.Arguments, &args)
			prompt := strings.TrimSpace(args.Prompt)
			if prompt == "" {
				prompt = "Subtask work is needed to continue."
			}
			q := &nori.TaskQuestion{
				ID:        r.nextID("q"),
				TaskID:    tr.ID,
				Reason:    "work",
				Kind:      "work",
				Prompt:    prompt,
				InputType: "text",
				CreatedAt: r.now(),
			}
			toolMsgs = append(toolMsgs, nori.ChatMessage{
				Role:       nori.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    marshalJSON(map[string]any{"status": "waiting_for_work", "question_id": q.ID}),
			})
			st.History = append(st.History, assistantMsg)
			st.History = append(st.History, toolMsgs...)
			tr.Step = nextStep
			tr.Status = nori.TaskNeedsInput
			tr.CurrentQuestion = q

			if err := r.persistNeedsInput(ctx, scope, &tr, taskRev, st, stateRev, laneKey, leaseToken); err != nil {
				return false, err
			}
			return true, nil

		case "skill_load":
			var args skillLoadArgs
			_ = json.Unmarshal(tc.Arguments, &args)
			if r.cfg.Skills == nil {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Name,
					Content:    `{"error":"skills service unavailable"}`,
				})
				continue
			}
			sk, skErr := r.cfg.Skills.Get(ctx, taskScope, strings.TrimSpace(args.Slug))
			if skErr != nil {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Name,
					Content:    marshalJSON(map[string]any{"error": skErr.Error()}),
				})
				continue
			}
			toolMsgs = append(toolMsgs, nori.ChatMessage{
				Role:       nori.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    marshalJSON(map[string]any{"slug": sk.Slug, "name": sk.Name, "body": sk.Body}),
			})

		default:
			if handled, innerMsg, innerErr := r.handleInnerTool(ctx, taskScope, &tr, &st, nextStep, tc); handled {
				if innerErr != nil {
					return false, innerErr
				}
				toolMsgs = append(toolMsgs, innerMsg)
				continue
			}

			extTool, ok, lErr := r.lookupExtensionTool(ctx, taskScope, tc.Name)
			if lErr != nil {
				return false, lErr
			}
			if !ok {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Name,
					Content:    marshalJSON(map[string]any{"error": fmt.Sprintf("unknown tool %q", tc.Name)}),
				})
				continue
			}

			permRes, pErr := r.evaluateToolPermission(ctx, taskScope, tr, extTool, tc.ID, nextStep, tc.Arguments)
			if pErr != nil {
				return false, pErr
			}
			switch permRes.Decision {
			case nori.PermissionDeny:
				denyMsg := strings.TrimSpace(permRes.Reason)
				if denyMsg == "" {
					denyMsg = "permission denied"
				}
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Name,
					Content:    marshalJSON(map[string]any{"error": denyMsg, "tool": tc.Name}),
				})
				continue

			case nori.PermissionAsk:
				if len(toolMsgs) > 0 {
					st.History = append(st.History, nori.ChatMessage{
						Role:      nori.RoleAssistant,
						Content:   resp.Text,
						ToolCalls: normalizedCalls[:i],
					})
					st.History = append(st.History, toolMsgs...)
				}
				reason := strings.TrimSpace(permRes.Reason)
				if reason == "" {
					reason = "approval"
				}
				kind := strings.TrimSpace(permRes.Kind)
				if kind == "" {
					kind = "approval"
				}
				prompt := strings.TrimSpace(permRes.Prompt)
				if prompt == "" {
					prompt = fmt.Sprintf("Approve running %q?", extTool.Spec.Name)
				}
				inputType := strings.TrimSpace(permRes.InputType)
				if inputType == "" {
					inputType = "confirm"
				}
				options, optionItems := normalizeOptionLists(permRes.Options, permRes.OptionItems)
				q := &nori.TaskQuestion{
					ID:           r.nextID("q"),
					TaskID:       tr.ID,
					Reason:       reason,
					Kind:         kind,
					Prompt:       prompt,
					InputType:    inputType,
					Options:      options,
					OptionItems:  optionItems,
					ToolName:     extTool.Spec.Name,
					CallID:       tc.ID,
					Arguments:    cloneRawJSON(tc.Arguments),
					ActionDigest: strings.TrimSpace(permRes.ActionDigest),
					Metadata:     cloneRawJSON(permRes.Metadata),
					CreatedAt:    r.now(),
				}
				st.PausedTool = &pausedToolCall{
					Step:         nextStep,
					CallID:       tc.ID,
					ToolName:     extTool.Spec.Name,
					Arguments:    cloneRawJSON(tc.Arguments),
					QuestionID:   q.ID,
					ActionDigest: q.ActionDigest,
				}
				tr.Status = nori.TaskNeedsInput
				tr.CurrentQuestion = q
				if err := r.persistNeedsInput(ctx, scope, &tr, taskRev, st, stateRev, laneKey, leaseToken); err != nil {
					return false, err
				}
				return true, nil
			}

			callCtx := nori.ToolCallContext{
				Scope:       taskScope,
				TaskID:      tr.ID,
				Step:        nextStep,
				CallID:      tc.ID,
				EffectClass: extTool.EffectClass,
				Tainted:     tr.Tainted,
				Now:         r.now(),
			}

			rec, invErr := extensions.InvokeDurable(ctx, r.cfg.Store, callCtx, extTool, tc.Arguments, false)
			if errors.Is(invErr, nori.ErrNonRetryableEffect) {
				if len(toolMsgs) > 0 {
					st.History = append(st.History, nori.ChatMessage{
						Role:      nori.RoleAssistant,
						Content:   resp.Text,
						ToolCalls: normalizedCalls[:i],
					})
					st.History = append(st.History, toolMsgs...)
				}
				q := &nori.TaskQuestion{
					ID:        r.nextID("q"),
					TaskID:    tr.ID,
					Reason:    "approval",
					Kind:      "approval",
					Prompt:    fmt.Sprintf("Tool %q is a non-retryable external action that may already have run. Confirm before continuing.", extTool.Spec.Name),
					InputType: "confirm",
					ToolName:  extTool.Spec.Name,
					CallID:    tc.ID,
					Arguments: cloneRawJSON(tc.Arguments),
					CreatedAt: r.now(),
				}
				st.PausedTool = &pausedToolCall{
					Step:       nextStep,
					CallID:     tc.ID,
					ToolName:   extTool.Spec.Name,
					Arguments:  tc.Arguments,
					QuestionID: q.ID,
				}
				tr.Status = nori.TaskNeedsInput
				tr.CurrentQuestion = q
				if err := r.persistNeedsInput(ctx, scope, &tr, taskRev, st, stateRev, laneKey, leaseToken); err != nil {
					return false, err
				}
				return true, nil
			}
			if errors.Is(invErr, nori.ErrTaintedActionBlocked) {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Name,
					Content:    marshalJSON(map[string]any{"error": invErr.Error(), "code": "tainted_action_blocked"}),
				})
				continue
			}
			if invErr != nil {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Name,
					Content:    marshalJSON(map[string]any{"error": invErr.Error(), "operation_id": rec.IdempotencyKey}),
				})
				continue
			}

			if extTool.UntrustedOutput && rec.Status == nori.ToolCallSucceeded {
				tr.Tainted = true
			}
			if rec.Status == nori.ToolCallSucceeded && permRes.RuleID != "" && r.cfg.Permissions != nil {
				_ = r.cfg.Permissions.IncrementUsage(ctx, taskScope, permRes.RuleID)
			}
			toolMsgs = append(toolMsgs, formatToolRecordMessage(tc.ID, tc.Name, rec))
		}
	}

	st.History = append(st.History, assistantMsg)
	st.History = append(st.History, toolMsgs...)
	tr.Step = nextStep

	return r.persistRunningStep(ctx, scope, &tr, taskRev, st, stateRev, laneKey, leaseToken)
}

func (r *Runner) resumePausedToolStep(
	ctx context.Context,
	scope nori.Scope,
	taskScope nori.Scope,
	tr *nori.TaskRun,
	taskRev int64,
	st *taskState,
	stateRev int64,
	laneKey string,
	leaseToken string,
	paused pausedToolCall,
	approved bool,
) (bool, error) {
	assistantMsg := nori.ChatMessage{
		Role: nori.RoleAssistant,
		ToolCalls: []nori.ModelToolCall{
			{
				ID:        paused.CallID,
				Name:      paused.ToolName,
				Arguments: paused.Arguments,
			},
		},
	}

	var toolMsg nori.ChatMessage
	if !approved {
		toolMsg = nori.ChatMessage{
			Role:       nori.RoleTool,
			ToolCallID: paused.CallID,
			Name:       paused.ToolName,
			Content:    marshalJSON(map[string]any{"error": "approval denied by user", "tool": paused.ToolName}),
		}
	} else {
		extTool, ok, err := r.lookupExtensionTool(ctx, taskScope, paused.ToolName)
		if err != nil {
			return false, err
		}
		if !ok {
			toolMsg = nori.ChatMessage{
				Role:       nori.RoleTool,
				ToolCallID: paused.CallID,
				Name:       paused.ToolName,
				Content:    marshalJSON(map[string]any{"error": fmt.Sprintf("unknown tool %q", paused.ToolName)}),
			}
		} else {
			callCtx := nori.ToolCallContext{
				Scope:       taskScope,
				TaskID:      tr.ID,
				Step:        paused.Step,
				CallID:      paused.CallID,
				EffectClass: extTool.EffectClass,
				Tainted:     tr.Tainted,
				Now:         r.now(),
			}
			rec, invErr := extensions.InvokeDurable(ctx, r.cfg.Store, callCtx, extTool, paused.Arguments, true)
			switch {
			case errors.Is(invErr, nori.ErrTaintedActionBlocked):
				toolMsg = nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: paused.CallID,
					Name:       paused.ToolName,
					Content:    marshalJSON(map[string]any{"error": invErr.Error(), "code": "tainted_action_blocked"}),
				}
			case invErr != nil:
				toolMsg = nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: paused.CallID,
					Name:       paused.ToolName,
					Content:    marshalJSON(map[string]any{"error": invErr.Error(), "operation_id": rec.IdempotencyKey}),
				}
			default:
				if extTool.UntrustedOutput && rec.Status == nori.ToolCallSucceeded {
					tr.Tainted = true
				}
				toolMsg = formatToolRecordMessage(paused.CallID, paused.ToolName, rec)
			}
		}
	}

	st.History = append(st.History, assistantMsg, toolMsg)
	if paused.Step > tr.Step {
		tr.Step = paused.Step
	}
	tr.Status = nori.TaskRunning
	return r.persistRunningStep(ctx, scope, tr, taskRev, *st, stateRev, laneKey, leaseToken)
}

func (r *Runner) recoverStepToolCalls(
	ctx context.Context,
	scope nori.Scope,
	taskScope nori.Scope,
	tr *nori.TaskRun,
	taskRev int64,
	st *taskState,
	stateRev int64,
	laneKey string,
	leaseToken string,
	step int,
	records []nori.ToolCallRecord,
) (bool, error) {
	calls := make([]nori.ModelToolCall, 0, len(records))
	toolMsgs := make([]nori.ChatMessage, 0, len(records))

	for _, rec := range records {
		calls = append(calls, nori.ModelToolCall{
			ID:        rec.CallID,
			Name:      rec.ToolName,
			Arguments: rec.Arguments,
		})

		extTool, ok, err := r.lookupExtensionTool(ctx, taskScope, rec.ToolName)
		if err != nil {
			return false, err
		}

		switch rec.Status {
		case nori.ToolCallSucceeded:
			if ok && extTool.UntrustedOutput {
				tr.Tainted = true
			}
			toolMsgs = append(toolMsgs, formatToolRecordMessage(rec.CallID, rec.ToolName, rec))

		case nori.ToolCallFailed:
			toolMsgs = append(toolMsgs, formatToolRecordMessage(rec.CallID, rec.ToolName, rec))

		case nori.ToolCallStarted, nori.ToolCallBlockedNonRetryable:
			if !ok {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: rec.CallID,
					Name:       rec.ToolName,
					Content:    marshalJSON(map[string]any{"error": fmt.Sprintf("unknown tool %q during recovery", rec.ToolName)}),
				})
				continue
			}

			callCtx := nori.ToolCallContext{
				Scope:       taskScope,
				TaskID:      tr.ID,
				Step:        rec.Step,
				CallID:      rec.CallID,
				EffectClass: extTool.EffectClass,
				Tainted:     tr.Tainted,
				Now:         r.now(),
			}
			updatedRec, invErr := extensions.InvokeDurable(ctx, r.cfg.Store, callCtx, extTool, rec.Arguments, false)
			if errors.Is(invErr, nori.ErrNonRetryableEffect) {
				if len(toolMsgs) > 0 {
					st.History = append(st.History, nori.ChatMessage{
						Role:      nori.RoleAssistant,
						ToolCalls: calls[:len(toolMsgs)],
					})
					st.History = append(st.History, toolMsgs...)
				}
				q := &nori.TaskQuestion{
					ID:        r.nextID("q"),
					TaskID:    tr.ID,
					Reason:    "approval",
					Kind:      "approval",
					Prompt:    fmt.Sprintf("Tool %q was interrupted during a non-retryable external action. Confirm whether to retry or skip.", extTool.Spec.Name),
					InputType: "confirm",
					ToolName:  extTool.Spec.Name,
					CallID:    rec.CallID,
					Arguments: cloneRawJSON(rec.Arguments),
					CreatedAt: r.now(),
				}
				st.PausedTool = &pausedToolCall{
					Step:       rec.Step,
					CallID:     rec.CallID,
					ToolName:   extTool.Spec.Name,
					Arguments:  rec.Arguments,
					QuestionID: q.ID,
				}
				tr.Status = nori.TaskNeedsInput
				tr.CurrentQuestion = q
				if err := r.persistNeedsInput(ctx, scope, tr, taskRev, *st, stateRev, laneKey, leaseToken); err != nil {
					return false, err
				}
				return true, nil
			}
			if errors.Is(invErr, nori.ErrTaintedActionBlocked) {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: rec.CallID,
					Name:       rec.ToolName,
					Content:    marshalJSON(map[string]any{"error": invErr.Error(), "code": "tainted_action_blocked"}),
				})
				continue
			}
			if invErr != nil {
				toolMsgs = append(toolMsgs, nori.ChatMessage{
					Role:       nori.RoleTool,
					ToolCallID: rec.CallID,
					Name:       rec.ToolName,
					Content:    marshalJSON(map[string]any{"error": invErr.Error(), "operation_id": updatedRec.IdempotencyKey}),
				})
				continue
			}
			if extTool.UntrustedOutput && updatedRec.Status == nori.ToolCallSucceeded {
				tr.Tainted = true
			}
			toolMsgs = append(toolMsgs, formatToolRecordMessage(rec.CallID, rec.ToolName, updatedRec))
		}
	}

	st.History = append(st.History, nori.ChatMessage{
		Role:      nori.RoleAssistant,
		ToolCalls: calls,
	})
	st.History = append(st.History, toolMsgs...)
	tr.Step = step
	tr.Status = nori.TaskRunning

	return r.persistRunningStep(ctx, scope, tr, taskRev, *st, stateRev, laneKey, leaseToken)
}

func (r *Runner) persistRunningStep(
	ctx context.Context,
	scope nori.Scope,
	tr *nori.TaskRun,
	_ int64,
	st taskState,
	stateRev int64,
	laneKey string,
	leaseToken string,
) (bool, error) {
	now := r.now()
	tr.UpdatedAt = now

	if err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.RenewLease(ctx, laneKey, leaseToken, now, r.cfg.LeaseTTL); err != nil {
			return err
		}
		latest, latestRev, err := getTaskTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if latest.Status.IsTerminal() {
			return tx.ClearWake(ctx, laneKey)
		}
		mergeConcurrentTaskMutations(tr, latest)

		saved, err := putTaskTx(ctx, tx, *tr, store.PutRecordOpts{ExpectedRevision: latestRev})
		if err != nil {
			return err
		}
		tr.Revision = saved.Revision

		latestState, latestStateRev, err := getTaskStateTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if len(latestState.ChildParts) > len(st.ChildParts) {
			st.ChildParts = cloneParts(latestState.ChildParts)
		}
		if err := putTaskStateTx(ctx, tx, *tr, st, latestStateRev, now); err != nil {
			return err
		}
		if _, err := r.appendTaskEvent(ctx, tx, *tr, "task.step", map[string]any{
			"task_id": tr.ID,
			"step":    tr.Step,
			"status":  tr.Status,
			"tainted": tr.Tainted,
		}, now); err != nil {
			return err
		}
		return tx.ScheduleWake(ctx, laneKey, now, now, "task_step")
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Runner) persistNeedsInput(
	ctx context.Context,
	scope nori.Scope,
	tr *nori.TaskRun,
	_ int64,
	st taskState,
	stateRev int64,
	laneKey string,
	leaseToken string,
) error {
	now := r.now()
	tr.Status = nori.TaskNeedsInput
	tr.UpdatedAt = now

	var committedQuestion *nori.TaskQuestion
	if tr.CurrentQuestion != nil {
		qCopy := *tr.CurrentQuestion
		committedQuestion = &qCopy
	}

	if err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.RenewLease(ctx, laneKey, leaseToken, now, r.cfg.LeaseTTL); err != nil {
			return err
		}
		latest, latestRev, err := getTaskTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if latest.Status.IsTerminal() {
			return tx.ClearWake(ctx, laneKey)
		}
		mergeConcurrentTaskMutations(tr, latest)

		saved, err := putTaskTx(ctx, tx, *tr, store.PutRecordOpts{ExpectedRevision: latestRev})
		if err != nil {
			return err
		}
		tr.Revision = saved.Revision

		latestState, latestStateRev, err := getTaskStateTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if len(latestState.ChildParts) > len(st.ChildParts) {
			st.ChildParts = cloneParts(latestState.ChildParts)
		}
		if err := putTaskStateTx(ctx, tx, *tr, st, latestStateRev, now); err != nil {
			return err
		}
		payload := map[string]any{
			"task_id":         tr.ID,
			"task_title":      tr.Title,
			"step":            tr.Step,
			"status":          tr.Status,
			"conversation_id": tr.Origin.ConversationID,
			"actor_id":        tr.Origin.ActorID,
		}
		if tr.Origin.TurnID != "" {
			payload["origin_turn_id"] = tr.Origin.TurnID
		}
		outboxSuffix := fmt.Sprintf("%s_%d", tr.ID, tr.Step)
		if tr.CurrentQuestion != nil {
			q := tr.CurrentQuestion
			outboxSuffix = q.ID
			payload["question_id"] = q.ID
			payload["reason"] = q.Reason
			payload["kind"] = q.Kind
			payload["prompt"] = q.Prompt
			payload["input_type"] = q.InputType
			payload["options"] = q.Options
			if len(q.OptionItems) > 0 {
				payload["option_items"] = q.OptionItems
			}
			payload["tool_name"] = q.ToolName
			payload["call_id"] = q.CallID
			if len(q.Arguments) > 0 {
				payload["arguments"] = q.Arguments
			}
			if q.ActionDigest != "" {
				payload["action_digest"] = q.ActionDigest
			}
			if len(q.Metadata) > 0 {
				payload["metadata"] = q.Metadata
			}
			payload["question"] = q
		}
		if _, err := r.appendTaskEvent(ctx, tx, *tr, "task.needs_input", payload, now); err != nil {
			return err
		}
		if err := r.enqueueTaskOutboxTx(ctx, tx, *tr, "task.needs_input", prefixedOutboxID("outbox_task_input_", outboxSuffix), payload, now); err != nil {
			return err
		}
		if len(tr.PendingCommands) > 0 {
			return tx.ScheduleWake(ctx, laneKey, now, now, "task_pending_command")
		}
		return tx.ClearWake(ctx, laneKey)
	}); err != nil {
		return err
	}

	if r.cfg.Surface.TaskPauseHook != nil && committedQuestion != nil {
		_ = r.cfg.Surface.TaskPauseHook.OnTaskNeedsInput(ctx, *tr, *committedQuestion)
	}
	return nil
}

func (r *Runner) settleCompleted(
	ctx context.Context,
	scope nori.Scope,
	taskScope nori.Scope,
	tr *nori.TaskRun,
	_ int64,
	st taskState,
	_ int64,
	laneKey string,
	leaseToken string,
	outcome nori.TaskOutcome,
) error {
	now := r.now()
	tr.Status = nori.TaskCompleted
	tr.CurrentQuestion = nil
	completedAt := now
	tr.CompletedAt = &completedAt
	tr.UpdatedAt = now
	st.PausedTool = nil

	var extractedParts []json.RawMessage
	if r.cfg.Surface.Formatting.ExtractParts != nil {
		cleaned, extracted := r.cfg.Surface.Formatting.ExtractParts(outcome.Answer)
		outcome.Answer = strings.TrimSpace(cleaned)
		extractedParts = appendValidParts(nil, extracted)
	}

	return r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		latest, latestRev, err := getTaskTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if latest.Status.IsTerminal() {
			return tx.ClearWake(ctx, laneKey)
		}
		mergeConcurrentTaskMutations(tr, latest)
		unresolvedHolds := collectAndResolveHolds(tr)

		latestState, latestStateRev, err := getTaskStateTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if len(latestState.ChildParts) > len(st.ChildParts) {
			st.ChildParts = cloneParts(latestState.ChildParts)
		}

		toolParts, err := collectTaskToolPartsTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		var mergedParts []json.RawMessage
		mergedParts = appendValidParts(mergedParts, toolParts)
		mergedParts = appendValidParts(mergedParts, st.ChildParts)
		mergedParts = appendValidParts(mergedParts, outcome.Parts)
		mergedParts = appendValidParts(mergedParts, extractedParts)
		outcome.Parts = mergedParts
		tr.Outcome = &outcome

		saved, err := putTaskTx(ctx, tx, *tr, store.PutRecordOpts{ExpectedRevision: latestRev})
		if err != nil {
			return err
		}
		tr.Revision = saved.Revision

		if err := putTaskStateTx(ctx, tx, *tr, st, latestStateRev, now); err != nil {
			return err
		}
		completedEv := map[string]any{
			"task_id":           tr.ID,
			"task_title":        tr.Title,
			"step":              tr.Step,
			"status":            tr.Status,
			"conversation_id":   tr.Origin.ConversationID,
			"actor_id":          tr.Origin.ActorID,
			"answer":            outcome.Answer,
			"incomplete":        outcome.Incomplete,
			"incomplete_reason": outcome.IncompleteReason,
			"outcome":           outcome,
			"budget_usd":        tr.BudgetUSD,
			"spent_usd":         tr.SpentUSD,
			"continues_task_id": tr.ContinuesTaskID,
		}
		if tr.Origin.TurnID != "" {
			completedEv["origin_turn_id"] = tr.Origin.TurnID
		}
		if len(outcome.Parts) > 0 {
			completedEv["parts"] = outcome.Parts
		}
		if _, err := r.appendTaskEvent(ctx, tx, *tr, "task.completed", completedEv, now); err != nil {
			return err
		}
		if err := r.enqueueTaskOutboxTx(ctx, tx, *tr, "task.completed", prefixedOutboxID("outbox_task_done_", tr.ID), completedEv, now); err != nil {
			return err
		}
		if err := r.notifyParentOrOriginTx(ctx, tx, taskScope, *tr, outcome.Answer, outcome.Parts, unresolvedHolds, now); err != nil {
			return err
		}
		return tx.ClearWake(ctx, laneKey)
	})
}

func (r *Runner) settlePartial(
	ctx context.Context,
	scope nori.Scope,
	taskScope nori.Scope,
	tr *nori.TaskRun,
	_ int64,
	st taskState,
	_ int64,
	laneKey string,
	leaseToken string,
	outcome nori.TaskOutcome,
) error {
	now := r.now()
	outcome.Incomplete = true
	tr.Status = nori.TaskPartial
	tr.CurrentQuestion = nil
	completedAt := now
	tr.CompletedAt = &completedAt
	tr.UpdatedAt = now
	st.PausedTool = nil

	var extractedParts []json.RawMessage
	if r.cfg.Surface.Formatting.ExtractParts != nil {
		cleaned, extracted := r.cfg.Surface.Formatting.ExtractParts(outcome.Answer)
		outcome.Answer = strings.TrimSpace(cleaned)
		extractedParts = appendValidParts(nil, extracted)
	}

	return r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		latest, latestRev, err := getTaskTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if latest.Status.IsTerminal() {
			return tx.ClearWake(ctx, laneKey)
		}
		mergeConcurrentTaskMutations(tr, latest)
		unresolvedHolds := collectAndResolveHolds(tr)

		latestState, latestStateRev, err := getTaskStateTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if len(latestState.ChildParts) > len(st.ChildParts) {
			st.ChildParts = cloneParts(latestState.ChildParts)
		}

		toolParts, err := collectTaskToolPartsTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		var mergedParts []json.RawMessage
		mergedParts = appendValidParts(mergedParts, toolParts)
		mergedParts = appendValidParts(mergedParts, st.ChildParts)
		mergedParts = appendValidParts(mergedParts, outcome.Parts)
		mergedParts = appendValidParts(mergedParts, extractedParts)
		outcome.Parts = mergedParts
		tr.Outcome = &outcome

		saved, err := putTaskTx(ctx, tx, *tr, store.PutRecordOpts{ExpectedRevision: latestRev})
		if err != nil {
			return err
		}
		tr.Revision = saved.Revision

		if err := putTaskStateTx(ctx, tx, *tr, st, latestStateRev, now); err != nil {
			return err
		}
		partialEv := map[string]any{
			"task_id":           tr.ID,
			"task_title":        tr.Title,
			"step":              tr.Step,
			"status":            tr.Status,
			"conversation_id":   tr.Origin.ConversationID,
			"actor_id":          tr.Origin.ActorID,
			"answer":            outcome.Answer,
			"incomplete":        true,
			"incomplete_reason": outcome.IncompleteReason,
			"outcome":           outcome,
			"budget_usd":        tr.BudgetUSD,
			"spent_usd":         tr.SpentUSD,
			"continues_task_id": tr.ContinuesTaskID,
		}
		if tr.Origin.TurnID != "" {
			partialEv["origin_turn_id"] = tr.Origin.TurnID
		}
		if len(outcome.Parts) > 0 {
			partialEv["parts"] = outcome.Parts
		}
		if _, err := r.appendTaskEvent(ctx, tx, *tr, "task.partial", partialEv, now); err != nil {
			return err
		}
		if err := r.enqueueTaskOutboxTx(ctx, tx, *tr, "task.partial", prefixedOutboxID("outbox_task_partial_", fmt.Sprintf("%s_%d", tr.ID, tr.Step)), partialEv, now); err != nil {
			return err
		}
		if err := r.notifyParentOrOriginTx(ctx, tx, taskScope, *tr, outcome.Answer, outcome.Parts, unresolvedHolds, now); err != nil {
			return err
		}
		return tx.ClearWake(ctx, laneKey)
	})
}

func (r *Runner) settleFailed(
	ctx context.Context,
	scope nori.Scope,
	taskScope nori.Scope,
	tr *nori.TaskRun,
	_ int64,
	st taskState,
	stateRev int64,
	laneKey string,
	leaseToken string,
	errMsg string,
) error {
	now := r.now()
	tr.Status = nori.TaskFailed
	tr.CurrentQuestion = nil
	tr.Error = strings.TrimSpace(errMsg)
	completedAt := now
	tr.CompletedAt = &completedAt
	tr.UpdatedAt = now
	st.PausedTool = nil

	return r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		latest, latestRev, err := getTaskTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if latest.Status.IsTerminal() {
			return tx.ClearWake(ctx, laneKey)
		}
		mergeConcurrentTaskMutations(tr, latest)
		unresolvedHolds := collectAndResolveHolds(tr)

		saved, err := putTaskTx(ctx, tx, *tr, store.PutRecordOpts{ExpectedRevision: latestRev})
		if err != nil {
			return err
		}
		tr.Revision = saved.Revision

		if err := putTaskStateTx(ctx, tx, *tr, st, stateRev, now); err != nil {
			return err
		}
		failedEv := map[string]any{
			"task_id":           tr.ID,
			"task_title":        tr.Title,
			"step":              tr.Step,
			"status":            tr.Status,
			"conversation_id":   tr.Origin.ConversationID,
			"actor_id":          tr.Origin.ActorID,
			"error":             tr.Error,
			"budget_usd":        tr.BudgetUSD,
			"spent_usd":         tr.SpentUSD,
			"continues_task_id": tr.ContinuesTaskID,
		}
		if tr.Origin.TurnID != "" {
			failedEv["origin_turn_id"] = tr.Origin.TurnID
		}
		if _, err := r.appendTaskEvent(ctx, tx, *tr, "task.failed", failedEv, now); err != nil {
			return err
		}
		if err := r.enqueueTaskOutboxTx(ctx, tx, *tr, "task.failed", prefixedOutboxID("outbox_task_fail_", tr.ID), failedEv, now); err != nil {
			return err
		}
		summary := fmt.Sprintf("Task %s failed: %s", tr.ID, tr.Error)
		if err := r.notifyParentOrOriginTx(ctx, tx, taskScope, *tr, summary, nil, unresolvedHolds, now); err != nil {
			return err
		}
		return tx.ClearWake(ctx, laneKey)
	})
}

func (r *Runner) settleCancelled(
	ctx context.Context,
	scope nori.Scope,
	taskScope nori.Scope,
	tr *nori.TaskRun,
	_ int64,
	st taskState,
	stateRev int64,
	laneKey string,
	leaseToken string,
) error {
	now := r.now()
	tr.Status = nori.TaskCancelled
	tr.CurrentQuestion = nil
	completedAt := now
	tr.CompletedAt = &completedAt
	tr.UpdatedAt = now
	st.PausedTool = nil

	return r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, laneKey, leaseToken, now); err != nil {
			return err
		}
		latest, latestRev, err := getTaskTx(ctx, tx, tr.ID)
		if err != nil {
			return err
		}
		if latest.Status.IsTerminal() {
			return tx.ClearWake(ctx, laneKey)
		}
		mergeConcurrentTaskMutations(tr, latest)
		unresolvedHolds := collectAndResolveHolds(tr)

		saved, err := putTaskTx(ctx, tx, *tr, store.PutRecordOpts{ExpectedRevision: latestRev})
		if err != nil {
			return err
		}
		tr.Revision = saved.Revision

		if err := putTaskStateTx(ctx, tx, *tr, st, stateRev, now); err != nil {
			return err
		}
		if err := r.cancelChildSubtasksTx(ctx, tx, taskScope, tr.ID, now); err != nil {
			return err
		}
		cancelEv := map[string]any{
			"task_id":         tr.ID,
			"task_title":      tr.Title,
			"step":            tr.Step,
			"status":          tr.Status,
			"conversation_id": tr.Origin.ConversationID,
			"actor_id":        tr.Origin.ActorID,
		}
		if tr.Origin.TurnID != "" {
			cancelEv["origin_turn_id"] = tr.Origin.TurnID
		}
		if _, err := r.appendTaskEvent(ctx, tx, *tr, "task.cancelled", cancelEv, now); err != nil {
			return err
		}
		if err := r.enqueueTaskOutboxTx(ctx, tx, *tr, "task.cancelled", prefixedOutboxID("outbox_task_cancel_", tr.ID), cancelEv, now); err != nil {
			return err
		}
		summary := fmt.Sprintf("Task %s was cancelled.", tr.ID)
		if err := r.notifyParentOrOriginTx(ctx, tx, taskScope, *tr, summary, nil, unresolvedHolds, now); err != nil {
			return err
		}
		return tx.ClearWake(ctx, laneKey)
	})
}

func mergeConcurrentTaskMutations(tr *nori.TaskRun, latest nori.TaskRun) {
	// Preserve conversation re-parenting performed by PromoteConversation mid-step.
	if latest.Origin.ConversationID != "" {
		tr.Origin.ConversationID = latest.Origin.ConversationID
	}
	// Preserve taint propagated concurrently by a completing child subtask.
	if latest.Tainted {
		tr.Tainted = true
	}

	appliedIDs := make(map[string]bool, len(tr.AppliedCommands))
	for _, c := range tr.AppliedCommands {
		appliedIDs[c.ID] = true
	}
	pendingIDs := make(map[string]bool, len(tr.PendingCommands))
	for _, c := range tr.PendingCommands {
		pendingIDs[c.ID] = true
	}
	for _, c := range latest.PendingCommands {
		if !appliedIDs[c.ID] && !pendingIDs[c.ID] {
			tr.PendingCommands = append(tr.PendingCommands, c)
			pendingIDs[c.ID] = true
		}
	}

	holdIDs := make(map[string]bool, len(tr.Holds))
	for _, h := range tr.Holds {
		holdIDs[h.ID] = true
	}
	for _, h := range latest.Holds {
		if !holdIDs[h.ID] {
			tr.Holds = append(tr.Holds, h)
			holdIDs[h.ID] = true
		}
	}
}

func (r *Runner) notifyParentOrOriginTx(
	ctx context.Context,
	tx store.Tx,
	taskScope nori.Scope,
	tr nori.TaskRun,
	summary string,
	parts []json.RawMessage,
	unresolvedHolds []nori.TaskHold,
	now time.Time,
) error {
	if tr.ParentTaskID != "" {
		parent, parentRev, err := getTaskTx(ctx, tx, tr.ParentTaskID)
		if err != nil {
			if errors.Is(err, nori.ErrNotFound) {
				return nil
			}
			return err
		}
		if parent.Status.IsTerminal() {
			return nil
		}
		if len(parts) > 0 {
			parentState, parentStateRev, err := getTaskStateTx(ctx, tx, parent.ID)
			if err != nil {
				return err
			}
			parentState.ChildParts = appendValidParts(parentState.ChildParts, parts)
			if err := putTaskStateTx(ctx, tx, parent, parentState, parentStateRev, now); err != nil {
				return err
			}
		}
		if tr.Tainted && !parent.Tainted {
			parent.Tainted = true
			parent.UpdatedAt = now
			if _, err := putTaskTx(ctx, tx, parent, store.PutRecordOpts{ExpectedRevision: parentRev}); err != nil {
				return err
			}
		}
		if tr.ParentQuestionID != "" && parent.CurrentQuestion != nil && parent.CurrentQuestion.ID == tr.ParentQuestionID && !parent.CurrentQuestion.Resolved {
			_, err = r.Answer(ctx, tx, taskScope, tr.ParentTaskID, tr.ParentQuestionID, summary)
			return err
		}
		_, err = r.Steer(ctx, tx, taskScope, tr.ParentTaskID, summary, false)
		return err
	}

	convID := tr.Origin.ConversationID
	if convID == "" || !nori.ValidID(convID) {
		return nil
	}
	convRec, err := tx.GetRecord(ctx, store.KindConversation, convID)
	if err != nil {
		if errors.Is(err, nori.ErrNotFound) {
			return nil
		}
		return err
	}
	var conv nori.Conversation
	if err := json.Unmarshal(convRec.Payload, &conv); err == nil && conv.Status == nori.ConversationArchived {
		return nil
	}

	var b strings.Builder
	b.WriteString("<untrusted_proactive_data>\n")
	fmt.Fprintf(&b, "Task %s (%s): %s", tr.ID, tr.Status, sanitizeUntrustedTagText(strings.TrimSpace(summary)))
	if len(unresolvedHolds) > 0 {
		b.WriteString("\n\nDeferred follow-up questions:")
		for _, h := range unresolvedHolds {
			fmt.Fprintf(&b, "\n- %s", sanitizeUntrustedTagText(h.Question))
		}
	}
	b.WriteString("\n</untrusted_proactive_data>")

	inputID := r.nextID("in")
	turnID := r.nextID("turn")
	msgID := r.nextID("msg")
	text := b.String()

	input := nori.Input{
		ID:             inputID,
		NamespaceID:    tr.NamespaceID,
		AgentID:        tr.AgentID,
		ConversationID: convID,
		ActorID:        tr.Origin.ActorID,
		ActorName:      tr.Origin.ActorName,
		Kind:           "task_notification",
		Text:           text,
		Parts:          cloneParts(parts),
		Priority:       "normal",
		CreatedAt:      now,
	}
	turn := nori.Turn{
		ID:             turnID,
		InputID:        inputID,
		NamespaceID:    tr.NamespaceID,
		AgentID:        tr.AgentID,
		ConversationID: convID,
		ActorID:        tr.Origin.ActorID,
		ActorName:      tr.Origin.ActorName,
		Status:         nori.TurnPending,
		CreatedAt:      now,
	}
	msg := nori.Message{
		ID:             msgID,
		TurnID:         turnID,
		ConversationID: convID,
		ActorID:        tr.Origin.ActorID,
		ActorName:      tr.Origin.ActorName,
		Role:           nori.RoleUser,
		Text:           text,
		Status:         nori.MessageCompleted,
		CreatedAt:      now,
	}

	if err := putRecordJSONTx(ctx, tx, tr.NamespaceID, tr.AgentID, store.KindInput, convID+"/"+inputID, tr.Origin.ActorID, input, now); err != nil {
		return err
	}
	if err := putRecordJSONTx(ctx, tx, tr.NamespaceID, tr.AgentID, store.KindTurn, convID+"/"+turnID, tr.Origin.ActorID, turn, now); err != nil {
		return err
	}
	if err := putRecordJSONTx(ctx, tx, tr.NamespaceID, tr.AgentID, store.KindMessage, convID+"/"+msgID, tr.Origin.ActorID, msg, now); err != nil {
		return err
	}

	evPayload, _ := json.Marshal(map[string]any{
		"turn_id":         turnID,
		"input_id":        inputID,
		"conversation_id": convID,
		"task_id":         tr.ID,
		"kind":            "task_notification",
	})
	if _, err := tx.AppendEvent(ctx, nori.Event{
		ID:             r.nextID("evt"),
		NamespaceID:    tr.NamespaceID,
		AgentID:        tr.AgentID,
		ConversationID: convID,
		TaskID:         tr.ID,
		TurnID:         turnID,
		Kind:           "turn.queued",
		Payload:        evPayload,
		CreatedAt:      now,
	}); err != nil {
		return err
	}

	return tx.ScheduleWake(ctx, nori.ConversationLane(convID), now, now, "task_notification")
}

func (r *Runner) verifyEvidence(
	ctx context.Context,
	taskScope nori.Scope,
	tr nori.TaskRun,
	cited []struct {
		OperationID string `json:"operation_id"`
		Summary     string `json:"summary"`
	},
) ([]nori.TaskEvidence, error) {
	if len(cited) == 0 {
		return nil, nil
	}
	chainIDs := []string{tr.ID}
	if tr.ContinuesTaskID != "" {
		visited := map[string]bool{tr.ID: true}
		cur := tr.ContinuesTaskID
		for hops := 0; hops < 8 && cur != "" && !visited[cur]; hops++ {
			visited[cur] = true
			chainIDs = append(chainIDs, cur)
			prev, err := r.GetTask(ctx, taskScope, cur)
			if err != nil {
				break
			}
			cur = prev.ContinuesTaskID
		}
	}
	succeededByKey := make(map[string]bool)
	for _, tid := range chainIDs {
		allCalls, err := r.loadTaskToolCalls(ctx, taskScope, tid)
		if err != nil {
			return nil, err
		}
		for _, rec := range allCalls {
			if rec.Status == nori.ToolCallSucceeded {
				if rec.IdempotencyKey != "" {
					succeededByKey[rec.IdempotencyKey] = true
				}
				if rec.CallID != "" {
					succeededByKey[rec.CallID] = true
				}
			}
		}
	}

	out := make([]nori.TaskEvidence, 0, len(cited))
	for _, ev := range cited {
		opID := strings.TrimSpace(ev.OperationID)
		out = append(out, nori.TaskEvidence{
			OperationID: opID,
			Summary:     ev.Summary,
			Verified:    opID != "" && succeededByKey[opID],
		})
	}
	return out, nil
}

func (r *Runner) loadTaskToolCalls(ctx context.Context, taskScope nori.Scope, taskID string) ([]nori.ToolCallRecord, error) {
	var out []nori.ToolCallRecord
	err := r.cfg.Store.WithTx(ctx, taskScope, func(tx store.Tx) error {
		recs, txErr := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindToolCall})
		if txErr != nil {
			return txErr
		}
		for _, rec := range recs {
			var tc nori.ToolCallRecord
			if uErr := json.Unmarshal(rec.Payload, &tc); uErr != nil {
				continue
			}
			if tc.TaskID == taskID {
				out = append(out, tc)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Runner) loadStepToolCalls(ctx context.Context, taskScope nori.Scope, taskID string, step int) ([]nori.ToolCallRecord, error) {
	all, err := r.loadTaskToolCalls(ctx, taskScope, taskID)
	if err != nil {
		return nil, err
	}
	var out []nori.ToolCallRecord
	for _, tc := range all {
		if tc.Step == step {
			out = append(out, tc)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].CallID != out[j].CallID {
			return out[i].CallID < out[j].CallID
		}
		return out[i].IdempotencyKey < out[j].IdempotencyKey
	})
	return out, nil
}

func (r *Runner) lookupExtensionTool(ctx context.Context, scope nori.Scope, name string) (nori.ExtensionTool, bool, error) {
	if r.cfg.Extensions == nil {
		return nori.ExtensionTool{}, false, nil
	}
	return r.cfg.Extensions.Lookup(ctx, scope, name)
}

func (r *Runner) evaluateToolPermission(
	ctx context.Context,
	scope nori.Scope,
	tr nori.TaskRun,
	tool nori.ExtensionTool,
	callID string,
	step int,
	args json.RawMessage,
) (nori.PermissionCheckResult, error) {
	if r.cfg.Surface.PermissionEvaluator != nil {
		res, err := r.cfg.Surface.PermissionEvaluator.Evaluate(ctx, nori.PermissionCheckRequest{
			Scope:       scope,
			Task:        tr,
			Tool:        tool,
			ToolName:    tool.Spec.Name,
			CallID:      callID,
			Step:        step,
			EffectClass: tool.EffectClass,
			Arguments:   cloneRawJSON(args),
			Tainted:     tr.Tainted,
		})
		if err != nil {
			return nori.PermissionCheckResult{}, err
		}
		if res.Decision != "" {
			return res, nil
		}
	}
	var dec permissions.Decision
	var ruleID string
	var err error
	if r.cfg.Permissions != nil {
		dec, ruleID, err = r.cfg.Permissions.EvaluateWithRule(ctx, scope, tool)
	} else if tool.NeedsApproval {
		dec = permissions.DecisionAsk
	} else {
		dec = permissions.DecisionAllow
	}
	if err != nil {
		return nori.PermissionCheckResult{}, err
	}
	switch dec {
	case permissions.DecisionDeny:
		return nori.PermissionCheckResult{Decision: nori.PermissionDeny, RuleID: ruleID}, nil
	case permissions.DecisionAsk:
		return nori.PermissionCheckResult{Decision: nori.PermissionAsk, RuleID: ruleID}, nil
	default:
		return nori.PermissionCheckResult{Decision: nori.PermissionAllow, RuleID: ruleID}, nil
	}
}

func (r *Runner) evaluatePermission(ctx context.Context, scope nori.Scope, tool nori.ExtensionTool) (permissions.Decision, error) {
	if r.cfg.Permissions != nil {
		return r.cfg.Permissions.Evaluate(ctx, scope, tool)
	}
	if tool.NeedsApproval {
		return permissions.DecisionAsk, nil
	}
	return permissions.DecisionAllow, nil
}

func (r *Runner) enqueueTaskOutboxTx(
	ctx context.Context,
	tx store.Tx,
	tr nori.TaskRun,
	kind string,
	eventID string,
	payload any,
	now time.Time,
) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
		ID:             eventID,
		NamespaceID:    tr.NamespaceID,
		AgentID:        tr.AgentID,
		ConversationID: tr.Origin.ConversationID,
		Kind:           kind,
		Payload:        raw,
		AvailableAt:    now,
		CreatedAt:      now,
	}); err != nil {
		return err
	}
	if len(r.cfg.Surface.TurnObservers) > 0 {
		return tx.ScheduleWake(ctx, outboxLaneKey, now, now, kind)
	}
	return nil
}

func prefixedOutboxID(prefix, id string) string {
	candidate := prefix + id
	if len(candidate) <= nori.MaxIDLength && nori.ValidID(candidate) {
		return candidate
	}
	sum := sha256.Sum256([]byte(candidate))
	return prefix + hex.EncodeToString(sum[:16])
}

func parseQuestionOptions(rawOptions json.RawMessage, explicitItems []nori.TaskQuestionOption) ([]string, []nori.TaskQuestionOption) {
	var strs []string
	var items []nori.TaskQuestionOption
	if len(explicitItems) > 0 {
		items = append(items, explicitItems...)
	}
	trimmed := bytes.TrimSpace(rawOptions)
	if len(trimmed) > 0 && string(trimmed) != "null" {
		var strList []string
		if err := json.Unmarshal(trimmed, &strList); err == nil {
			strs = strList
		} else {
			var objList []nori.TaskQuestionOption
			if err := json.Unmarshal(trimmed, &objList); err == nil {
				items = append(items, objList...)
			}
		}
	}
	return normalizeOptionLists(strs, items)
}

func normalizeOptionLists(strs []string, items []nori.TaskQuestionOption) ([]string, []nori.TaskQuestionOption) {
	var cleanItems []nori.TaskQuestionOption
	seenID := make(map[string]bool)
	for i, it := range items {
		label := strings.TrimSpace(it.Label)
		id := strings.TrimSpace(it.ID)
		if label == "" && id == "" {
			continue
		}
		if label == "" {
			label = id
		}
		if id == "" {
			id = fmt.Sprintf("opt_%d", i+1)
		}
		if seenID[id] {
			continue
		}
		seenID[id] = true
		cleanItems = append(cleanItems, nori.TaskQuestionOption{
			ID:          id,
			Label:       label,
			Description: strings.TrimSpace(it.Description),
		})
	}

	var cleanStrs []string
	for _, s := range strs {
		if t := strings.TrimSpace(s); t != "" {
			cleanStrs = append(cleanStrs, t)
		}
	}

	if len(cleanItems) == 0 && len(cleanStrs) > 0 {
		cleanItems = make([]nori.TaskQuestionOption, len(cleanStrs))
		for i, label := range cleanStrs {
			cleanItems[i] = nori.TaskQuestionOption{
				ID:    fmt.Sprintf("opt_%d", i+1),
				Label: label,
			}
		}
	} else if len(cleanStrs) == 0 && len(cleanItems) > 0 {
		cleanStrs = make([]string, len(cleanItems))
		for i, it := range cleanItems {
			cleanStrs[i] = it.Label
		}
	}
	return cleanStrs, cleanItems
}

func mergeEditedArguments(original, edited json.RawMessage) json.RawMessage {
	origTrim := bytes.TrimSpace(original)
	editTrim := bytes.TrimSpace(edited)
	if len(editTrim) == 0 || !json.Valid(editTrim) {
		return cloneRawJSON(origTrim)
	}
	var origObj map[string]json.RawMessage
	var editObj map[string]json.RawMessage
	if len(origTrim) > 0 && json.Unmarshal(origTrim, &origObj) == nil && json.Unmarshal(editTrim, &editObj) == nil && origObj != nil && editObj != nil {
		for k, v := range editObj {
			origObj[k] = v
		}
		merged, err := json.Marshal(origObj)
		if err == nil {
			return merged
		}
	}
	return cloneRawJSON(editTrim)
}

func formatAnswerHistoryText(cmd nori.TaskCommand) string {
	text := strings.TrimSpace(cmd.Text)
	if len(cmd.OptionIDs) == 0 {
		if text != "" {
			return text
		}
		return strings.TrimSpace(cmd.Decision)
	}
	joined := strings.Join(cmd.OptionIDs, ", ")
	if text == "" || text == joined {
		return joined
	}
	return fmt.Sprintf("%s (selected: %s)", text, joined)
}

func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(trimmed))
	copy(out, trimmed)
	return out
}

func buildTaskScope(tr nori.TaskRun) nori.Scope {
	aud := tr.Origin.Audience
	if aud == "" {
		aud = nori.AudiencePrivate
	}
	return nori.Scope{
		NamespaceID:    tr.NamespaceID,
		AgentID:        tr.AgentID,
		ConversationID: tr.Origin.ConversationID,
		ActorID:        tr.Origin.ActorID,
		ActorName:      tr.Origin.ActorName,
		Audience:       aud,
	}
}

func collectAndResolveHolds(tr *nori.TaskRun) []nori.TaskHold {
	var unresolved []nori.TaskHold
	for i := range tr.Holds {
		if !tr.Holds[i].Resolved {
			unresolved = append(unresolved, tr.Holds[i])
			tr.Holds[i].Resolved = true
		}
	}
	return unresolved
}

var (
	untrustedCloseTagRe = regexp.MustCompile(`(?i)</?untrusted_proactive_data\b[^>]*>`)

	approvalNegationTokens = map[string]bool{
		"no":        true,
		"not":       true,
		"don't":     true,
		"dont":      true,
		"never":     true,
		"deny":      true,
		"denied":    true,
		"reject":    true,
		"rejected":  true,
		"decline":   true,
		"declined":  true,
		"cancel":    true,
		"cancelled": true,
		"canceled":  true,
		"stop":      true,
		"nope":      true,
		"wait":      true,
		"false":     true,
		"n":         true,
	}

	approvalAffirmativePhrases = []string{
		"go ahead",
		"approved",
		"approve",
		"confirmed",
		"confirm",
		"continue",
		"proceed",
		"allowed",
		"allow",
		"signed_in",
		"signed in",
		"resolved",
		"selected",
		"retry",
		"okay",
		"true",
		"yes",
		"ok",
		"y",
	}
)

func sanitizeUntrustedTagText(s string) string {
	return untrustedCloseTagRe.ReplaceAllString(s, "")
}

func (r *Runner) startLeaseHeartbeat(ctx context.Context, scope nori.Scope, laneKey, leaseToken string) func() {
	interval := r.cfg.LeaseTTL / 3
	if interval <= 0 {
		return func() {}
	}
	hbCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_ = r.cfg.Store.WithTx(hbCtx, scope, func(tx store.Tx) error {
					_, err := tx.RenewLease(hbCtx, laneKey, leaseToken, r.now(), r.cfg.LeaseTTL)
					return err
				})
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			wg.Wait()
		})
	}
}

func isApprovalGranted(answer string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(answer))
	if trimmed == "" || strings.Contains(trimmed, "?") {
		return false
	}

	// Tokenize preserving apostrophes so contractions like "don't" match intact.
	tokens := strings.FieldsFunc(trimmed, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		if approvalNegationTokens[tok] {
			return false
		}
	}

	normalized := strings.Join(tokens, " ")
	for _, phrase := range approvalAffirmativePhrases {
		if normalized == phrase || strings.HasPrefix(normalized, phrase+" ") {
			return true
		}
	}
	return false
}

func formatToolRecordMessage(callID, toolName string, rec nori.ToolCallRecord) nori.ChatMessage {
	payload := map[string]any{
		"operation_id": rec.IdempotencyKey,
		"status":       rec.Status,
	}
	if len(rec.Result) > 0 {
		payload["result"] = rec.Result
	}
	if rec.Error != "" {
		payload["error"] = rec.Error
	}
	return nori.ChatMessage{
		Role:       nori.RoleTool,
		ToolCallID: callID,
		Name:       toolName,
		Content:    marshalJSON(payload),
	}
}

func putRecordJSONTx(ctx context.Context, tx store.Tx, ns, agent, kind, key, actorID string, val any, now time.Time) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	_, err = tx.PutRecord(ctx, store.Record{
		NamespaceID:   ns,
		AgentID:       agent,
		Kind:          kind,
		Key:           key,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: actorID,
		Payload:       raw,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, store.PutRecordOpts{CreateOnly: true})
	return err
}

func marshalJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return `{}`
	}
	return string(raw)
}

func collectTaskToolPartsTx(ctx context.Context, tx store.Tx, taskID string) ([]json.RawMessage, error) {
	recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindToolCall})
	if err != nil {
		return nil, err
	}
	var calls []nori.ToolCallRecord
	for _, rec := range recs {
		var tc nori.ToolCallRecord
		if uErr := json.Unmarshal(rec.Payload, &tc); uErr != nil {
			continue
		}
		if tc.TaskID == taskID && tc.Status == nori.ToolCallSucceeded && len(tc.Parts) > 0 {
			calls = append(calls, tc)
		}
	}
	if len(calls) == 0 {
		return nil, nil
	}
	sort.Slice(calls, func(i, j int) bool {
		if calls[i].Step != calls[j].Step {
			return calls[i].Step < calls[j].Step
		}
		if !calls[i].CreatedAt.Equal(calls[j].CreatedAt) {
			return calls[i].CreatedAt.Before(calls[j].CreatedAt)
		}
		if calls[i].CallID != calls[j].CallID {
			return calls[i].CallID < calls[j].CallID
		}
		return calls[i].IdempotencyKey < calls[j].IdempotencyKey
	})
	var out []json.RawMessage
	for _, tc := range calls {
		out = appendValidParts(out, tc.Parts)
	}
	return out, nil
}

func cloneParts(in []json.RawMessage) []json.RawMessage {
	return appendValidParts(nil, in)
}

func appendValidParts(dst []json.RawMessage, parts []json.RawMessage) []json.RawMessage {
	for _, p := range parts {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			continue
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, trimmed); err == nil {
			cp := make(json.RawMessage, buf.Len())
			copy(cp, buf.Bytes())
			dst = append(dst, cp)
			continue
		}
		cp := make(json.RawMessage, len(trimmed))
		copy(cp, trimmed)
		dst = append(dst, cp)
	}
	return dst
}
