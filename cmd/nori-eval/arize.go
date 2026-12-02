package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// buildArizeExport creates a 1-row-per-scenario Arize AX export bundle with
// zero OTLP trace spans and zero reserved top-level "id" fields in dataset examples.
func buildArizeExport(datasetName string, scenarios []Scenario, report EvalRunReport) (ArizeExport, error) {
	if len(scenarios) != len(report.Results) {
		return ArizeExport{}, fmt.Errorf("arize export row count mismatch: %d scenarios vs %d results", len(scenarios), len(report.Results))
	}

	if strings.TrimSpace(datasetName) == "" {
		datasetName = "nori-personality-core"
	}
	experimentName := fmt.Sprintf("%s-%s", datasetName, report.RunID)

	examples := make([]map[string]any, 0, len(scenarios))
	for _, sc := range scenarios {
		var m map[string]any
		if len(sc.Raw) > 0 {
			if err := json.Unmarshal(sc.Raw, &m); err != nil {
				return ArizeExport{}, fmt.Errorf("decode scenario %q for Arize export: %w", sc.ScenarioID, err)
			}
		} else {
			raw, err := json.Marshal(sc)
			if err != nil {
				return ArizeExport{}, err
			}
			if err := json.Unmarshal(raw, &m); err != nil {
				return ArizeExport{}, err
			}
		}
		// Arize create_dataset rejects system-managed top-level "id".
		delete(m, "id")
		m["scenario_id"] = sc.ScenarioID
		examples = append(examples, m)
	}

	runs := make([]ArizeExperimentRun, 0, len(report.Results))
	annotations := make([]ArizeAnnotation, 0, len(report.Results)*4)
	for _, res := range report.Results {
		toolNames := res.ToolCallNames
		if toolNames == nil {
			toolNames = []string{}
		}
		runs = append(runs, ArizeExperimentRun{
			ExampleID:      res.ScenarioID,
			ScenarioID:     res.ScenarioID,
			Category:       res.Category,
			Audience:       res.Audience,
			Output:         res.Output,
			ToolCalls:      toolNames,
			LatencyMS:      res.LatencyMS,
			CandidateModel: report.CandidateModel,
			JudgeModel:     report.JudgeModel,
		})

		evalNames := make([]string, 0, len(res.Tier1.Evaluators))
		for k := range res.Tier1.Evaluators {
			evalNames = append(evalNames, k)
		}
		sort.Strings(evalNames)
		for _, evalName := range evalNames {
			ev := res.Tier1.Evaluators[evalName]
			annotations = append(annotations, ArizeAnnotation{
				ExampleID:   res.ScenarioID,
				ScenarioID:  res.ScenarioID,
				Name:        evalName,
				Label:       ev.Label,
				Score:       ev.Score,
				Explanation: strings.Join(ev.Violations, "; "),
			})
		}

		if res.Tier2 != nil {
			explanation := res.Tier2.Rationale
			if res.Tier2.Error != "" {
				explanation = "error: " + res.Tier2.Error
			}
			annotations = append(annotations, ArizeAnnotation{
				ExampleID:   res.ScenarioID,
				ScenarioID:  res.ScenarioID,
				Name:        "tier2_pairwise_judge",
				Label:       res.Tier2.Verdict,
				Score:       res.Tier2.Score,
				Explanation: explanation,
			})
		}
	}

	if len(examples) != report.ScenarioCount || len(runs) != report.ScenarioCount {
		return ArizeExport{}, fmt.Errorf(
			"arize export row count invariant failed: expected %d, got examples=%d runs=%d",
			report.ScenarioCount, len(examples), len(runs),
		)
	}

	return ArizeExport{
		DatasetName:     datasetName,
		ExperimentName:  experimentName,
		RunID:           report.RunID,
		Timestamp:       report.Timestamp,
		ScenarioCount:   report.ScenarioCount,
		DatasetExamples: examples,
		ExperimentRuns:  runs,
		Annotations:     annotations,
	}, nil
}

func writeJSONFile(path string, v any) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	encoded, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal JSON for %s: %w", path, err)
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// syncToArize uploads dataset examples, experiment rows, and annotations via
// the `ax` CLI when installed on PATH, asserting exported row count == scenario_count.
func syncToArize(ctx context.Context, export ArizeExport) error {
	if len(export.ExperimentRuns) != export.ScenarioCount {
		return fmt.Errorf("arize sync refused: experiment row count %d != scenario count %d", len(export.ExperimentRuns), export.ScenarioCount)
	}

	axBin, err := exec.LookPath("ax")
	if err != nil {
		return fmt.Errorf(
			"`ax` CLI is not installed on PATH; re-run with --arize-export <path> and sync via Arize MCP (`arize-skills_ax`) or install `ax` CLI first",
		)
	}

	tmpDir, err := os.MkdirTemp("", "nori-arize-sync-*")
	if err != nil {
		return fmt.Errorf("create temp dir for Arize sync: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	datasetFile := filepath.Join(tmpDir, "dataset.json")
	runsFile := filepath.Join(tmpDir, "experiment_runs.json")
	annFile := filepath.Join(tmpDir, "annotations.json")

	if err := writeJSONFile(datasetFile, export.DatasetExamples); err != nil {
		return err
	}
	if err := writeJSONFile(runsFile, export.ExperimentRuns); err != nil {
		return err
	}
	if err := writeJSONFile(annFile, export.Annotations); err != nil {
		return err
	}

	if err := runAXCommand(ctx, axBin, "datasets", "create", "--name", export.DatasetName, "--file", datasetFile); err != nil {
		return fmt.Errorf("ax datasets create failed: %w", err)
	}
	if err := runAXCommand(ctx, axBin, "experiments", "create", "--dataset", export.DatasetName, "--name", export.ExperimentName, "--file", runsFile); err != nil {
		return fmt.Errorf("ax experiments create failed: %w", err)
	}
	if err := runAXCommand(ctx, axBin, "experiments", "annotate-runs", "--experiment", export.ExperimentName, "--file", annFile); err != nil {
		return fmt.Errorf("ax experiments annotate-runs failed: %w", err)
	}

	// Verify exported row count matches scenario_count on disk before declaring success.
	rawRuns, err := os.ReadFile(runsFile)
	if err != nil {
		return fmt.Errorf("verify exported runs file: %w", err)
	}
	var verified []ArizeExperimentRun
	if err := json.Unmarshal(rawRuns, &verified); err != nil {
		return fmt.Errorf("decode exported runs file: %w", err)
	}
	if len(verified) != export.ScenarioCount {
		return fmt.Errorf("arize exported row count mismatch: got %d, want %d", len(verified), export.ScenarioCount)
	}
	return nil
}

func runAXCommand(ctx context.Context, axBin string, args ...string) error {
	cmd := exec.CommandContext(ctx, axBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
