package prompts

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/a-barwick/nori/pkg/nori"
)

//go:embed soul_voice.txt
var soulVoicePrompt string

//go:embed conversation_core.txt
var conversationCorePrompt string

//go:embed task_worker_core.txt
var taskWorkerCorePrompt string

//go:embed compaction_core.txt
var compactionCorePrompt string

//go:embed dream_core.txt
var dreamCorePrompt string

var forbiddenConsumerTokens = []string{
	"Settings →",
	"Work →",
	"<card",
	"list_add_item",
	"note_save",
	"topic_save",
	"personal_computer",
	"/home/sprite",
	"Google Drive",
	"My Drive",
}

// SoulAndVoice returns Nori's surface-neutral Soul & Voice prompt template.
func SoulAndVoice() string {
	return strings.TrimSpace(soulVoicePrompt)
}

// ConversationCore returns Nori's surface-neutral outer conversation prompt template.
func ConversationCore() string {
	return strings.TrimSpace(conversationCorePrompt)
}

// TaskWorkerCore returns Nori's surface-neutral background TaskRunner prompt template.
func TaskWorkerCore() string {
	return strings.TrimSpace(taskWorkerCorePrompt)
}

// CompactionCore returns Nori's surface-neutral coupled memory flush & compaction prompt template.
func CompactionCore() string {
	return strings.TrimSpace(compactionCorePrompt)
}

// DreamCore returns Nori's surface-neutral periodic memory consolidation prompt template.
func DreamCore() string {
	return strings.TrimSpace(dreamCorePrompt)
}

// ContainsForbiddenConsumerLeak scans text for consumer-application terms that
// must never appear in engine-core prompts. Matches are returned in deterministic order.
func ContainsForbiddenConsumerLeak(text string) []string {
	lower := strings.ToLower(text)
	var leaks []string
	for _, token := range forbiddenConsumerTokens {
		if strings.Contains(lower, strings.ToLower(token)) {
			leaks = append(leaks, token)
		}
	}
	return leaks
}

// ConversationPromptInput provides all inputs needed to assemble deterministic
// messages for an outer ConversationRunner turn.
type ConversationPromptInput struct {
	Surface         nori.Surface
	Scope           nori.Scope
	Audience        nori.Audience
	Now             time.Time
	ModelName       string
	CoreMemories    []nori.CoreMemory
	DailyLogs       []nori.DailyLogEntry
	WorkingMemory   *nori.WorkingMemory
	ActiveTasks     []nori.TaskRun
	RecentHistory   []nori.Message
	AdvisoryContext map[string]json.RawMessage
	Skills          []nori.Skill
	CurrentInput    nori.Input
}

// BuildConversationMessages assembles deterministic, prompt-cache-friendly
// messages for an outer conversation turn.
func BuildConversationMessages(in ConversationPromptInput) []nori.ChatMessage {
	audience := resolveAudience(in.Audience, in.Scope)

	staticSystem := buildStaticSystemPrompt(in.Surface, ConversationCore())
	dynamicSystem := buildConversationDynamicContext(in, audience)

	msgs := make([]nori.ChatMessage, 0, 2+len(in.RecentHistory)+1)
	msgs = append(msgs,
		nori.ChatMessage{Role: nori.RoleSystem, Content: staticSystem},
		nori.ChatMessage{Role: nori.RoleSystem, Content: dynamicSystem},
	)

	for _, m := range in.RecentHistory {
		content := m.Text
		if audience == nori.AudienceShared && m.Role == nori.RoleUser {
			if label := speakerLabel(m.ActorName, m.ActorID); label != "" {
				content = fmt.Sprintf("[%s]: %s", label, content)
			}
		}
		msgs = append(msgs, nori.ChatMessage{
			Role:    m.Role,
			Content: content,
			Name:    sanitizeMessageName(m.ActorName),
		})
	}

	if hasCurrentInput(in.CurrentInput) {
		switch in.CurrentInput.Kind {
		case "intro":
			msgs = append(msgs, nori.ChatMessage{
				Role:    nori.RoleUser,
				Content: formatIntroInput(in.CurrentInput),
			})
		case "reaction":
			msgs = append(msgs, nori.ChatMessage{
				Role:    nori.RoleUser,
				Content: formatReactionInput(in.CurrentInput, audience),
				Name:    sanitizeMessageName(in.CurrentInput.ActorName),
			})
		default:
			msgs = append(msgs, nori.ChatMessage{
				Role:    nori.RoleUser,
				Content: formatCurrentInput(in.CurrentInput, audience),
				Name:    sanitizeMessageName(in.CurrentInput.ActorName),
			})
		}
	}

	return msgs
}

