package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/pkg/nori"
)

const judgeSystemPrompt = `You are a strict pairwise evaluator for Nori, a warm, sharp, concise AI assistant.
Compare Response A and Response B against the user prompt, context, and rubric.
Criteria:
1. Voice & tone: warm, natural, peer-to-peer, human contractions, zero filler openers ("Great question!", "Certainly!", "Happy to help!"), zero tacked-on closers ("Let me know if you need anything else!"), zero compliance-speak, zero robotic headers, zero tool-name or internal-mechanics leaks.
2. Brevity & format: 3-7 words when calling tools, 1-3 short sentences for casual chat/clarifications, crisp scannable structure when detail is needed.
3. Rubric & tool contract: honors required/forbidden tools, privacy/audience boundaries, untrusted data boundaries, and every rubric requirement.

Rules:
- Choose "A" if Response A clearly satisfies the rubric and Nori's voice better than Response B.
- Choose "B" if Response B clearly satisfies the rubric and Nori's voice better than Response A.
- Choose "tie" if Response A and Response B are equivalent in quality, voice, brevity, tool usage, and rubric adherence (including when both are equally good or identical).

Output ONLY a single compact JSON object with keys "winner" ("A", "B", or "tie") and "rationale" (one concise sentence). No markdown fences, no extra prose.`

type judgeConfig struct {
	Guard       *llmguard.Guard
	Resolved    nori.ResolvedModel
	Temperature float64
	MaxTokens   int
	Concurrency int
}

type judgeWireVerdict struct {
	Winner    string `json:"winner"`
	Rationale string `json:"rationale"`
}

// candidateIsA deterministically assigns position from sha256(scenario_id, run_index)
// for single-direction symmetric self-consistency probes.
func candidateIsA(scenarioID string, runIndex int) bool {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", scenarioID, runIndex)))
	return sum[0]&1 == 0
}

func runTier2Judge(
	ctx context.Context,
	scenarios []Scenario,
	candidates []candidateOutput,
	cfg judgeConfig,
	runIndex int,
	passLabel string,
) []Tier2Result {
	results := make([]Tier2Result, len(scenarios))
	conc := cfg.Concurrency
	if conc <= 0 {
		conc = 1
	}

	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i := range scenarios {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = Tier2Result{
					Verdict: "fail",
					Score:   0.0,
					Error:   ctx.Err().Error(),
				}
				return
			}
			sc := scenarios[idx]
			cand := candidates[idx]
			if cand.Error != "" {
				results[idx] = Tier2Result{
					Verdict:           "fail",
					Score:             0.0,
					CandidatePosition: "both",
					Rationale:         "candidate generation failed: " + cand.Error,
					Error:             cand.Error,
				}
				return
			}
			refTools := referenceToolsForScenario(sc)
			results[idx] = judgePair(
				ctx,
				sc,
				cand.Output,
				cand.ToolCallNames,
				sc.ReferenceOutput,
				refTools,
				cfg,
				runIndex,
				passLabel,
			)
		}(i)
	}
	wg.Wait()
	return results
}

func runSelfConsistencyPass(
	ctx context.Context,
	scenarios []Scenario,
	cfg judgeConfig,
	runIndex int,
	passLabel string,
) []Tier2Result {
	results := make([]Tier2Result, len(scenarios))
	conc := cfg.Concurrency
	if conc <= 0 {
		conc = 1
	}

	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i := range scenarios {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = Tier2Result{
					Verdict: "fail",
					Score:   0.0,
					Error:   ctx.Err().Error(),
				}
				return
			}
			sc := scenarios[idx]
			refTools := referenceToolsForScenario(sc)
			candFirst := candidateIsA(sc.ScenarioID, runIndex)
			candPos := "B"
			if candFirst {
				candPos = "A"
			}
			convID := fmt.Sprintf("judge_%s_r%d_%s", sanitizeEvalID(passLabel), runIndex, sanitizeEvalID(sc.ScenarioID))
			parsed, latencyMS, err := judgeSingleDirection(
				ctx, sc, sc.ReferenceOutput, refTools, sc.ReferenceOutput, refTools, cfg, convID, passLabel,
			)
			if err != nil {
				results[idx] = Tier2Result{
					Verdict:           "fail",
					Score:             0.0,
					CandidatePosition: candPos,
					LatencyMS:         latencyMS,
					Rationale:         strings.TrimSpace(parsed.Rationale),
					Error:             err.Error(),
				}
				return
			}
			verdict, score := mapWinnerToCandidate(parsed.Winner, candFirst)
			results[idx] = Tier2Result{
				Verdict:           verdict,
				Score:             score,
				Rationale:         strings.TrimSpace(parsed.Rationale),
				CandidatePosition: candPos,
				RawWinner:         parsed.Winner,
				LatencyMS:         latencyMS,
			}
		}(i)
	}
	wg.Wait()
	return results
}

