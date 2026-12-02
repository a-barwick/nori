package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/pkg/nori"
)

const (
	defaultModelURL       = "http://127.0.0.1:11434/v1"
	defaultCandidateModel = "inkling-2-mini:latest"
	defaultTier2Threshold = 0.70
)

type cliOptions struct {
	datasetPath     string
	rulesPath       string
	lintScript      string
	calibrationFile string
	outDir          string
	modelURL        string
	judgeModelURL   string
	candidateModel  string
	judgeModel      string
	apiKey          string
	reasoningEffort string
	datasetName     string
	concurrency     int
	temperature     float64
	maxTokens       int
	judgeMaxTokens  int
	limit           int
	calibrate       bool
	calibrationRuns int
	skipJudge       bool
	allowFail       bool
	allowCloud      bool
	arizeExportPath string
	syncArize       bool
}

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "nori-eval: %v\n", err)
		os.Exit(1)
	}
}

func parseFlags(args []string) (cliOptions, error) {
	fs := flag.NewFlagSet("nori-eval", flag.ContinueOnError)

	defaultURL := strings.TrimSpace(os.Getenv("NORI_LOCAL_MODEL_URL"))
	if defaultURL == "" {
		defaultURL = defaultModelURL
	}

	var opts cliOptions
	fs.StringVar(&opts.datasetPath, "dataset", "evals/personality/dataset.json", "Path to personality eval dataset JSON")
	fs.StringVar(&opts.rulesPath, "rules", "evals/personality/voice_rules.json", "Path to Tier 1 voice rules JSON")
	fs.StringVar(&opts.lintScript, "lint-script", "evals/personality/voice_lint.py", "Path to shared Tier 1 Python lint script")
	fs.StringVar(&opts.calibrationFile, "calibration-file", "evals/personality/calibration.json", "Path to judge variance calibration JSON")
	fs.StringVar(&opts.outDir, "out-dir", "evals/runs", "Directory for local audit run JSON files")
	fs.StringVar(&opts.modelURL, "model-url", defaultURL, "OpenAI-compatible model endpoint URL (loopback required unless --allow-cloud)")
	fs.StringVar(&opts.judgeModelURL, "judge-model-url", "", "Optional separate endpoint URL for Tier 2 judge (defaults to --model-url)")
	fs.StringVar(&opts.candidateModel, "candidate-model", defaultCandidateModel, "Candidate model identifier")
	fs.StringVar(&opts.judgeModel, "judge-model", "", "Tier 2 judge model identifier (defaults to --candidate-model)")
	fs.StringVar(&opts.apiKey, "api-key", "", "Optional API key when --allow-cloud is set (defaults to OPENAI_API_KEY)")
	fs.StringVar(&opts.reasoningEffort, "reasoning-effort", "low", "Reasoning effort injected for local loopback Inkling requests (low|none|medium|high|off)")
	fs.StringVar(&opts.datasetName, "dataset-name", "nori-personality-core", "Arize dataset name for --arize-export / --sync-arize")
	fs.IntVar(&opts.concurrency, "concurrency", 1, "Maximum concurrent model calls (default 1 for single-slot Inkling Mini 2)")
	fs.Float64Var(&opts.temperature, "temperature", 0, "Sampling temperature for candidate and judge calls")
	fs.IntVar(&opts.maxTokens, "max-tokens", 512, "Max output tokens for candidate calls (and judge calls unless --judge-max-tokens is set)")
	fs.IntVar(&opts.judgeMaxTokens, "judge-max-tokens", 0, "Max output tokens for Tier 2 judge calls (defaults to --max-tokens)")
	fs.IntVar(&opts.limit, "limit", 0, "Maximum number of scenarios to run (0 = all)")
	fs.BoolVar(&opts.calibrate, "calibrate", false, "Run baseline-vs-baseline and candidate-vs-reference judge passes to write --calibration-file")
	fs.IntVar(&opts.calibrationRuns, "calibration-runs", 3, "Number of judge passes in --calibrate mode")
	fs.BoolVar(&opts.skipJudge, "skip-judge", false, "Skip Tier 2 pairwise judge (Tier 1 lint only)")
	fs.BoolVar(&opts.allowFail, "allow-fail", false, "Write run JSON and exit 0 even when violations or threshold checks fail")
	fs.BoolVar(&opts.allowCloud, "allow-cloud", false, "Explicitly permit non-loopback cloud model URLs")
	fs.StringVar(&opts.arizeExportPath, "arize-export", "", "Optional path to write Arize-ready JSON export (zero OTLP spans)")
	fs.BoolVar(&opts.syncArize, "sync-arize", false, "Sync dataset, experiment rows, and annotations via ax CLI")

	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}
	if opts.judgeModel == "" {
		opts.judgeModel = opts.candidateModel
	}
	if opts.judgeModelURL == "" {
		opts.judgeModelURL = opts.modelURL
	}
	if opts.judgeMaxTokens <= 0 {
		opts.judgeMaxTokens = opts.maxTokens
	}
	if opts.apiKey == "" && opts.allowCloud {
		opts.apiKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	}
	if opts.concurrency <= 0 {
		return cliOptions{}, errors.New("--concurrency must be >= 1")
	}
	if opts.limit < 0 {
		return cliOptions{}, errors.New("--limit must be >= 0")
	}
	if opts.calibrate && opts.skipJudge {
		return cliOptions{}, errors.New("--calibrate and --skip-judge cannot both be set")
	}
	if opts.calibrate && opts.calibrationRuns <= 0 {
		return cliOptions{}, errors.New("--calibration-runs must be >= 1")
	}
	return opts, nil
}