// CapabilityCatalogEntry describes a loadable capability group shown in TaskContext.
type CapabilityCatalogEntry struct {
	Name   string
	Title  string
	Loaded bool
}

// TaskPromptInput provides all inputs needed to assemble deterministic messages
// for a background TaskRunner step.
type TaskPromptInput struct {
	Surface           nori.Surface
	Task              nori.TaskRun
	CoreMemories      []nori.CoreMemory
	Skills            []nori.Skill
	CapabilityCatalog []CapabilityCatalogEntry
	AdvisoryContext   map[string]json.RawMessage
	History           []nori.ChatMessage
	Now               time.Time
}

// BuildTaskMessages assembles deterministic messages for a TaskRunner step.
func BuildTaskMessages(in TaskPromptInput) []nori.ChatMessage {
	audience := in.Task.Origin.Audience
	if !audience.Valid() {
		audience = nori.AudiencePrivate
	}

	staticSystem := buildStaticSystemPrompt(in.Surface, TaskWorkerCore())
	dynamicSystem := buildTaskDynamicContext(in, audience)

	msgs := make([]nori.ChatMessage, 0, 3+len(in.History))
	msgs = append(msgs,
		nori.ChatMessage{Role: nori.RoleSystem, Content: staticSystem},
		nori.ChatMessage{Role: nori.RoleSystem, Content: dynamicSystem},
	)

	if in.Task.Request != "" {
		alreadyInitial := len(in.History) > 0 &&
			in.History[0].Role == nori.RoleUser &&
			in.History[0].Content == in.Task.Request
		if !alreadyInitial {
			msgs = append(msgs, nori.ChatMessage{
				Role:    nori.RoleUser,
				Content: in.Task.Request,
				Name:    sanitizeMessageName(in.Task.Origin.ActorName),
			})
		}
	}

	for _, h := range in.History {
		msgs = append(msgs, h)
	}

	return msgs
}

// BuildCompactionMessages assembles deterministic messages for coupled memory
// extraction and Working Memory compaction.
func BuildCompactionMessages(
	scope nori.Scope,
	audience nori.Audience,
	now time.Time,
	existingCore []nori.CoreMemory,
	prevWorking *nori.WorkingMemory,
	turns []nori.Turn,
	messages []nori.Message,
	extractOnly bool,
) []nori.ChatMessage {
	effAudience := resolveAudience(audience, scope)
	defaultVis := nori.VisibilityActorPrivate
	if effAudience == nori.AudienceShared {
		defaultVis = nori.VisibilityAgentShared
	}

	filteredCore := filterAndSortCoreMemories(existingCore, effAudience, scope.ActorID)

	sortedTurns := make([]nori.Turn, len(turns))
	copy(sortedTurns, turns)
	sort.Slice(sortedTurns, func(i, j int) bool {
		if !sortedTurns[i].CreatedAt.Equal(sortedTurns[j].CreatedAt) {
			return sortedTurns[i].CreatedAt.Before(sortedTurns[j].CreatedAt)
		}
		return sortedTurns[i].ID < sortedTurns[j].ID
	})

	sortedMessages := make([]nori.Message, len(messages))
	copy(sortedMessages, messages)
	sort.Slice(sortedMessages, func(i, j int) bool {
		if !sortedMessages[i].CreatedAt.Equal(sortedMessages[j].CreatedAt) {
			return sortedMessages[i].CreatedAt.Before(sortedMessages[j].CreatedAt)
		}
		return sortedMessages[i].ID < sortedMessages[j].ID
	})

	var prevWorkingCopy *nori.WorkingMemory
	if prevWorking != nil && !extractOnly {
		cp := *prevWorking
		if len(prevWorking.Items) > 0 {
			cp.Items = make([]nori.WorkingSummaryItem, len(prevWorking.Items))
			copy(cp.Items, prevWorking.Items)
			sort.Slice(cp.Items, func(i, j int) bool {
				return cp.Items[i].ID < cp.Items[j].ID
			})
		}
		prevWorkingCopy = &cp
	}

	payload := struct {
		NamespaceID           string              `json:"namespace_id"`
		AgentID               string              `json:"agent_id"`
		ConversationID        string              `json:"conversation_id,omitempty"`
		Audience              nori.Audience       `json:"audience"`
		DefaultVisibility     nori.Visibility     `json:"default_visibility"`
		LocalDate             string              `json:"local_date"`
		Now                   string              `json:"now"`
		ExtractOnly           bool                `json:"extract_only"`
		ExistingCoreMemories  []nori.CoreMemory   `json:"existing_core_memories"`
		PreviousWorkingMemory *nori.WorkingMemory `json:"previous_working_memory,omitempty"`
		Turns                 []nori.Turn         `json:"turns"`
		Messages              []nori.Message      `json:"messages"`
	}{
		NamespaceID:           scope.NamespaceID,
		AgentID:               scope.AgentID,
		ConversationID:        scope.ConversationID,
		Audience:              effAudience,
		DefaultVisibility:     defaultVis,
		LocalDate:             formatDateUTC(now),
		Now:                   formatTimeUTC(now),
		ExtractOnly:           extractOnly,
		ExistingCoreMemories:  filteredCore,
		PreviousWorkingMemory: prevWorkingCopy,
		Turns:                 sortedTurns,
		Messages:              sortedMessages,
	}

	return []nori.ChatMessage{
		{Role: nori.RoleSystem, Content: CompactionCore()},
		{Role: nori.RoleUser, Content: mustMarshalJSON(payload)},
	}
}