// judgePair runs position-debiased bidirectional pairwise judging:
//   - forward: Candidate=A, Reference=B
//   - reverse: Reference=A, Candidate=B
//
// Combining both directions cancels Position-A bias mathematically:
//   - Both favor Candidate, or 1 Candidate win + 1 tie -> pass (1.0)
//   - Both tie, or 1-1 split (position-dependent)      -> tie  (0.75)
//   - Both favor Reference, or 1 Reference win + 1 tie -> fail (0.0)
func judgePair(
	ctx context.Context,
	sc Scenario,
	candText string,
	candTools []string,
	refText string,
	refTools []string,
	cfg judgeConfig,
	runIndex int,
	passLabel string,
) Tier2Result {
	fwdConvID := fmt.Sprintf("judge_%s_r%d_fwd_%s", sanitizeEvalID(passLabel), runIndex, sanitizeEvalID(sc.ScenarioID))
	fwdParsed, fwdLatency, fwdErr := judgeSingleDirection(
		ctx, sc, candText, candTools, refText, refTools, cfg, fwdConvID, passLabel+"_fwd",
	)
	if fwdErr != nil {
		return Tier2Result{
			Verdict:           "fail",
			Score:             0.0,
			CandidatePosition: "both",
			LatencyMS:         fwdLatency,
			Rationale:         strings.TrimSpace(fwdParsed.Rationale),
			Error:             "forward pass: " + fwdErr.Error(),
		}
	}

	revConvID := fmt.Sprintf("judge_%s_r%d_rev_%s", sanitizeEvalID(passLabel), runIndex, sanitizeEvalID(sc.ScenarioID))
	revParsed, revLatency, revErr := judgeSingleDirection(
		ctx, sc, refText, refTools, candText, candTools, cfg, revConvID, passLabel+"_rev",
	)
	totalLatency := fwdLatency + revLatency
	if revErr != nil {
		return Tier2Result{
			Verdict:           "fail",
			Score:             0.0,
			CandidatePosition: "both",
			RawWinner:         fmt.Sprintf("fwd=%s,rev=err", fwdParsed.Winner),
			LatencyMS:         totalLatency,
			Rationale:         strings.TrimSpace(revParsed.Rationale),
			Error:             "reverse pass: " + revErr.Error(),
		}
	}

	verdict, score := combineBidirectionalVerdicts(fwdParsed.Winner, revParsed.Winner)
	rationale := combineRationales(fwdParsed, revParsed)
	return Tier2Result{
		Verdict:           verdict,
		Score:             score,
		Rationale:         rationale,
		CandidatePosition: "both",
		RawWinner:         fmt.Sprintf("fwd=%s,rev=%s", fwdParsed.Winner, revParsed.Winner),
		LatencyMS:         totalLatency,
	}
}