func run(ctx context.Context, args []string) error {
	opts, err := parseFlags(args)
	if err != nil {
		return err
	}

	startedAt := time.Now().UTC()

	// Validate model endpoints upfront before loading or running anything.
	candResolved, err := buildResolvedModel(opts.modelURL, opts.candidateModel, opts.apiKey, opts.reasoningEffort, opts.allowCloud)
	if err != nil {
		return fmt.Errorf("candidate model: %w", err)
	}
	var judgeResolved nori.ResolvedModel
	if !opts.skipJudge {
		judgeResolved, err = buildResolvedModel(opts.judgeModelURL, opts.judgeModel, opts.apiKey, opts.reasoningEffort, opts.allowCloud)
		if err != nil {
			return fmt.Errorf("judge model: %w", err)
		}
	}

	scenarios, err := loadDataset(opts.datasetPath, opts.limit)
	if err != nil {
		return err
	}

	// Guard every outbound model call (loopback or opt-in cloud) with zero OTLP spans.
	guard := llmguard.New(llmguard.Config{
		MaxTimeout:                    3 * time.Minute,
		LocalMaxTimeout:               5 * time.Minute,
		GlobalMaxPerMinute:            1200,
		GlobalMaxInFlight:             max(opts.concurrency, 4),
		LocalMaxInFlight:              opts.concurrency,
		DuplicateWindow:               5 * time.Minute,
		DuplicateMax:                  max(opts.calibrationRuns*8, 32),
		AbortBreakerThreshold:         5,
		ProviderErrorBreakerThreshold: 5,
		BreakerCooldown:               30 * time.Second,
	})

	fmt.Fprintf(os.Stderr, "nori-eval: running %d scenario(s) against %s (%s) at concurrency=%d temp=%.2f\n",
		len(scenarios), opts.candidateModel, opts.modelURL, opts.concurrency, opts.temperature)

	candidates := runCandidates(ctx, scenarios, candidateConfig{
		Guard:       guard,
		Resolved:    candResolved,
		Temperature: opts.temperature,
		MaxTokens:   opts.maxTokens,
		Concurrency: opts.concurrency,
	})

	tier1Results, err := runTier1Lint(ctx, opts.lintScript, opts.rulesPath, scenarios, candidates)
	if err != nil {
		return err
	}

	var (
		tier2Results   []Tier2Result
		tier2Threshold = loadCalibrationThreshold(opts.calibrationFile)
	)

	runID := startedAt.Format("20060102T150405Z")
	if opts.calibrate {
		fmt.Fprintf(os.Stderr, "nori-eval: calibrating Tier 2 judge (%s) over %d run(s)...\n", opts.judgeModel, opts.calibrationRuns)
		calReport, firstPass, err := runCalibration(ctx, scenarios, candidates, judgeConfig{
			Guard:       guard,
			Resolved:    judgeResolved,
			Temperature: opts.temperature,
			MaxTokens:   opts.judgeMaxTokens,
			Concurrency: opts.concurrency,
		}, opts.calibrationRuns)
		if err != nil {
			return fmt.Errorf("calibration failed: %w", err)
		}
		calReport.RunID = runID
		calReport.Timestamp = startedAt.Format(time.RFC3339)
		calReport.Dataset = opts.datasetPath
		calReport.CandidateModel = opts.candidateModel
		calReport.JudgeModel = opts.judgeModel
		calReport.Temperature = opts.temperature

		if err := writeJSONFile(opts.calibrationFile, calReport); err != nil {
			return fmt.Errorf("write calibration file: %w", err)
		}
		fmt.Fprintf(os.Stderr,
			"nori-eval: calibration saved to %s (self_mean=%.4f std=%.4f tie_rate=%.2f | cand_mean=%.4f std=%.4f flip_rate=%.2f | pass_threshold=%.4f)\n",
			opts.calibrationFile,
			calReport.SelfConsistencyMean, calReport.SelfConsistencyStddev, calReport.SelfConsistencyTieRate,
			calReport.CandidateMean, calReport.CandidateStddev, calReport.FlipRate,
			calReport.PassThreshold,
		)
		tier2Results = firstPass
		tier2Threshold = calReport.PassThreshold
	} else if !opts.skipJudge {
		fmt.Fprintf(os.Stderr, "nori-eval: judging %d scenario(s) with %s...\n", len(scenarios), opts.judgeModel)
		tier2Results = runTier2Judge(ctx, scenarios, candidates, judgeConfig{
			Guard:       guard,
			Resolved:    judgeResolved,
			Temperature: opts.temperature,
			MaxTokens:   opts.judgeMaxTokens,
			Concurrency: opts.concurrency,
		}, 0, "eval")
	}

	report := buildEvalReport(opts, runID, startedAt, scenarios, candidates, tier1Results, tier2Results, tier2Threshold)

	outPath := filepath.Join(opts.outDir, startedAt.Format("2006-01-02T15-04-05Z")+".json")
	if err := writeJSONFile(outPath, report); err != nil {
		return fmt.Errorf("write eval run report: %w", err)
	}

	if opts.arizeExportPath != "" || opts.syncArize {
		arizeBundle, err := buildArizeExport(opts.datasetName, scenarios, report)
		if err != nil {
			return err
		}
		if opts.arizeExportPath != "" {
			if err := writeJSONFile(opts.arizeExportPath, arizeBundle); err != nil {
				return fmt.Errorf("write Arize export: %w", err)
			}
			fmt.Fprintf(os.Stderr, "nori-eval: Arize export written to %s (%d rows, 0 OTLP spans)\n",
				opts.arizeExportPath, len(arizeBundle.ExperimentRuns))
		}
		if opts.syncArize {
			if err := syncToArize(ctx, arizeBundle); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "nori-eval: synced %d rows to Arize AX (%s / %s)\n",
				len(arizeBundle.ExperimentRuns), arizeBundle.DatasetName, arizeBundle.ExperimentName)
		}
	}

	printSummary(outPath, report)

	if !report.Passed && !opts.allowFail {
		return fmt.Errorf(
			"evaluation failed (tier1_violations=%d, tier2_mean=%.4f, tier2_threshold=%.4f, report=%s)",
			report.Tier1Violations, report.Tier2MeanScore, report.Tier2Threshold, outPath,
		)
	}
	return nil
}