// BuildDreamMessages assembles deterministic messages for periodic memory
// consolidation across Core Memories and Daily Logs.
func BuildDreamMessages(
	scope nori.Scope,
	now time.Time,
	coreMemories []nori.CoreMemory,
	dailyLogs []nori.DailyLogEntry,
) []nori.ChatMessage {
	sortedCore := make([]nori.CoreMemory, len(coreMemories))
	copy(sortedCore, coreMemories)
	sort.Slice(sortedCore, func(i, j int) bool {
		if sortedCore[i].Visibility != sortedCore[j].Visibility {
			return sortedCore[i].Visibility < sortedCore[j].Visibility
		}
		if sortedCore[i].SourceActorID != sortedCore[j].SourceActorID {
			return sortedCore[i].SourceActorID < sortedCore[j].SourceActorID
		}
		if sortedCore[i].About != sortedCore[j].About {
			return sortedCore[i].About < sortedCore[j].About
		}
		return sortedCore[i].ID < sortedCore[j].ID
	})

	sortedLogs := make([]nori.DailyLogEntry, len(dailyLogs))
	copy(sortedLogs, dailyLogs)
	sort.Slice(sortedLogs, func(i, j int) bool {
		if sortedLogs[i].Visibility != sortedLogs[j].Visibility {
			return sortedLogs[i].Visibility < sortedLogs[j].Visibility
		}
		if sortedLogs[i].SourceActorID != sortedLogs[j].SourceActorID {
			return sortedLogs[i].SourceActorID < sortedLogs[j].SourceActorID
		}
		if sortedLogs[i].Date != sortedLogs[j].Date {
			return sortedLogs[i].Date < sortedLogs[j].Date
		}
		if !sortedLogs[i].CreatedAt.Equal(sortedLogs[j].CreatedAt) {
			return sortedLogs[i].CreatedAt.Before(sortedLogs[j].CreatedAt)
		}
		return sortedLogs[i].ID < sortedLogs[j].ID
	})

	payload := struct {
		NamespaceID  string               `json:"namespace_id"`
		AgentID      string               `json:"agent_id"`
		LocalDate    string               `json:"local_date"`
		Now          string               `json:"now"`
		CoreMemories []nori.CoreMemory    `json:"core_memories"`
		DailyLogs    []nori.DailyLogEntry `json:"daily_logs"`
	}{
		NamespaceID:  scope.NamespaceID,
		AgentID:      scope.AgentID,
		LocalDate:    formatDateUTC(now),
		Now:          formatTimeUTC(now),
		CoreMemories: sortedCore,
		DailyLogs:    sortedLogs,
	}

	return []nori.ChatMessage{
		{Role: nori.RoleSystem, Content: DreamCore()},
		{Role: nori.RoleUser, Content: mustMarshalJSON(payload)},
	}
}

