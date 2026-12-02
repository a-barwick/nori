package usage

import (
	"math"
	"strings"
)

type modelTariff struct {
	inputPerMillion  float64
	outputPerMillion float64
	cacheReadMult    float64
	cacheWriteMult   float64
}

// IsLocalModel reports whether the given provider/model targets a local
// zero-cost runtime (such as local Inkling Mini 2 or Ollama).
func IsLocalModel(provider, model string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.ToLower(strings.TrimSpace(model))
	switch p {
	case "local", "ollama", "inkling", "loopback":
		return true
	}
	return strings.Contains(m, "inkling") ||
		strings.HasPrefix(m, "ollama/") ||
		strings.HasPrefix(m, "local/")
}

// EstimateCostUSD returns the estimated USD cost and whether pricing is known
// for the given provider, model, and token counts. Local / inkling / ollama
// models always return (0, true). Unknown cloud models return (0, false).
func EstimateCostUSD(provider, model string, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int64) (float64, bool) {
	if inputTokens < 0 || outputTokens < 0 || cacheReadTokens < 0 || cacheWriteTokens < 0 {
		return 0, false
	}
	if IsLocalModel(provider, model) {
		return 0, true
	}

	totalPrompt := inputTokens
	uncachedInput := inputTokens
	if cacheReadTokens+cacheWriteTokens <= inputTokens {
		// Total prompt token convention (OpenAI / Google / OpenInference):
		// inputTokens includes cacheReadTokens and cacheWriteTokens.
		uncachedInput = inputTokens - cacheReadTokens - cacheWriteTokens
	} else {
		// Disjoint prompt token convention (Anthropic):
		// inputTokens excludes cacheReadTokens and cacheWriteTokens.
		totalPrompt = inputTokens + cacheReadTokens + cacheWriteTokens
	}

	tariff, ok := lookupTariff(provider, model, totalPrompt)
	if !ok {
		return 0, false
	}

	cost := (float64(uncachedInput)*tariff.inputPerMillion +
		float64(cacheReadTokens)*(tariff.inputPerMillion*tariff.cacheReadMult) +
		float64(cacheWriteTokens)*(tariff.inputPerMillion*tariff.cacheWriteMult) +
		float64(outputTokens)*tariff.outputPerMillion) / 1e6
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		return 0, false
	}
	return cost, true
}

// EstimateRequestUSD returns a conservative pre-call USD estimate from payload
// byte size and max output tokens for atomic QuotaGate reservations.
func EstimateRequestUSD(provider, model string, inputBytes, maxOutputTokens int) float64 {
	if IsLocalModel(provider, model) {
		return 0
	}
	estInputTokens := int64(max((inputBytes+2)/3, 64))
	estOutputTokens := int64(maxOutputTokens)
	if estOutputTokens <= 0 {
		estOutputTokens = 1024
	}
	if cost, ok := EstimateCostUSD(provider, model, estInputTokens, estOutputTokens, 0, 0); ok {
		return cost
	}
	// Conservative fallback tariff ($2.50/M input, $10.00/M output) for unknown cloud models.
	return (float64(estInputTokens)*2.5 + float64(estOutputTokens)*10.0) / 1e6
}

