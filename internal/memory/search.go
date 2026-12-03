package memory

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const (
	defaultMemorySearchLimit = 10
	maxMemorySearchLimit     = 50
	maxMemorySearchQuery     = 400
	maxMemorySnippetBytes    = 400
)

// SearchMemories performs an audience-safe, deterministic search across Core Memory,
// Daily Logs, and Working Memory layers using stemmed token and phrase scoring.
// layer may be "", "all", "core", "daily_log" (or alias "log"), or "working".
func (s *Service) SearchMemories(
	ctx context.Context,
	scope nori.Scope,
	audience nori.Audience,
	query string,
	layer string,
	limit int,
) ([]nori.MemorySearchHit, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nil, err
	}
	q := strings.TrimSpace(query)
	if q == "" || len(q) > maxMemorySearchQuery {
		return nil, fmt.Errorf("%w: search query must be 1-%d bytes", nori.ErrInvalidID, maxMemorySearchQuery)
	}

	normLayer := strings.ToLower(strings.TrimSpace(layer))
	switch normLayer {
	case "", "all":
		normLayer = ""
	case nori.MemoryLayerCore:
		normLayer = nori.MemoryLayerCore
	case nori.MemoryLayerDailyLog, "log":
		normLayer = nori.MemoryLayerDailyLog
	case nori.MemoryLayerWorking:
		normLayer = nori.MemoryLayerWorking
	default:
		return nil, fmt.Errorf("%w: invalid memory search layer %q", nori.ErrInvalidID, layer)
	}

	if limit <= 0 {
		limit = defaultMemorySearchLimit
	}
	if limit > maxMemorySearchLimit {
		limit = maxMemorySearchLimit
	}

	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	qSpec := buildSearchQuerySpec(q)
	hits := make([]nori.MemorySearchHit, 0)

	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		tombstones, err := s.listMemoryTombstonesTx(ctx, tx, aud, txScope)
		if err != nil {
			return err
		}

		// 1. Layer 1: Core Memory
		if normLayer == "" || normLayer == nori.MemoryLayerCore {
			recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
			if err != nil {
				return err
			}
			for _, rec := range recs {
				var mem nori.CoreMemory
				if err := json.Unmarshal(rec.Payload, &mem); err != nil {
					continue
				}
				mem.Revision = rec.Revision
				if mem.Visibility == "" {
					mem.Visibility = rec.Visibility
				}
				if mem.SourceActorID == "" {
					mem.SourceActorID = rec.SourceActorID
				}
				if !canReadMemoryRecord(aud, txScope, mem.Visibility, mem.SourceActorID) {
					continue
				}
				docText := joinNonEmpty(" ", mem.About, mem.Section, mem.Content)
				score, ok := scoreMemoryDocument(qSpec, docText, 1.25)
				if !ok {
					continue
				}
				if mem.Pinned {
					score += 0.15
				}
				hits = append(hits, nori.MemorySearchHit{
					Layer:         nori.MemoryLayerCore,
					ID:            mem.ID,
					MemoryID:      mem.ID,
					About:         mem.About,
					Section:       mem.Section,
					Content:       mem.Content,
					Snippet:       buildMemorySnippet(mem.Content, qSpec),
					Pinned:        mem.Pinned,
					Visibility:    mem.Visibility,
					SourceActorID: mem.SourceActorID,
					SourceInputID: mem.SourceInputID,
					Score:         roundScore(score),
					CreatedAt:     mem.CreatedAt,
					UpdatedAt:     mem.UpdatedAt,
				})
			}
		}

		// 2. Layer 2: Daily Logs
		if normLayer == "" || normLayer == nori.MemoryLayerDailyLog {
			recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindDailyLog})
			if err != nil {
				return err
			}
			for _, rec := range recs {
				var entry nori.DailyLogEntry
				if err := json.Unmarshal(rec.Payload, &entry); err != nil {
					continue
				}
				if entry.Visibility == "" {
					entry.Visibility = rec.Visibility
				}
				if entry.SourceActorID == "" {
					entry.SourceActorID = rec.SourceActorID
				}
				if !canReadMemoryRecord(aud, txScope, entry.Visibility, entry.SourceActorID) {
					continue
				}
				suppressed := false
				for _, tomb := range tombstones {
					if tombstoneAppliesToRecord(tomb, entry.Visibility, entry.SourceActorID) && MatchesDailyLogEntry(tomb, entry) {
						suppressed = true
						break
					}
				}
				if suppressed {
					continue
				}
				docText := joinNonEmpty(" ", entry.Date, entry.About, entry.Section, entry.Content)
				score, ok := scoreMemoryDocument(qSpec, docText, 1.0)
				if !ok {
					continue
				}
				updatedAt := entry.UpdatedAt
				if updatedAt.IsZero() {
					updatedAt = entry.CreatedAt
				}
				hits = append(hits, nori.MemorySearchHit{
					Layer:         nori.MemoryLayerDailyLog,
					ID:            entry.ID,
					Date:          entry.Date,
					EntryID:       entry.ID,
					About:         entry.About,
					Section:       entry.Section,
					Content:       entry.Content,
					Snippet:       buildMemorySnippet(entry.Content, qSpec),
					Visibility:    entry.Visibility,
					SourceActorID: entry.SourceActorID,
					SourceInputID: entry.SourceInputID,
					SourceTaskID:  entry.SourceTaskID,
					Score:         roundScore(score),
					CreatedAt:     entry.CreatedAt,
					UpdatedAt:     updatedAt,
				})
			}
		}

		// 3. Layer 3: Working Memory (items + gist, strictly gated by conversation audience/ownership)
		if normLayer == "" || normLayer == nori.MemoryLayerWorking {
			wmRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindWorkingMemory})
			if err != nil {
				return err
			}
			if len(wmRecs) > 0 {
				convByID := make(map[string]nori.Conversation)
				convRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindConversation})
				if err != nil {
					return err
				}
				for _, rec := range convRecs {
					var conv nori.Conversation
					if err := json.Unmarshal(rec.Payload, &conv); err == nil {
						convByID[conv.ID] = conv
					}
				}

				for _, wmRec := range wmRecs {
					var wm nori.WorkingMemory
					if err := json.Unmarshal(wmRec.Payload, &wm); err != nil {
						continue
					}
					if wm.ConversationID == "" {
						wm.ConversationID = wmRec.Key
					}
					if !canReadWorkingMemoryRecord(aud, txScope, wmRec, convByID) {
						continue
					}
					if len(tombstones) > 0 {
						var convPtr *nori.Conversation
						if c, ok := convByID[wm.ConversationID]; ok {
							cc := c
							convPtr = &cc
						}
						applicable := make([]nori.MemoryTombstone, 0, len(tombstones))
						for _, tomb := range tombstones {
							if tombstoneAppliesToWorkingMemory(tomb, wmRec, convPtr) {
								applicable = append(applicable, tomb)
							}
						}
						if len(applicable) > 0 {
							if scrubbed, _ := ScrubWorkingMemory(&wm, applicable); scrubbed != nil {
								wm = *scrubbed
							}
						}
					}
					vis := nori.VisibilityAgentShared
					if c, ok := convByID[wm.ConversationID]; ok && c.Audience == nori.AudiencePrivate {
						vis = nori.VisibilityActorPrivate
					}

					for _, item := range wm.Items {
						content := strings.TrimSpace(item.Text)
						if content == "" {
							content = strings.TrimSpace(item.Quote)
						}
						if content == "" {
							continue
						}
						docText := joinNonEmpty(" ", item.Kind, item.Text, item.Quote)
						score, ok := scoreMemoryDocument(qSpec, docText, 0.95)
						if !ok {
							continue
						}
						hits = append(hits, nori.MemorySearchHit{
							Layer:          nori.MemoryLayerWorking,
							ID:             item.ID,
							ConversationID: wm.ConversationID,
							ItemID:         item.ID,
							Section:        item.Kind,
							Content:        content,
							Snippet:        buildMemorySnippet(content, qSpec),
							Visibility:     vis,
							SourceActorID:  item.SourceActorID,
							SourceInputID:  item.SourceInputID,
							Score:          roundScore(score),
							CreatedAt:      wmRec.CreatedAt,
							UpdatedAt:      wmRec.UpdatedAt,
						})
					}

					if gist := strings.TrimSpace(wm.Gist); gist != "" {
						if score, ok := scoreMemoryDocument(qSpec, gist, 0.90); ok {
							hits = append(hits, nori.MemorySearchHit{
								Layer:          nori.MemoryLayerWorking,
								ID:             wm.ConversationID,
								ConversationID: wm.ConversationID,
								Section:        "gist",
								Content:        gist,
								Snippet:        buildMemorySnippet(gist, qSpec),
								Visibility:     vis,
								SourceActorID:  wmRec.SourceActorID,
								Score:          roundScore(score),
								CreatedAt:      wmRec.CreatedAt,
								UpdatedAt:      wmRec.UpdatedAt,
							})
						}
					}
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	slices.SortFunc(hits, func(a, b nori.MemorySearchHit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			if a.UpdatedAt.After(b.UpdatedAt) {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.Layer, b.Layer); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Date, b.Date); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func canReadMemoryRecord(aud nori.Audience, txScope nori.Scope, vis nori.Visibility, sourceActorID string) bool {
	if aud == nori.AudienceShared {
		return vis == nori.VisibilityAgentShared
	}
	if vis == nori.VisibilityActorPrivate && !txScope.IsAdmin && sourceActorID != txScope.ActorID {
		return false
	}
	return true
}

func canReadWorkingMemoryRecord(aud nori.Audience, txScope nori.Scope, wmRec store.Record, convByID map[string]nori.Conversation) bool {
	if conv, ok := convByID[wmRec.Key]; ok {
		if aud == nori.AudienceShared {
			return conv.Audience == nori.AudienceShared
		}
		if conv.Audience == nori.AudiencePrivate && !txScope.IsAdmin {
			return conv.OwnerActorID != "" && txScope.ActorID != "" && conv.OwnerActorID == txScope.ActorID
		}
		return true
	}
	// Standalone Working Memory without a persisted Conversation record.
	if aud == nori.AudienceShared {
		return wmRec.SourceActorID == ""
	}
	if txScope.IsAdmin {
		return true
	}
	return wmRec.SourceActorID == "" || wmRec.SourceActorID == txScope.ActorID
}

type searchQuerySpec struct {
	rawLower         string
	stems            []string
	specificStems    map[string]struct{}
	distinctiveStems map[string]struct{}
	rawTokens        []string
}

func buildSearchQuerySpec(query string) searchQuerySpec {
	rawLower := strings.ToLower(strings.TrimSpace(query))
	allTerms, specificTerms, distinctiveTerms := MemoryFallbackTerms(rawLower)

	seenStem := map[string]struct{}{}
	var stems []string
	for _, tok := range TokenizeMemoryEnglish(rawLower) {
		if tok == "" {
			continue
		}
		if _, dup := seenStem[tok]; dup {
			continue
		}
		seenStem[tok] = struct{}{}
		stems = append(stems, tok)
	}

	specificStems := make(map[string]struct{}, len(specificTerms))
	for _, t := range specificTerms {
		if st := StemMemoryToken(t); st != "" {
			specificStems[st] = struct{}{}
		}
	}
	distinctiveStems := make(map[string]struct{}, len(distinctiveTerms))
	for _, t := range distinctiveTerms {
		if st := StemMemoryToken(t); st != "" {
			distinctiveStems[st] = struct{}{}
		}
	}

	// Fallback if query was only very short or stopword tokens (e.g. "go", "ai").
	rawTokens := allTerms
	if len(rawTokens) == 0 {
		for _, f := range strings.Fields(rawLower) {
			if f != "" {
				rawTokens = append(rawTokens, f)
			}
		}
	}
	if len(stems) == 0 {
		for _, rt := range rawTokens {
			stems = append(stems, rt)
			specificStems[rt] = struct{}{}
			distinctiveStems[rt] = struct{}{}
		}
	}

	return searchQuerySpec{
		rawLower:         rawLower,
		stems:            stems,
		specificStems:    specificStems,
		distinctiveStems: distinctiveStems,
		rawTokens:        rawTokens,
	}
}

func scoreMemoryDocument(q searchQuerySpec, doc string, layerMultiplier float64) (float64, bool) {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return 0, false
	}
	lowerDoc := strings.ToLower(doc)
	exactPhrase := q.rawLower != "" && strings.Contains(lowerDoc, q.rawLower)

	docStems := TokenizeMemoryEnglish(doc)
	stemCounts := make(map[string]int, len(docStems))
	for _, st := range docStems {
		stemCounts[st]++
	}

	matchedAll := 0
	matchedSpecific := 0
	matchedDistinctive := 0
	tfSum := 0.0

	for _, qs := range q.stems {
		cnt := stemCounts[qs]
		if cnt == 0 && len(qs) >= 2 && strings.Contains(lowerDoc, qs) {
			cnt = 1
		}
		if cnt > 0 {
			matchedAll++
			tfSum += 1.0 + math.Log(float64(cnt))
			if _, ok := q.specificStems[qs]; ok {
				matchedSpecific++
			}
			if _, ok := q.distinctiveStems[qs]; ok {
				matchedDistinctive++
			}
		}
	}

	if !exactPhrase {
		if matchedAll == 0 {
			return 0, false
		}
		// Apply noise floor:
		// - Strict AND (all query stems matched) always passes.
		// - Multi-term partial match requires >= 2 matched terms and >= 1 specific term.
		// - Single-term match on a multi-term query requires a distinctive specific term.
		allMatched := len(q.stems) > 0 && matchedAll == len(q.stems)
		if !allMatched {
			if len(q.stems) >= 2 {
				if matchedAll >= 2 {
					if len(q.specificStems) > 0 && matchedSpecific < 1 {
						return 0, false
					}
				} else {
					if matchedDistinctive < 1 {
						return 0, false
					}
				}
			}
		}
	}

	docLenNorm := math.Sqrt(float64(max(len(docStems), 1)))
	lexRank := tfSum / docLenNorm
	if exactPhrase && lexRank < 0.5 {
		lexRank = 0.5
	}

	coverage := 1.0
	if len(q.stems) > 0 {
		coverage = float64(matchedAll) / float64(len(q.stems))
	}

	score := lexRank * (0.5 + 0.5*coverage)
	if len(q.stems) > 0 && matchedAll == len(q.stems) {
		score *= 1.5
	}
	if exactPhrase {
		score += 2.0
	}
	score *= layerMultiplier
	return score, score > 0
}

func buildMemorySnippet(text string, q searchQuerySpec) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxMemorySnippetBytes {
		return text
	}
	pos := -1
	if q.rawLower != "" {
		pos = findCaseInsensitiveOrigByteOffset(text, q.rawLower)
	}
	if pos < 0 {
		for _, tok := range q.rawTokens {
			if idx := findCaseInsensitiveOrigByteOffset(text, tok); idx >= 0 {
				pos = idx
				break
			}
		}
	}
	if pos <= 80 {
		return clipUTF8(text, maxMemorySnippetBytes)
	}
	start := pos - 80
	if start >= len(text) {
		start = len(text) - 1
	}
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	clipped := clipUTF8(text[start:], maxMemorySnippetBytes-3)
	return "…" + clipped
}

func findCaseInsensitiveOrigByteOffset(text, lowerNeedle string) int {
	if lowerNeedle == "" || text == "" {
		return -1
	}
	var lowerBuf strings.Builder
	lowerBuf.Grow(len(text))
	origOffsets := make([]int, 0, len(text))
	for origPos, r := range text {
		folded := strings.ToLower(string(r))
		lowerBuf.WriteString(folded)
		for range len(folded) {
			origOffsets = append(origOffsets, origPos)
		}
	}
	idx := strings.Index(lowerBuf.String(), lowerNeedle)
	if idx < 0 || idx >= len(origOffsets) {
		return -1
	}
	return origOffsets[idx]
}

func clipUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := maxBytes - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, sep)
}

func roundScore(v float64) float64 {
	return math.Round(v*10000) / 10000
}