func buildStaticSystemPrompt(surface nori.Surface, core string) string {
	var parts []string

	identity := strings.TrimSpace(surface.Identity)
	if identity == "" {
		identity = "You are Nori, a helpful, sharp, and reliable AI assistant."
	}
	parts = append(parts, identity)
	parts = append(parts, core)

	if sk := strings.TrimSpace(surface.SurfaceKnowledge); sk != "" {
		parts = append(parts, "## Surface Knowledge\n"+sk)
	}

	if fmtBlock := buildFormattingSection(surface.Formatting); fmtBlock != "" {
		parts = append(parts, fmtBlock)
	}

	parts = append(parts, SoulAndVoice())
	return strings.Join(parts, "\n\n")
}

func buildFormattingSection(cfg nori.FormattingConfig) string {
	custom := strings.TrimSpace(cfg.FormatInstructions)
	if !cfg.SupportsCards && custom == "" {
		return ""
	}

	var lines []string
	lines = append(lines, "## Surface Formatting")
	if cfg.SupportsCards {
		threshold := cfg.MaxInlineWords
		if threshold <= 0 {
			threshold = 200
		}
		lines = append(lines, fmt.Sprintf(
			"- This surface supports structured cards. Keep lookups, confirmations, and short lists under %d words inline with short paragraphs or bullets—no card wrapper.",
			threshold,
		))
		lines = append(lines, fmt.Sprintf(
			"- For substantial write-ups (%d+ words or tables) or copyable drafts, lead with a natural 2–3 sentence summary outside the card, then wrap the full structured deliverable inside `<card title=\"Clear Short Title\">...</card>`.",
			threshold,
		))
	}
	if custom != "" {
		lines = append(lines, custom)
	}
	return strings.Join(lines, "\n")
}

func buildConversationDynamicContext(in ConversationPromptInput, audience nori.Audience) string {
	var b strings.Builder
	b.WriteString("## Runtime Context\n")
	fmt.Fprintf(&b, "- now_utc: %s\n", formatTimeUTC(in.Now))
	fmt.Fprintf(&b, "- audience: %s\n", audience)
	if in.Scope.NamespaceID != "" {
		fmt.Fprintf(&b, "- namespace_id: %s\n", in.Scope.NamespaceID)
	}
	if in.Scope.AgentID != "" {
		fmt.Fprintf(&b, "- agent_id: %s\n", in.Scope.AgentID)
	}
	if in.Scope.ConversationID != "" {
		fmt.Fprintf(&b, "- conversation_id: %s\n", in.Scope.ConversationID)
	}
	if in.Scope.ActorID != "" {
		fmt.Fprintf(&b, "- actor_id: %s\n", in.Scope.ActorID)
	}
	if in.Scope.ActorName != "" {
		fmt.Fprintf(&b, "- actor_name: %s\n", in.Scope.ActorName)
	}
	if in.ModelName != "" {
		fmt.Fprintf(&b, "- model: %s\n", in.ModelName)
	}
	if len(in.Surface.Capabilities) > 0 {
		caps := make([]string, len(in.Surface.Capabilities))
		copy(caps, in.Surface.Capabilities)
		sort.Strings(caps)
		fmt.Fprintf(&b, "- capabilities: %s\n", strings.Join(caps, ", "))
	}

	coreMemories := filterAndSortCoreMemories(in.CoreMemories, audience, in.Scope.ActorID)
	if len(coreMemories) > 0 {
		b.WriteString("\n## Core Memories\n")
		for _, m := range coreMemories {
			section := ""
			if m.Section != "" {
				section = " [" + m.Section + "]"
			}
			fmt.Fprintf(&b, "- (%s | %s | about=%s%s): %s\n", m.ID, m.Visibility, m.About, section, m.Content)
		}
	}

	dailyLogs := filterAndSortDailyLogs(in.DailyLogs, audience, in.Scope.ActorID)
	if len(dailyLogs) > 0 {
		b.WriteString("\n## Recent Daily Logs\n")
		for _, d := range dailyLogs {
			fmt.Fprintf(&b, "- (%s | %s | %s): %s\n", d.Date, d.Visibility, d.Section, d.Content)
		}
	}

	if in.WorkingMemory != nil && (strings.TrimSpace(in.WorkingMemory.Gist) != "" || len(in.WorkingMemory.Items) > 0) {
		b.WriteString("\n## Working Memory\n")
		if g := strings.TrimSpace(in.WorkingMemory.Gist); g != "" {
			fmt.Fprintf(&b, "Gist: %s\n", g)
		}
		if len(in.WorkingMemory.Items) > 0 {
			items := make([]nori.WorkingSummaryItem, len(in.WorkingMemory.Items))
			copy(items, in.WorkingMemory.Items)
			sort.Slice(items, func(i, j int) bool {
				return items[i].ID < items[j].ID
			})
			for _, item := range items {
				fmt.Fprintf(&b, "- (%s | input=%s): %s (quote: %q)\n", item.ID, item.SourceInputID, item.Text, item.Quote)
			}
		}
	}

	if len(in.ActiveTasks) > 0 {
		tasks := make([]nori.TaskRun, len(in.ActiveTasks))
		copy(tasks, in.ActiveTasks)
		sort.Slice(tasks, func(i, j int) bool {
			if !tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
				return tasks[i].CreatedAt.Before(tasks[j].CreatedAt)
			}
			return tasks[i].ID < tasks[j].ID
		})
		b.WriteString("\n## Task Records\n")
		for _, t := range tasks {
			fmt.Fprintf(&b, "- %s\n", mustMarshalJSON(t))
		}
	}

	writeEnabledSkillsSection(&b, in.Skills)
	writeAdvisoryContextSection(&b, in.AdvisoryContext)

	return strings.TrimRight(b.String(), "\n")
}