func lookupTariff(provider, model string, totalPromptTokens int64) (modelTariff, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "anthropic/")
	m = strings.TrimPrefix(m, "openai/")
	m = strings.TrimPrefix(m, "google/")
	p := strings.ToLower(strings.TrimSpace(provider))

	switch {
	// Anthropic Claude models
	case strings.Contains(m, "opus-5.5"), strings.Contains(m, "opus-5-5"):
		return modelTariff{inputPerMillion: 4.0, outputPerMillion: 20.0, cacheReadMult: 0.05, cacheWriteMult: 1.25}, true
	case strings.Contains(m, "sonnet-5.5"), strings.Contains(m, "sonnet-5-5"):
		return modelTariff{inputPerMillion: 2.0, outputPerMillion: 10.0, cacheReadMult: 0.05, cacheWriteMult: 1.25}, true
	case strings.Contains(m, "haiku-5.5"), strings.Contains(m, "haiku-5-5"):
		if totalPromptTokens > 100_000 {
			return modelTariff{inputPerMillion: 0.50, outputPerMillion: 2.50, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true
		}
		return modelTariff{inputPerMillion: 0.10, outputPerMillion: 0.50, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true
	case strings.Contains(m, "claude-opus"), strings.Contains(m, "opus-4"), strings.Contains(m, "opus-3"):
		return modelTariff{inputPerMillion: 15.0, outputPerMillion: 75.0, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true
	case strings.Contains(m, "claude-haiku"), strings.Contains(m, "haiku-4"), strings.Contains(m, "haiku-3"):
		return modelTariff{inputPerMillion: 0.80, outputPerMillion: 4.0, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true
	case strings.Contains(m, "claude-sonnet"), strings.Contains(m, "sonnet-4"), strings.Contains(m, "sonnet-3"):
		return modelTariff{inputPerMillion: 3.0, outputPerMillion: 15.0, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true
	case strings.HasPrefix(m, "claude-"):
		return modelTariff{inputPerMillion: 3.0, outputPerMillion: 15.0, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true

	// OpenAI GPT models
	case matchModelPrefix(m, "gpt-6.1-sol"), matchModelPrefix(m, "gpt-6.2-sol"):
		if totalPromptTokens > 272_000 {
			return modelTariff{inputPerMillion: 4.0, outputPerMillion: 15.0, cacheReadMult: 0.05, cacheWriteMult: 1.25}, true
		}
		return modelTariff{inputPerMillion: 2.0, outputPerMillion: 10.0, cacheReadMult: 0.05, cacheWriteMult: 1.25}, true
	case matchModelPrefix(m, "gpt-6.1-terra"):
		if totalPromptTokens > 272_000 {
			return modelTariff{inputPerMillion: 2.0, outputPerMillion: 7.5, cacheReadMult: 0.05, cacheWriteMult: 1.25}, true
		}
		return modelTariff{inputPerMillion: 1.0, outputPerMillion: 5.0, cacheReadMult: 0.05, cacheWriteMult: 1.25}, true
	case matchModelPrefix(m, "gpt-6-luna"), matchModelPrefix(m, "gpt-6.1-luna"), matchModelPrefix(m, "gpt-6.2-luna"):
		if totalPromptTokens > 272_000 {
			return modelTariff{inputPerMillion: 0.20, outputPerMillion: 0.75, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true
		}
		return modelTariff{inputPerMillion: 0.10, outputPerMillion: 0.50, cacheReadMult: 0.10, cacheWriteMult: 1.25}, true
	case matchModelPrefix(m, "gpt-5-mini"), matchModelPrefix(m, "gpt-5-nano"):
		return modelTariff{inputPerMillion: 0.25, outputPerMillion: 2.0, cacheReadMult: 0.10, cacheWriteMult: 1.0}, true
	case matchModelPrefix(m, "gpt-5"):
		return modelTariff{inputPerMillion: 1.25, outputPerMillion: 10.0, cacheReadMult: 0.10, cacheWriteMult: 1.0}, true
	case matchModelPrefix(m, "gpt-4o-mini"), matchModelPrefix(m, "gpt-4.1-mini"), matchModelPrefix(m, "gpt-4.1-nano"):
		return modelTariff{inputPerMillion: 0.15, outputPerMillion: 0.60, cacheReadMult: 0.50, cacheWriteMult: 1.0}, true
	case matchModelPrefix(m, "gpt-4o"), matchModelPrefix(m, "gpt-4.1"):
		return modelTariff{inputPerMillion: 2.50, outputPerMillion: 10.0, cacheReadMult: 0.50, cacheWriteMult: 1.0}, true

	// Google Gemini models
	case matchModelPrefix(m, "gemini-4-carbon"):
		return modelTariff{inputPerMillion: 4.0, outputPerMillion: 20.0, cacheReadMult: 0.05, cacheWriteMult: 1.0}, true
	case matchModelPrefix(m, "gemini-4-neon"):
		return modelTariff{inputPerMillion: 3.0, outputPerMillion: 15.0, cacheReadMult: 0.05, cacheWriteMult: 1.0}, true
	case matchModelPrefix(m, "gemini-4-hydrogen"):
		return modelTariff{inputPerMillion: 1.5, outputPerMillion: 7.5, cacheReadMult: 0.05, cacheWriteMult: 1.0}, true
	case matchModelPrefix(m, "gemini-2.5-pro"):
		return modelTariff{inputPerMillion: 1.25, outputPerMillion: 10.0, cacheReadMult: 0.25, cacheWriteMult: 1.0}, true
	case matchModelPrefix(m, "gemini-2.5-flash"), matchModelPrefix(m, "gemini-2.0-flash"):
		return modelTariff{inputPerMillion: 0.15, outputPerMillion: 0.60, cacheReadMult: 0.25, cacheWriteMult: 1.0}, true
	}

	_ = p
	return modelTariff{}, false
}

func matchModelPrefix(model, base string) bool {
	return model == base || (strings.HasPrefix(model, base+"-") && len(model) > len(base)+1)
}
