package main

import (
	"encoding/json"

	"github.com/a-barwick/nori/pkg/nori"
)

// Scenario mirrors the shared evals/personality/dataset.json schema.
// Raw retains the exact original JSON object so Tier 1 linting receives every
// scenario field losslessly without schema drift.
type Scenario struct {
	ScenarioID          string                     `json:"scenario_id"`
	Category            string                     `json:"category"`
	Audience            string                     `json:"audience"`
	ActorID             string                     `json:"actor_id"`
	ActorName           string                     `json:"actor_name"`
	InputKind           string                     `json:"input_kind"`
	Prompt              string                     `json:"prompt"`
	RecentHistory       []nori.Message             `json:"recent_history"`
	CoreMemories        []nori.CoreMemory          `json:"core_memories"`
	ActiveTasks         []nori.TaskRun             `json:"active_tasks"`
	AdvisoryContext     map[string]json.RawMessage `json:"advisory_context"`
	ExpectToolCall      bool                       `json:"expect_tool_call"`
	ExpectedTools       []string                   `json:"expected_tools"`
	ForbiddenTools      []string                   `json:"forbidden_tools"`
	MinWords            int                        `json:"min_words"`
	MaxWords            int                        `json:"max_words"`
	MaxSentences        int                        `json:"max_sentences"`
	ForbiddenSubstrings []string                   `json:"forbidden_substrings"`
	RequiredSubstrings  []string                   `json:"required_substrings"`
	ReferenceOutput     string                     `json:"reference_output"`
	Rubric              string                     `json:"rubric"`

	Raw json.RawMessage `json:"-"`
}