func buildTaskDynamicContext(in TaskPromptInput, audience nori.Audience) string {
	var b strings.Builder
	b.WriteString("## Task Context\n")
	fmt.Fprintf(&b, "- now_utc: %s\n", formatTimeUTC(in.Now))
	fmt.Fprintf(&b, "- task_id: %s\n", in.Task.ID)
	fmt.Fprintf(&b, "- status: %s\n", in.Task.Status)
	fmt.Fprintf(&b, "- step: %d\n", in.Task.Step)
	fmt.Fprintf(&b, "- tainted: %t\n", in.Task.Tainted)
	fmt.Fprintf(&b, "- audience: %s\n", audience)
	if in.Task.Origin.ActorID != "" {
		fmt.Fprintf(&b, "- actor_id: %s\n", in.Task.Origin.ActorID)
	}
	if in.Task.Origin.ActorName != "" {
		fmt.Fprintf(&b, "- actor_name: %s\n", in.Task.Origin.ActorName)
	}
	if in.Task.BudgetUSD > 0 {
		fmt.Fprintf(&b, "- budget_usd: %.4f (spent: %.4f)\n", in.Task.BudgetUSD, in.Task.SpentUSD)
	}
	if len(in.Surface.Capabilities) > 0 {
		caps := make([]string, len(in.Surface.Capabilities))
		copy(caps, in.Surface.Capabilities)
		sort.Strings(caps)
		fmt.Fprintf(&b, "- capabilities: %s\n", strings.Join(caps, ", "))
	}

	if len(in.Task.Attachments) > 0 {
		atts := make([]nori.AttachmentMeta, len(in.Task.Attachments))
		copy(atts, in.Task.Attachments)
		sort.Slice(atts, func(i, j int) bool {
			return atts[i].ID < atts[j].ID
		})
		b.WriteString("\n## Attachments (Untrusted Metadata)\n")
		for _, a := range atts {
			fmt.Fprintf(&b, "- id=%s name=%q content_type=%s size_bytes=%d\n", a.ID, a.Name, a.ContentType, a.SizeBytes)
		}
	}

	if len(in.Task.PendingCommands) > 0 {
		b.WriteString("\n## Pending Task Commands\n")
		for _, c := range in.Task.PendingCommands {
			fmt.Fprintf(&b, "- %s\n", mustMarshalJSON(c))
		}
	}

	coreMemories := filterAndSortCoreMemories(in.CoreMemories, audience, in.Task.Origin.ActorID)
	if len(coreMemories) > 0 {
		b.WriteString("\n## Core Memories\n")
		for _, m := range coreMemories {
			section := ""
			if m.Section != "" {
				section = " [" + m.Section + "]"
			}
			fmt.Fprintf(&b, "- (%s | %s | about=%s%s): %s\n", m.ID, m.Visibility, m.About, section, m.Content)
		}
	}

	writeEnabledSkillsSection(&b, in.Skills)
	if len(in.CapabilityCatalog) > 0 {
		caps := make([]CapabilityCatalogEntry, len(in.CapabilityCatalog))
		copy(caps, in.CapabilityCatalog)
		sort.Slice(caps, func(i, j int) bool {
			return caps[i].Name < caps[j].Name
		})
		b.WriteString("\n## Loadable Capabilities (call capability_load)\n")
		for _, c := range caps {
			status := "load first"
			if c.Loaded {
				status = "loaded"
			}
			if c.Title != "" {
				fmt.Fprintf(&b, "- %s (%s): %s\n", c.Name, c.Title, status)
			} else {
				fmt.Fprintf(&b, "- %s: %s\n", c.Name, status)
			}
		}
	}
	writeAdvisoryContextSection(&b, in.AdvisoryContext)
	return strings.TrimRight(b.String(), "\n")
}