func loadDataset(path string, limit int) ([]Scenario, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dataset %s: %w", path, err)
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(raw, &rawItems); err != nil {
		return nil, fmt.Errorf("decode dataset array %s: %w", path, err)
	}
	if len(rawItems) == 0 {
		return nil, fmt.Errorf("dataset %s is empty", path)
	}

	seen := make(map[string]struct{}, len(rawItems))
	scenarios := make([]Scenario, 0, len(rawItems))
	for i, item := range rawItems {
		var sc Scenario
		if err := json.Unmarshal(item, &sc); err != nil {
			return nil, fmt.Errorf("decode dataset scenario[%d]: %w", i, err)
		}
		if strings.TrimSpace(sc.ScenarioID) == "" {
			return nil, fmt.Errorf("dataset scenario[%d] missing scenario_id", i)
		}
		if _, dup := seen[sc.ScenarioID]; dup {
			return nil, fmt.Errorf("duplicate scenario_id %q in dataset", sc.ScenarioID)
		}
		seen[sc.ScenarioID] = struct{}{}
		sc.Raw = item
		scenarios = append(scenarios, sc)
	}

	if limit > 0 && limit < len(scenarios) {
		scenarios = scenarios[:limit]
	}
	return scenarios, nil
}

func loadCalibrationThreshold(path string) float64 {
	if strings.TrimSpace(path) == "" {
		return defaultTier2Threshold
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return defaultTier2Threshold
	}
	var cal CalibrationReport
	if err := json.Unmarshal(raw, &cal); err != nil {
		return defaultTier2Threshold
	}
	if cal.PassThreshold >= 0.40 && cal.PassThreshold <= 0.90 {
		return cal.PassThreshold
	}
	return defaultTier2Threshold
}