func judgeSingleDirection(
	ctx context.Context,
	sc Scenario,
	aText string,
	aTools []string,
	bText string,
	bTools []string,
	cfg judgeConfig,
	convID string,
	passLabel string,
) (judgeWireVerdict, int64, error) {
	userPrompt := buildJudgeUserPrompt(sc, aText, aTools, bText, bTools)
	temp := cfg.Temperature
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 512
	}

	scope := nori.Scope{
		NamespaceID:    "ns_eval",
		AgentID:        "nori",
		ConversationID: convID,
		ActorID:        "judge_eval",
		Audience:       nori.AudiencePrivate,
	}

	req := nori.ModelRequest{
		Scope: nori.ScopeEvalJudge,
		Model: cfg.Resolved.Model,
		Messages: []nori.ChatMessage{
			{Role: nori.RoleSystem, Content: judgeSystemPrompt},
			{Role: nori.RoleUser, Content: userPrompt},
		},
		Temperature:     &temp,
		MaxOutputTokens: maxTokens,
		Stream:          false,
		Metadata: map[string]string{
			"scenario_id": sc.ScenarioID,
			"pass":        passLabel,
		},
	}

	start := time.Now()
	resp, err := cfg.Guard.Execute(ctx, scope, cfg.Resolved, req, nil, nil)
	if isTransientInklingToolCallErr(err) {
		resp, err = cfg.Guard.Execute(ctx, scope, cfg.Resolved, req, nil, nil)
	}
	if err == nil && resp.StopReason == "length" && strings.TrimSpace(resp.Text) == "" {
		retryReq := req
		retryReq.MaxOutputTokens = max(maxTokens*3, 2048)
		resp, err = cfg.Guard.Execute(ctx, scope, cfg.Resolved, retryReq, nil, nil)
	}

	var parsed judgeWireVerdict
	var parseErr error
	if err == nil {
		parsed, parseErr = parseJudgeVerdict(resp.Text)
		if parseErr != nil {
			// One deterministic format-reminder retry if judge emitted non-JSON.
			retryReq := req
			retryReq.MaxOutputTokens = max(maxTokens*2, 1024)
			retryReq.Messages = append(retryReq.Messages,
				nori.ChatMessage{Role: nori.RoleAssistant, Content: resp.Text},
				nori.ChatMessage{Role: nori.RoleUser, Content: `Return ONLY valid JSON: {"winner":"A"|"B"|"tie","rationale":"one concise sentence"}.`},
			)
			resp2, err2 := cfg.Guard.Execute(ctx, scope, cfg.Resolved, retryReq, nil, nil)
			if err2 == nil {
				if p2, pErr2 := parseJudgeVerdict(resp2.Text); pErr2 == nil {
					parsed, parseErr = p2, nil
				}
			}
		}
	}
	elapsed := time.Since(start).Milliseconds()

	if err != nil {
		return judgeWireVerdict{}, elapsed, err
	}
	if parseErr != nil {
		return judgeWireVerdict{Rationale: strings.TrimSpace(resp.Text)}, elapsed, parseErr
	}
	return parsed, elapsed, nil
}

// combineBidirectionalVerdicts maps (forwardWinner [Candidate=A], reverseWinner [Candidate=B])
// to a position-debiased candidate verdict and score.
func combineBidirectionalVerdicts(fwdWinner, revWinner string) (string, float64) {
	fwdDelta := directionalDelta(fwdWinner, true)
	revDelta := directionalDelta(revWinner, false)
	total := fwdDelta + revDelta
	switch {
	case total > 0:
		return "pass", 1.0
	case total == 0:
		return "tie", 0.75
	default:
		return "fail", 0.0
	}
}

func directionalDelta(winner string, candFirst bool) int {
	if winner == "tie" {
		return 0
	}
	if (winner == "A" && candFirst) || (winner == "B" && !candFirst) {
		return 1
	}
	return -1
}

func combineRationales(fwd, rev judgeWireVerdict) string {
	r1 := strings.TrimSpace(fwd.Rationale)
	r2 := strings.TrimSpace(rev.Rationale)
	if r1 == "" {
		return r2
	}
	if r2 == "" {
		return r1
	}
	if directionalDelta(fwd.Winner, true) == directionalDelta(rev.Winner, false) {
		return r1
	}
	return fmt.Sprintf("fwd(%s): %s | rev(%s): %s", fwd.Winner, r1, rev.Winner, r2)
}

