package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

type lintBatchItem struct {
	Scenario  json.RawMessage `json:"scenario"`
	Output    string          `json:"output"`
	ToolCalls []string        `json:"tool_calls"`
}

// runTier1Lint invokes the shared Python voice_lint.py engine once in batch
// mode so Go never duplicates Tier 1 regex or voice-rule logic.
func runTier1Lint(
	ctx context.Context,
	lintScript string,
	rulesPath string,
	scenarios []Scenario,
	candidates []candidateOutput,
) ([]Tier1Result, error) {
	if len(scenarios) != len(candidates) {
		return nil, fmt.Errorf("lint batch length mismatch: %d scenarios vs %d candidates", len(scenarios), len(candidates))
	}

	batch := make([]lintBatchItem, len(scenarios))
	for i, sc := range scenarios {
		calls := candidates[i].ToolCallNames
		if calls == nil {
			calls = []string{}
		}
		rawScenario := sc.Raw
		if len(rawScenario) == 0 {
			encoded, err := json.Marshal(sc)
			if err != nil {
				return nil, fmt.Errorf("marshal scenario %q for lint: %w", sc.ScenarioID, err)
			}
			rawScenario = encoded
		}
		batch[i] = lintBatchItem{
			Scenario:  rawScenario,
			Output:    candidates[i].Output,
			ToolCalls: calls,
		}
	}

	stdinBytes, err := json.Marshal(batch)
	if err != nil {
		return nil, fmt.Errorf("marshal lint batch stdin: %w", err)
	}

	cmd := exec.CommandContext(ctx, "python3", lintScript, "--rules", rulesPath, "--batch-stdin")
	cmd.Stdin = bytes.NewReader(stdinBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("voice_lint.py failed: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}

	var results []Tier1Result
	if err := json.Unmarshal(stdout.Bytes(), &results); err != nil {
		return nil, fmt.Errorf("parse voice_lint.py stdout JSON: %w (stdout: %s)", err, strings.TrimSpace(stdout.String()))
	}
	if len(results) != len(scenarios) {
		return nil, fmt.Errorf("voice_lint.py returned %d results for %d scenarios", len(results), len(scenarios))
	}

	for i := range results {
		if results[i].ScenarioID == "" {
			results[i].ScenarioID = scenarios[i].ScenarioID
		}
		if results[i].Violations == nil {
			results[i].Violations = []string{}
		}
	}
	return results, nil
}