func buildEvalReport(
	opts cliOptions,
	runID string,
	startedAt time.Time,
	scenarios []Scenario,
	candidates []candidateOutput,
	tier1Results []Tier1Result,
	tier2Results []Tier2Result,
	tier2Threshold float64,
) EvalRunReport {
	results := make([]ScenarioResult, len(scenarios))
	var (
		tier1Violations int
		tier1Passes     int
		tier2ScoreSum   float64
		tier2Passes     int
		execErrors      int
	)

	for i, sc := range scenarios {
		cand := candidates[i]
		t1 := tier1Results[i]

		if cand.Error != "" {
			execErrors++
		}
		tier1Violations += t1.ViolationCount
		if t1.OverallPass {
			tier1Passes++
		}

		toolCalls := cand.ToolCalls
		if toolCalls == nil {
			toolCalls = []ToolCallOutput{}
		}

		row := ScenarioResult{
			ScenarioID:      sc.ScenarioID,
			Category:        sc.Category,
			Audience:        sc.Audience,
			Prompt:          sc.Prompt,
			ReferenceOutput: sc.ReferenceOutput,
			Output:          cand.Output,
			ToolCalls:       toolCalls,
			ToolCallNames:   cand.ToolCallNames,
			StopReason:      cand.StopReason,
			InputTokens:     cand.InputTokens,
			OutputTokens:    cand.OutputTokens,
			LatencyMS:       cand.LatencyMS,
			Error:           cand.Error,
			Tier1:           t1,
		}

		if len(tier2Results) == len(scenarios) {
			t2 := tier2Results[i]
			if t2.Error != "" {
				execErrors++
			}
			tier2ScoreSum += t2.Score
			if t2.Verdict == "pass" || t2.Verdict == "tie" {
				tier2Passes++
			}
			row.Tier2 = &t2
		}

		results[i] = row
	}

	n := float64(len(scenarios))
	tier1PassRate := 0.0
	tier2MeanScore := 0.0
	tier2PassRate := 0.0
	if n > 0 {
		tier1PassRate = round4(float64(tier1Passes) / n)
		if !opts.skipJudge {
			tier2MeanScore = round4(tier2ScoreSum / n)
			tier2PassRate = round4(float64(tier2Passes) / n)
		}
	}

	passed := execErrors == 0 && tier1Violations == 0
	if !opts.skipJudge {
		passed = passed && tier2MeanScore >= tier2Threshold
	}

	return EvalRunReport{
		RunID:           runID,
		Timestamp:       startedAt.Format(time.RFC3339),
		Dataset:         opts.datasetPath,
		CandidateModel:  opts.candidateModel,
		JudgeModel:      opts.judgeModel,
		Concurrency:     opts.concurrency,
		Temperature:     opts.temperature,
		ScenarioCount:   len(scenarios),
		Tier1Violations: tier1Violations,
		Tier1PassRate:   tier1PassRate,
		Tier2MeanScore:  tier2MeanScore,
		Tier2PassRate:   tier2PassRate,
		Tier2Threshold:  tier2Threshold,
		Tier2Skipped:    opts.skipJudge,
		Passed:          passed,
		TotalDurationMS: time.Since(startedAt).Milliseconds(),
		Results:         results,
	}
}

func printSummary(outPath string, report EvalRunReport) {
	status := "PASS"
	if !report.Passed {
		status = "FAIL"
	}
	fmt.Printf("[%s] nori-eval run=%s scenarios=%d duration=%dms\n",
		status, report.RunID, report.ScenarioCount, report.TotalDurationMS)
	fmt.Printf("  Tier 1: pass_rate=%.2f%% violations=%d\n",
		report.Tier1PassRate*100, report.Tier1Violations)
	if report.Tier2Skipped {
		fmt.Printf("  Tier 2: skipped\n")
	} else {
		fmt.Printf("  Tier 2: mean_score=%.4f pass_rate=%.2f%% threshold=%.4f\n",
			report.Tier2MeanScore, report.Tier2PassRate*100, report.Tier2Threshold)
	}
	fmt.Printf("  Report: %s\n", outPath)
}