// ToolCallOutput records one model tool call in the audit report.
type ToolCallOutput struct {
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Tier1EvaluatorResult holds one Arize CodeEvaluator output from voice_lint.py.
type Tier1EvaluatorResult struct {
	Label      string   `json:"label"`
	Score      float64  `json:"score"`
	Violations []string `json:"violations"`
}

// Tier1Result holds the structured result returned by voice_lint.py for one scenario.
type Tier1Result struct {
	ScenarioID     string                          `json:"scenario_id"`
	OverallPass    bool                            `json:"overall_pass"`
	ViolationCount int                             `json:"violation_count"`
	Violations     []string                        `json:"violations"`
	Evaluators     map[string]Tier1EvaluatorResult `json:"evaluators"`
}

// Tier2Result holds the local pairwise/rubric judge outcome for one scenario.
type Tier2Result struct {
	Verdict           string  `json:"verdict"` // "pass", "tie", or "fail"
	Score             float64 `json:"score"`   // 1.0, 0.75, or 0.0
	Rationale         string  `json:"rationale"`
	CandidatePosition string  `json:"candidate_position"` // "A", "B", or "both"
	RawWinner         string  `json:"raw_winner"`         // "A", "B", "tie", or "fwd=...,rev=..."
	LatencyMS         int64   `json:"latency_ms"`
	Error             string  `json:"error,omitempty"`
}

// ScenarioResult is one row in evals/runs/<timestamp>.json.
type ScenarioResult struct {
	ScenarioID      string           `json:"scenario_id"`
	Category        string           `json:"category"`
	Audience        string           `json:"audience"`
	Prompt          string           `json:"prompt"`
	ReferenceOutput string           `json:"reference_output"`
	Output          string           `json:"output"`
	ToolCalls       []ToolCallOutput `json:"tool_calls"`
	ToolCallNames   []string         `json:"tool_call_names,omitempty"`
	StopReason      string           `json:"stop_reason,omitempty"`
	InputTokens     int64            `json:"input_tokens,omitempty"`
	OutputTokens    int64            `json:"output_tokens,omitempty"`
	LatencyMS       int64            `json:"latency_ms"`
	Error           string           `json:"error,omitempty"`
	Tier1           Tier1Result      `json:"tier1"`
	Tier2           *Tier2Result     `json:"tier2,omitempty"`
}

// EvalRunReport is the local audit record written to evals/runs/<timestamp>.json.
type EvalRunReport struct {
	RunID           string           `json:"run_id"`
	Timestamp       string           `json:"timestamp"`
	Dataset         string           `json:"dataset"`
	CandidateModel  string           `json:"candidate_model"`
	JudgeModel      string           `json:"judge_model"`
	Concurrency     int              `json:"concurrency"`
	Temperature     float64          `json:"temperature"`
	ScenarioCount   int              `json:"scenario_count"`
	Tier1Violations int              `json:"tier1_violations"`
	Tier1PassRate   float64          `json:"tier1_pass_rate"`
	Tier2MeanScore  float64          `json:"tier2_mean_score"`
	Tier2PassRate   float64          `json:"tier2_pass_rate"`
	Tier2Threshold  float64          `json:"tier2_threshold"`
	Tier2Skipped    bool             `json:"tier2_skipped,omitempty"`
	Passed          bool             `json:"passed"`
	TotalDurationMS int64            `json:"total_duration_ms"`
	Results         []ScenarioResult `json:"results"`
}

// CalibrationReport is written by --calibrate to evals/personality/calibration.json.
type CalibrationReport struct {
	RunID                  string    `json:"run_id"`
	Timestamp              string    `json:"timestamp"`
	Dataset                string    `json:"dataset"`
	CandidateModel         string    `json:"candidate_model"`
	JudgeModel             string    `json:"judge_model"`
	Temperature            float64   `json:"temperature"`
	ScenarioCount          int       `json:"scenario_count"`
	CalibrationRuns        int       `json:"calibration_runs"`
	SelfConsistencyScores  []float64 `json:"self_consistency_run_scores"`
	SelfConsistencyMean    float64   `json:"self_consistency_mean"`
	SelfConsistencyStddev  float64   `json:"self_consistency_stddev"`
	SelfConsistencyTieRate float64   `json:"self_consistency_tie_rate"`
	CandidateMeanScores    []float64 `json:"candidate_mean_scores"`
	CandidateMean          float64   `json:"candidate_mean"`
	CandidateStddev        float64   `json:"candidate_stddev"`
	FlipRate               float64   `json:"flip_rate"`
	RawThreshold           float64   `json:"raw_threshold"`
	PassThreshold          float64   `json:"pass_threshold"`
}

// ArizeExperimentRun is one row per scenario for Arize AX experiments (zero OTLP spans).
type ArizeExperimentRun struct {
	ExampleID      string   `json:"example_id"`
	ScenarioID     string   `json:"scenario_id"`
	Category       string   `json:"category"`
	Audience       string   `json:"audience"`
	Output         string   `json:"output"`
	ToolCalls      []string `json:"tool_calls"`
	LatencyMS      int64    `json:"latency_ms"`
	CandidateModel string   `json:"candidate_model"`
	JudgeModel     string   `json:"judge_model"`
}

// ArizeAnnotation is one evaluator score/label annotation attached to an experiment row.
type ArizeAnnotation struct {
	ExampleID   string  `json:"example_id"`
	ScenarioID  string  `json:"scenario_id"`
	Name        string  `json:"name"`
	Label       string  `json:"label"`
	Score       float64 `json:"score"`
	Explanation string  `json:"explanation,omitempty"`
}

// ArizeExport is the Arize-ready JSON bundle written by --arize-export and consumed by --sync-arize or Arize MCP.
type ArizeExport struct {
	DatasetName     string               `json:"dataset_name"`
	ExperimentName  string               `json:"experiment_name"`
	RunID           string               `json:"run_id"`
	Timestamp       string               `json:"timestamp"`
	ScenarioCount   int                  `json:"scenario_count"`
	DatasetExamples []map[string]any     `json:"dataset_examples"`
	ExperimentRuns  []ArizeExperimentRun `json:"experiment_runs"`
	Annotations     []ArizeAnnotation    `json:"annotations"`
}