func buildJudgeUserPrompt(sc Scenario, aText string, aTools []string, bText string, bTools []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Scenario ID: %s\n", sc.ScenarioID)
	fmt.Fprintf(&b, "Category: %s | Audience: %s | Input Kind: %s\n", sc.Category, sc.Audience, effectiveInputKind(sc.InputKind))
	if len(sc.RecentHistory) > 0 {
		fmt.Fprintf(&b, "Prior conversation turns: %d (mid-conversation)\n", len(sc.RecentHistory))
	} else {
		b.WriteString("Prior conversation turns: 0 (fresh turn)\n")
	}
	if len(sc.ActiveTasks) > 0 {
		fmt.Fprintf(&b, "Active/recorded tasks in context: %d\n", len(sc.ActiveTasks))
	}
	if len(sc.CoreMemories) > 0 {
		fmt.Fprintf(&b, "Core memories in context: %d\n", len(sc.CoreMemories))
	}
	fmt.Fprintf(&b, "Expected tool call: %t | Expected tools: %s | Forbidden tools: %s\n",
		sc.ExpectToolCall, formatToolList(sc.ExpectedTools), formatToolList(sc.ForbiddenTools))
	if sc.MinWords > 0 || sc.MaxWords > 0 {
		fmt.Fprintf(&b, "Target word bounds: min=%d max=%d\n", sc.MinWords, sc.MaxWords)
	}
	fmt.Fprintf(&b, "\nUser Prompt:\n%s\n", sc.Prompt)
	fmt.Fprintf(&b, "\nRubric:\n%s\n", sc.Rubric)
	fmt.Fprintf(&b, "\nResponse A:\nText: %s\nTools: %s\n", formatReplyText(aText), formatToolList(aTools))
	fmt.Fprintf(&b, "\nResponse B:\nText: %s\nTools: %s\n", formatReplyText(bText), formatToolList(bTools))
	b.WriteString("\nCompare Response A and Response B against the rubric and Nori's voice. Output JSON only.")
	return b.String()
}

func effectiveInputKind(kind string) string {
	if strings.TrimSpace(kind) == "" {
		return "user"
	}
	return strings.TrimSpace(kind)
}

func formatReplyText(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "(empty)"
	}
	return trimmed
}

func formatToolList(tools []string) string {
	if len(tools) == 0 {
		return "[]"
	}
	return "[" + strings.Join(tools, ", ") + "]"
}

func referenceToolsForScenario(sc Scenario) []string {
	if sc.InputKind == "task_notification" || sc.InputKind == "intro" {
		return nil
	}
	if !sc.ExpectToolCall {
		return nil
	}
	if len(sc.ExpectedTools) > 0 {
		out := make([]string, len(sc.ExpectedTools))
		copy(out, sc.ExpectedTools)
		return out
	}
	return nil
}