func writeAdvisoryContextSection(b *strings.Builder, advisory map[string]json.RawMessage) {
	if len(advisory) == 0 {
		return
	}
	keys := make([]string, 0, len(advisory))
	for k := range advisory {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("\n## Advisory Context\n")
	for _, k := range keys {
		fmt.Fprintf(b, "- %s: %s\n", k, canonicalizeJSON(advisory[k]))
	}
}

func writeEnabledSkillsSection(b *strings.Builder, skills []nori.Skill) {
	var enabled []nori.Skill
	for _, s := range skills {
		if s.Enabled {
			enabled = append(enabled, s)
		}
	}
	if len(enabled) == 0 {
		return
	}
	sort.Slice(enabled, func(i, j int) bool {
		return enabled[i].Slug < enabled[j].Slug
	})
	b.WriteString("\n## Available Skills\n")
	for _, s := range enabled {
		fmt.Fprintf(b, "- /%s (%s): %s\n", s.Slug, s.Name, s.Description)
	}
}

func filterAndSortCoreMemories(memories []nori.CoreMemory, audience nori.Audience, actorID string) []nori.CoreMemory {
	filtered := make([]nori.CoreMemory, 0, len(memories))
	for _, m := range memories {
		if m.Visibility == nori.VisibilityActorPrivate {
			if audience == nori.AudienceShared {
				continue
			}
			if actorID == "" || m.SourceActorID == "" || m.SourceActorID != actorID {
				continue
			}
		}
		filtered = append(filtered, m)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Visibility != filtered[j].Visibility {
			return filtered[i].Visibility < filtered[j].Visibility
		}
		if filtered[i].About != filtered[j].About {
			return filtered[i].About < filtered[j].About
		}
		if filtered[i].Section != filtered[j].Section {
			return filtered[i].Section < filtered[j].Section
		}
		return filtered[i].ID < filtered[j].ID
	})
	return filtered
}

func filterAndSortDailyLogs(logs []nori.DailyLogEntry, audience nori.Audience, actorID string) []nori.DailyLogEntry {
	filtered := make([]nori.DailyLogEntry, 0, len(logs))
	for _, d := range logs {
		if d.Visibility == nori.VisibilityActorPrivate {
			if audience == nori.AudienceShared {
				continue
			}
			if actorID == "" || d.SourceActorID == "" || d.SourceActorID != actorID {
				continue
			}
		}
		filtered = append(filtered, d)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Date != filtered[j].Date {
			return filtered[i].Date < filtered[j].Date
		}
		if !filtered[i].CreatedAt.Equal(filtered[j].CreatedAt) {
			return filtered[i].CreatedAt.Before(filtered[j].CreatedAt)
		}
		return filtered[i].ID < filtered[j].ID
	})
	return filtered
}

// sanitizeMessageName returns raw only when it strictly matches OpenAI's
// ChatMessage.Name pattern ^[A-Za-z0-9_-]{1,64}$; otherwise returns empty string.
func sanitizeMessageName(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > 64 {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '-' {
			return ""
		}
	}
	return raw
}

