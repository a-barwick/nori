package prompts

import (
	"encoding/json"
	"sort"

	"github.com/a-barwick/nori/pkg/nori"
)

// ConversationTools returns the outer ConversationRunner tool specifications
// deterministically sorted by Name to preserve prompt caching.
func ConversationTools() []nori.ToolSpec {
	tools := []nori.ToolSpec{
		{
			Name:        "answer",
			Description: "Reply to an active background task's current pending question_id.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string","description":"The user's answer or decision."},"question_id":{"type":"string","description":"Exact current question_id from task records."},"task_id":{"type":"string","description":"Exact task_id from task records."}},"required":["task_id","question_id","answer"]}`),
		},
		{
			Name:        "dispatch",
			Description: "Start a background task for external tool use, research, file inspection, or multi-step work.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"attachments":{"type":"array","items":{"type":"string"},"description":"Optional attachment IDs to include in this task."},"for":{"type":"string","description":"Optional parent task_id when settling a work request."},"question_id":{"type":"string","description":"Optional parent question_id when settling a work request."},"request":{"type":"string","description":"Full task request preserving user constraints, fallbacks, exclusions, and relative times."}},"required":["request"]}`),
		},
		{
			Name:        "forget",
			Description: "Delete an existing Core Memory entry by its exact memory_id.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"memory_id":{"type":"string","description":"Exact Core Memory ID to delete."}},"required":["memory_id"]}`),
		},
		{
			Name:        "hold",
			Description: "Defer a user follow-up question that depends on an unfinished task without modifying the task.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"question":{"type":"string","description":"The user's follow-up question to answer once the task settles."},"task_id":{"type":"string","description":"Exact task_id of the unfinished task."}},"required":["task_id","question"]}`),
		},
		{
			Name:        "react",
			Description: "Add a lightweight emoji reaction to a message.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"emoji":{"type":"string","description":"Single emoji reaction."},"message_id":{"type":"string","description":"Optional target message ID."}},"required":["emoji"]}`),
		},
		{
			Name:        "remember",
			Description: "Save or update a durable Core Memory fact or preference stated by the user.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"about":{"type":"string","description":"Who the memory is about (e.g. 'the user' or a person's name)."},"content":{"type":"string","description":"Concise third-person fact or preference (<= 2000 bytes)."},"replaces":{"type":"string","description":"Optional existing Core Memory ID being updated."},"section":{"type":"string","description":"Optional category label."}},"required":["about","content"]}`),
		},
		{
			Name:        "steer",
			Description: "Update an active background task with a correction or additional constraint.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"interrupt":{"type":"boolean","description":"True for explicit replacements; false for additive constraints."},"task_id":{"type":"string","description":"Exact task_id from task records."},"text":{"type":"string","description":"Updated instruction or constraint."}},"required":["task_id","text"]}`),
		},
		{
			Name:        "stop",
			Description: "Request cancellation of an active background task.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"reason":{"type":"string","description":"Optional brief reason for stopping."},"task_id":{"type":"string","description":"Exact task_id from task records."}},"required":["task_id"]}`),
		},
	}

	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return tools
}

// ConversationToolsWithDirect merges core outer conversation tools with
// DirectTurn-eligible extension tools, skipping duplicates or core name
// collisions, and sorts deterministically by Name to preserve prompt caching.
func ConversationToolsWithDirect(directTools []nori.ExtensionTool) []nori.ToolSpec {
	base := ConversationTools()
	if len(directTools) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(directTools))
	tools := make([]nori.ToolSpec, 0, len(base)+len(directTools))
	for _, t := range base {
		seen[t.Name] = true
		tools = append(tools, t)
	}
	for _, et := range directTools {
		if !et.DirectTurnEligible() {
			continue
		}
		name := et.Spec.Name
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		tools = append(tools, et.Spec)
	}
	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return tools
}

// TaskCoreTools returns the built-in TaskRunner tool specifications
// deterministically sorted by Name to preserve prompt caching.
func TaskCoreTools() []nori.ToolSpec {
	tools := []nori.ToolSpec{
		{
			Name:        "complete",
			Description: "Finish the task with the final user-facing answer, verified operation evidence, and any unmet items.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string","description":"Final user-facing answer in Nori's voice without opaque operation IDs."},"evidence":{"type":"array","items":{"type":"object","properties":{"operation_id":{"type":"string"},"summary":{"type":"string"},"verified":{"type":"boolean"}},"required":["operation_id","summary","verified"]},"description":"Verified operations supporting claims in answer."},"unmet":{"type":"array","items":{"type":"string"},"description":"Explicitly requested deliverables that failed without a succeeding fallback."}},"required":["answer"]}`),
		},
		{
			Name:        "request_input",
			Description: "Pause the task to ask the user for missing details or confirmation.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"input_type":{"type":"string","enum":["text","confirm","choice"],"description":"Expected response format; prefer 'text'."},"options":{"type":"array","items":{"type":"string"},"description":"Choice options when input_type is 'choice'."},"prompt":{"type":"string","description":"Short, conversational question for the user (1-2 sentences)."},"reason":{"type":"string","enum":["details","approval"],"description":"Why input is needed."}},"required":["prompt"]}`),
		},
		{
			Name:        "request_work",
			Description: "Propose a subtask for work outside this task's immediate scope.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string","description":"Clear description of the proposed subtask."},"reason":{"type":"string","description":"Why this separate work is needed."}},"required":["prompt"]}`),
		},
		{
			Name:        "skill_load",
			Description: "Load an enabled skill playbook by slug.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"slug":{"type":"string","description":"Exact skill slug to load."}},"required":["slug"]}`),
		},
	}

	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return tools
}