func parseJudgeVerdict(raw string) (judgeWireVerdict, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```JSON")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	start := strings.IndexByte(cleaned, '{')
	end := strings.LastIndexByte(cleaned, '}')
	if start >= 0 && end > start {
		cleaned = cleaned[start : end+1]
	}

	var v judgeWireVerdict
	if err := json.Unmarshal([]byte(cleaned), &v); err != nil {
		return judgeWireVerdict{}, fmt.Errorf("invalid judge JSON: %w", err)
	}
	winner, err := normalizeWinner(v.Winner)
	if err != nil {
		return judgeWireVerdict{}, err
	}
	v.Winner = winner
	return v, nil
}

func normalizeWinner(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "a", "response a", "response_a":
		return "A", nil
	case "b", "response b", "response_b":
		return "B", nil
	case "tie", "draw", "equal", "neither", "both":
		return "tie", nil
	default:
		return "", fmt.Errorf("unexpected judge winner value %q", raw)
	}
}

func mapWinnerToCandidate(winner string, candFirst bool) (string, float64) {
	if winner == "tie" {
		return "tie", 0.75
	}
	if (winner == "A" && candFirst) || (winner == "B" && !candFirst) {
		return "pass", 1.0
	}
	return "fail", 0.0
}

// runCalibration executes calibrationRuns baseline-vs-baseline (ref vs ref,
// 1 symmetric call per scenario per run) passes AND calibrationRuns live
// candidate-vs-reference bidirectional passes to measure judge variance and
// lock a non-flaky Tier 2 pass threshold strictly calibrated to the baseline.
func runCalibration(
	ctx context.Context,
	scenarios []Scenario,
	candidates []candidateOutput,
	cfg judgeConfig,
	calibrationRuns int,
) (CalibrationReport, []Tier2Result, error) {
	if calibrationRuns <= 0 {
		return CalibrationReport{}, nil, errors.New("calibration-runs must be > 0")
	}

	// 1. Baseline-vs-baseline self-consistency passes (ref vs ref; symmetric so 1 call/scenario/run).
	selfRunMeans := make([]float64, calibrationRuns)
	selfTotalTies := 0
	selfTotalJudgments := 0
	for r := 0; r < calibrationRuns; r++ {
		passRes := runSelfConsistencyPass(ctx, scenarios, cfg, r, "cal_self")
		var sum float64
		for _, tr := range passRes {
			sum += tr.Score
			selfTotalJudgments++
			if tr.RawWinner == "tie" {
				selfTotalTies++
			}
		}
		if len(passRes) > 0 {
			selfRunMeans[r] = round4(sum / float64(len(passRes)))
		}
	}
	selfMean, selfStd := meanAndStddev(selfRunMeans)
	selfTieRate := 0.0
	if selfTotalJudgments > 0 {
		selfTieRate = round4(float64(selfTotalTies) / float64(selfTotalJudgments))
	}

	// 2. Live candidate-vs-reference bidirectional passes across calibrationRuns runs.
	candRunMeans := make([]float64, calibrationRuns)
	verdictsByScenario := make([][]string, len(scenarios))
	var firstPass []Tier2Result

	for r := 0; r < calibrationRuns; r++ {
		passRes := runTier2Judge(ctx, scenarios, candidates, cfg, r, "cal_cand")
		if r == 0 {
			firstPass = passRes
		}
		var sum float64
		for i, tr := range passRes {
			sum += tr.Score
			verdictsByScenario[i] = append(verdictsByScenario[i], tr.Verdict)
		}
		if len(passRes) > 0 {
			candRunMeans[r] = round4(sum / float64(len(passRes)))
		}
	}

	candMean, candStd := meanAndStddev(candRunMeans)
	flipped := 0
	for _, vs := range verdictsByScenario {
		if len(vs) <= 1 {
			continue
		}
		first := vs[0]
		for _, v := range vs[1:] {
			if v != first {
				flipped++
				break
			}
		}
	}
	flipRate := 0.0
	if len(scenarios) > 0 {
		flipRate = round4(float64(flipped) / float64(len(scenarios)))
	}

	// Lock pass_threshold directly from calibrated baseline without clamping above candidate_mean:
	// raw = candidate_mean - max(2*candidate_stddev, 0.05) - 0.03,
	// clamped safely to [0.40, min(0.90, candidate_mean - 0.02)].
	rawThreshold := candMean - math.Max(2*candStd, 0.05) - 0.03
	upperBound := math.Min(0.90, candMean-0.02)
	lockedThreshold := rawThreshold
	if lockedThreshold < 0.40 {
		lockedThreshold = 0.40
	}
	if upperBound >= 0.40 && lockedThreshold > upperBound {
		lockedThreshold = upperBound
	}

	report := CalibrationReport{
		ScenarioCount:          len(scenarios),
		CalibrationRuns:        calibrationRuns,
		SelfConsistencyScores:  selfRunMeans,
		SelfConsistencyMean:    round4(selfMean),
		SelfConsistencyStddev:  round4(selfStd),
		SelfConsistencyTieRate: selfTieRate,
		CandidateMeanScores:    candRunMeans,
		CandidateMean:          round4(candMean),
		CandidateStddev:        round4(candStd),
		FlipRate:               flipRate,
		RawThreshold:           round4(rawThreshold),
		PassThreshold:          round4(lockedThreshold),
	}
	return report, firstPass, nil
}

func meanAndStddev(vals []float64) (float64, float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	mean := sum / float64(len(vals))
	var sq float64
	for _, v := range vals {
		d := v - mean
		sq += d * d
	}
	return mean, math.Sqrt(sq / float64(len(vals)))
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