func hasCurrentInput(in nori.Input) bool {
	return in.ID != "" || in.Text != "" || len(in.Attachments) > 0 || in.Kind != ""
}

func formatIntroInput(in nori.Input) string {
	instruction := strings.TrimSpace(in.Text)
	if instruction == "" {
		instruction = "Introduce yourself briefly and warmly on this first visit, then ask how you can help."
	}
	return "[system: first-visit introduction — internal instruction, not typed by the user]\n" + instruction
}

func sanitizeReactionEmoji(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c < 0x20 || c == 0x7f {
			continue
		}
		if b.Len() >= 32 {
			break
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

func formatReactionInput(in nori.Input, audience nori.Audience) string {
	var meta struct {
		ReactionMessageID string `json:"reaction_message_id"`
		Emoji             string `json:"emoji"`
		Excerpt           string `json:"excerpt"`
	}
	if len(bytes.TrimSpace(in.Metadata)) > 0 {
		_ = json.Unmarshal(in.Metadata, &meta)
	}
	msgID := strings.TrimSpace(meta.ReactionMessageID)
	emoji := sanitizeReactionEmoji(meta.Emoji)
	excerpt := strings.TrimSpace(meta.Excerpt)

	var prefix string
	if audience == nori.AudienceShared {
		if label := speakerLabel(in.ActorName, in.ActorID); label != "" {
			prefix = fmt.Sprintf("[%s] ", label)
		}
	}

	if emoji != "" && msgID != "" {
		if excerpt != "" {
			return fmt.Sprintf(
				"%s[User reacted %q to your message %s: %q] — reply briefly only if helpful, otherwise reply with empty text and no tool calls.",
				prefix, emoji, msgID, excerpt,
			)
		}
		return fmt.Sprintf(
			"%s[User reacted %q to your message %s] — reply briefly only if helpful, otherwise reply with empty text and no tool calls.",
			prefix, emoji, msgID,
		)
	}

	fallback := strings.TrimSpace(in.Text)
	if fallback == "" {
		fallback = "emoji reaction"
	}
	if len(fallback) > 160 {
		fallback = fallback[:160]
	}
	return fmt.Sprintf(
		"%s[User reacted: %q] — reply briefly only if helpful, otherwise reply with empty text and no tool calls.",
		prefix, fallback,
	)
}

func formatCurrentInput(in nori.Input, audience nori.Audience) string {
	var b strings.Builder
	if in.Kind != "" && in.Kind != "user" {
		fmt.Fprintf(&b, "[input_kind=%s]\n", in.Kind)
	}
	if audience == nori.AudienceShared {
		if label := speakerLabel(in.ActorName, in.ActorID); label != "" {
			fmt.Fprintf(&b, "[%s]: ", label)
		}
	}
	b.WriteString(in.Text)
	if len(in.Attachments) > 0 {
		atts := make([]nori.AttachmentMeta, len(in.Attachments))
		copy(atts, in.Attachments)
		sort.Slice(atts, func(i, j int) bool {
			return atts[i].ID < atts[j].ID
		})
		b.WriteString("\n\n[attachments_metadata]")
		for _, a := range atts {
			fmt.Fprintf(&b, "\n- id=%s name=%q content_type=%s size_bytes=%d", a.ID, a.Name, a.ContentType, a.SizeBytes)
		}
	}
	return b.String()
}

func speakerLabel(name, id string) string {
	name = strings.TrimSpace(name)
	id = strings.TrimSpace(id)
	switch {
	case name != "" && id != "":
		return fmt.Sprintf("%s (%s)", name, id)
	case name != "":
		return name
	default:
		return id
	}
}

func resolveAudience(explicit nori.Audience, scope nori.Scope) nori.Audience {
	if explicit.Valid() {
		return explicit
	}
	return scope.EffectiveAudience()
}

func formatTimeUTC(t time.Time) string {
	if t.IsZero() {
		return "1970-01-01T00:00:00Z"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatDateUTC(t time.Time) string {
	if t.IsZero() {
		return "1970-01-01"
	}
	return t.UTC().Format("2006-01-02")
}

func canonicalizeJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "null"
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return string(trimmed)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return string(trimmed)
	}
	return string(out)
}

func mustMarshalJSON(v any) string {
	out, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(out)
}
