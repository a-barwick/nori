package memory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const (
	MaxMemoryFallbackTerms = 16
)

// MemoryEnglishStopwords matches Postgres's default English stopword set closely
// so Memstore and Postgres extract the same salient tokens for search scoring
// and forget tombstone signatures.
var MemoryEnglishStopwords = map[string]struct{}{
	"a": {}, "about": {}, "above": {}, "after": {}, "again": {}, "against": {}, "all": {}, "am": {}, "an": {},
	"and": {}, "any": {}, "are": {}, "as": {}, "at": {}, "be": {}, "because": {}, "been": {}, "before": {},
	"being": {}, "below": {}, "between": {}, "both": {}, "but": {}, "by": {}, "can": {}, "did": {}, "do": {},
	"does": {}, "doing": {}, "don": {}, "down": {}, "during": {}, "each": {}, "few": {}, "for": {}, "from": {},
	"further": {}, "had": {}, "has": {}, "have": {}, "having": {}, "he": {}, "her": {}, "here": {}, "hers": {},
	"herself": {}, "him": {}, "himself": {}, "his": {}, "how": {}, "i": {}, "if": {}, "in": {}, "into": {},
	"is": {}, "it": {}, "its": {}, "itself": {}, "just": {}, "me": {}, "more": {}, "most": {}, "my": {},
	"myself": {}, "no": {}, "nor": {}, "not": {}, "now": {}, "of": {}, "off": {}, "on": {}, "once": {},
	"only": {}, "or": {}, "other": {}, "our": {}, "ours": {}, "ourselves": {}, "out": {}, "over": {}, "own": {},
	"s": {}, "same": {}, "she": {}, "should": {}, "so": {}, "some": {}, "such": {}, "t": {}, "than": {},
	"that": {}, "the": {}, "their": {}, "theirs": {}, "them": {}, "themselves": {}, "then": {}, "there": {},
	"these": {}, "they": {}, "this": {}, "those": {}, "through": {}, "to": {}, "too": {}, "under": {},
	"until": {}, "up": {}, "very": {}, "was": {}, "we": {}, "were": {}, "what": {}, "when": {}, "where": {},
	"which": {}, "while": {}, "who": {}, "whom": {}, "why": {}, "will": {}, "with": {}, "you": {}, "your": {},
	"yours": {}, "yourself": {}, "yourselves": {},
}

// genericConversationalTerms are high-frequency conversational filler tokens
// that should not by themselves satisfy a disjunctive fallback match.
var genericConversationalTerms = map[string]struct{}{
	"actually": {}, "already": {}, "also": {}, "always": {}, "am": {}, "anyone": {}, "anything": {},
	"around": {}, "ask": {}, "asked": {}, "back": {}, "check": {}, "could": {}, "day": {}, "days": {},
	"done": {}, "earlier": {}, "everyone": {}, "everything": {}, "first": {}, "forget": {}, "gave": {},
	"get": {}, "getting": {}, "give": {}, "go": {}, "going": {}, "good": {}, "got": {}, "great": {},
	"hello": {}, "help": {}, "hey": {}, "hi": {}, "know": {}, "last": {}, "later": {}, "left": {},
	"like": {}, "little": {}, "long": {}, "look": {}, "made": {}, "make": {}, "many": {}, "maybe": {},
	"might": {}, "month": {}, "months": {}, "much": {}, "must": {}, "need": {}, "never": {}, "next": {},
	"nice": {}, "one": {}, "please": {}, "pm": {}, "pretty": {}, "probably": {}, "question": {},
	"quick": {}, "really": {}, "recall": {}, "remember": {}, "right": {}, "said": {}, "say": {},
	"someone": {}, "something": {}, "still": {}, "sure": {}, "take": {}, "tell": {}, "thank": {},
	"thanks": {}, "thing": {}, "things": {}, "think": {}, "time": {}, "today": {}, "told": {},
	"tomorrow": {}, "tonight": {}, "took": {}, "two": {}, "want": {}, "week": {}, "weeks": {},
	"well": {}, "work": {}, "working": {}, "would": {}, "year": {}, "years": {}, "yesterday": {},
}

// genericRelationStems are stemmed common preference/statement verbs that must
// never trigger a tombstone match on their own (e.g. "prefers dark mode" vs "prefers tea").
var genericRelationStems = map[string]struct{}{
	"user": {}, "prefer": {}, "lik": {}, "like": {}, "dislik": {}, "dislike": {},
	"lov": {}, "love": {}, "hat": {}, "hate": {}, "want": {}, "need": {}, "us": {}, "use": {},
	"work": {}, "liv": {}, "live": {}, "hav": {}, "have": {}, "said": {}, "say": {},
	"told": {}, "tell": {}, "not": {}, "note": {}, "mention": {}, "plan": {}, "start": {},
	"keep": {}, "mak": {}, "make": {}, "get": {}, "go": {}, "know": {}, "think": {}, "run": {},
	"current": {}, "alway": {}, "never": {}, "regular": {}, "often": {}, "usual": {},
	"try": {}, "tri": {}, "evaluat": {}, "evalu": {}, "consid": {}, "discuss": {},
}

// TokenizeMemoryEnglish extracts stemmed, non-stopword lowercase English tokens.
func TokenizeMemoryEnglish(s string) []string {
	lower := strings.ToLower(s)
	var out []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		word := buf.String()
		buf.Reset()
		if _, stop := MemoryEnglishStopwords[word]; stop {
			return
		}
		stem := StemMemoryToken(word)
		if stem != "" {
			out = append(out, stem)
		}
	}
	for _, r := range lower {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

// StemMemoryToken applies lightweight English stemming matching legacy Nori's
// English index tokenizer.
func StemMemoryToken(w string) string {
	if len(w) <= 2 || strings.Contains(w, "_") {
		return w
	}
	for _, r := range w {
		if unicode.IsDigit(r) {
			return w
		}
	}
	if strings.HasSuffix(w, "ies") && len(w) > 4 {
		return w[:len(w)-3] + "i"
	}
	if strings.HasSuffix(w, "sses") && len(w) > 5 {
		return w[:len(w)-2]
	}
	if strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us") && !strings.HasSuffix(w, "is") && len(w) > 3 {
		w = w[:len(w)-1]
	}
	switch {
	case strings.HasSuffix(w, "ing") && len(w) > 5:
		base := w[:len(w)-3]
		if len(base) >= 2 && base[len(base)-1] == base[len(base)-2] && !isMemoryVowel(base[len(base)-1]) {
			base = base[:len(base)-1]
		}
		return base
	case strings.HasSuffix(w, "ed") && len(w) > 4:
		base := w[:len(w)-2]
		if len(base) >= 2 && base[len(base)-1] == base[len(base)-2] && !isMemoryVowel(base[len(base)-1]) {
			base = base[:len(base)-1]
		}
		return base
	case strings.HasSuffix(w, "ion") && len(w) > 5 && (w[len(w)-4] == 't' || w[len(w)-4] == 's'):
		return w[:len(w)-3]
	case strings.HasSuffix(w, "ment") && len(w) > 6:
		return w[:len(w)-4]
	case strings.HasSuffix(w, "ness") && len(w) > 6:
		return w[:len(w)-4]
	case strings.HasSuffix(w, "ly") && len(w) > 4:
		return w[:len(w)-2]
	case strings.HasSuffix(w, "y") && len(w) > 3 && !isMemoryVowel(w[len(w)-2]):
		return w[:len(w)-1] + "i"
	case strings.HasSuffix(w, "e") && len(w) > 4 && !isMemoryVowel(w[len(w)-2]):
		return w[:len(w)-1]
	}
	return w
}

func isMemoryVowel(b byte) bool {
	switch b {
	case 'a', 'e', 'i', 'o', 'u':
		return true
	default:
		return false
	}
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func isAllASCII(s string, pred func(byte) bool) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !pred(s[i]) {
			return false
		}
	}
	return true
}

func isDateOrdinal(tok string) bool {
	if len(tok) < 3 || len(tok) > 4 {
		return false
	}
	suf := tok[len(tok)-2:]
	if suf != "st" && suf != "nd" && suf != "rd" && suf != "th" {
		return false
	}
	return isAllASCII(tok[:len(tok)-2], isASCIIDigit)
}

func isGenericFallbackToken(tok string) bool {
	if _, ok := genericConversationalTerms[tok]; ok {
		return true
	}
	return isDateOrdinal(tok)
}

func isDistinctiveSingleTerm(tok string) bool {
	if len(tok) >= 5 {
		return true
	}
	for i := 0; i < len(tok); i++ {
		if isASCIIDigit(tok[i]) || tok[i] == '_' {
			return true
		}
	}
	return false
}

// MemoryFallbackTerms extracts sanitized, deduplicated tokens for disjunctive search matching.
func MemoryFallbackTerms(raw string) (allTerms, specificTerms, distinctiveTerms []string) {
	lower := strings.ToLower(raw)
	seen := make(map[string]struct{}, 16)
	var buf strings.Builder

	flush := func() {
		if buf.Len() == 0 {
			return
		}
		tok := buf.String()
		buf.Reset()
		if len(allTerms) >= MaxMemoryFallbackTerms {
			return
		}
		if len(tok) < 2 {
			return
		}
		if _, stop := MemoryEnglishStopwords[tok]; stop {
			return
		}
		if len(tok) <= 2 && isAllASCII(tok, isASCIIDigit) {
			return
		}
		if _, dup := seen[tok]; dup {
			return
		}
		seen[tok] = struct{}{}
		allTerms = append(allTerms, tok)
		if !isGenericFallbackToken(tok) {
			specificTerms = append(specificTerms, tok)
			if isDistinctiveSingleTerm(tok) {
				distinctiveTerms = append(distinctiveTerms, tok)
			}
		}
	}

	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return allTerms, specificTerms, distinctiveTerms
}

// NormalizeSourceInputID canonicalizes an input or message ID for tombstone comparison.
// Empty IDs and the "ui" sentinel return "".
func NormalizeSourceInputID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || id == "ui" {
		return ""
	}
	id = strings.TrimSuffix(id, "-user")
	id = strings.TrimSuffix(id, "-assistant")
	if id == "" || id == "ui" {
		return ""
	}
	return id
}

func normalizeMemoryMatchText(s string) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func memoryTextHash(s string) string {
	norm := normalizeMemoryMatchText(s)
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:16])
}

func extractNormalizedPhrases(texts ...string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(s string, minLen int) {
		norm := normalizeMemoryMatchText(s)
		if len(norm) < minLen {
			return
		}
		if _, dup := seen[norm]; dup {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	seps := []string{"; ", ", and ", ", but ", " — ", " - "}
	for _, raw := range texts {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		// Keep short full facts/quotes (>= 2 chars) so short memories like "Uses Go" match reliably.
		add(trimmed, 2)
		for _, line := range strings.Split(trimmed, "\n") {
			for _, sent := range splitSentences(line) {
				add(sent, 2)
				for _, sep := range seps {
					if strings.Contains(sent, sep) {
						for _, part := range strings.Split(sent, sep) {
							add(part, 4)
						}
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func extractTombstoneTokens(text, about string) (tokens, specific []string) {
	aboutClean := strings.TrimSpace(about)
	if strings.EqualFold(aboutClean, "the user") || strings.EqualFold(aboutClean, "user") {
		aboutClean = ""
	}
	aboutSet := map[string]struct{}{}
	for _, tok := range TokenizeMemoryEnglish(aboutClean) {
		if tok != "" && tok != "user" {
			aboutSet[tok] = struct{}{}
		}
	}

	combined := text
	if aboutClean != "" {
		combined = aboutClean + " " + text
	}
	seen := map[string]struct{}{}
	for _, tok := range TokenizeMemoryEnglish(combined) {
		if len(tok) < 2 || tok == "user" {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
	}
	slices.Sort(tokens)

	for _, tok := range tokens {
		if _, generic := genericRelationStems[tok]; generic {
			continue
		}
		// If the fact has other non-generic tokens besides the About subject name,
		// exclude the subject name alone from specific tokens so forgetting
		// "Maya hates broccoli" never matches "Maya started soccer".
		if _, isAbout := aboutSet[tok]; isAbout && len(tokens) > len(aboutSet)+1 {
			continue
		}
		specific = append(specific, tok)
	}
	if len(specific) == 0 {
		for _, tok := range tokens {
			if _, generic := genericRelationStems[tok]; !generic {
				specific = append(specific, tok)
			}
		}
	}
	slices.Sort(specific)
	return tokens, specific
}

// NewMemoryTombstoneFromCore builds a durable tombstone for a forgotten Core Memory.
func NewMemoryTombstoneFromCore(m nori.CoreMemory, now time.Time) nori.MemoryTombstone {
	tokens, specific := extractTombstoneTokens(m.Content, m.About)
	textHash := memoryTextHash(m.Content)
	about := strings.TrimSpace(m.About)
	if strings.EqualFold(about, "the user") {
		about = ""
	}
	idSeed := "core:" + m.ID + ":" + textHash
	sum := sha256.Sum256([]byte(idSeed))
	return nori.MemoryTombstone{
		ID:             "tomb_" + hex.EncodeToString(sum[:8]),
		NamespaceID:    m.NamespaceID,
		AgentID:        m.AgentID,
		Visibility:     m.Visibility,
		SourceActorID:  m.SourceActorID,
		MemoryID:       strings.TrimSpace(m.ID),
		SourceInputID:  NormalizeSourceInputID(m.SourceInputID),
		SourceLayer:    nori.MemoryLayerCore,
		About:          about,
		TextHash:       textHash,
		Tokens:         tokens,
		SpecificTokens: specific,
		Phrases:        extractNormalizedPhrases(m.Content, m.Quote),
		CreatedAt:      now.UTC(),
	}
}

// NewMemoryTombstoneFromLog builds a durable tombstone for a forgotten Daily Log entry.
func NewMemoryTombstoneFromLog(date string, e nori.DailyLogEntry, now time.Time) nori.MemoryTombstone {
	tokens, specific := extractTombstoneTokens(e.Content, e.About)
	textHash := memoryTextHash(e.Content)
	about := strings.TrimSpace(e.About)
	if strings.EqualFold(about, "the user") {
		about = ""
	}
	memID := ""
	if strings.HasPrefix(e.ID, "demote_") {
		memID = strings.TrimPrefix(e.ID, "demote_")
	}
	idSeed := "log:" + date + ":" + e.ID + ":" + textHash
	sum := sha256.Sum256([]byte(idSeed))
	return nori.MemoryTombstone{
		ID:             "tomb_" + hex.EncodeToString(sum[:8]),
		NamespaceID:    e.NamespaceID,
		AgentID:        e.AgentID,
		Visibility:     e.Visibility,
		SourceActorID:  e.SourceActorID,
		MemoryID:       memID,
		LogDate:        strings.TrimSpace(date),
		LogEntryID:     strings.TrimSpace(e.ID),
		SourceInputID:  NormalizeSourceInputID(e.SourceInputID),
		SourceLayer:    nori.MemoryLayerDailyLog,
		About:          about,
		TextHash:       textHash,
		Tokens:         tokens,
		SpecificTokens: specific,
		Phrases:        extractNormalizedPhrases(e.Content, e.Quote),
		CreatedAt:      now.UTC(),
	}
}

// MatchesTombstone reports whether a candidate fact, log entry, or prose clause
// matches tombstone t while preserving unrelated facts on multi-fact turns.
func MatchesTombstone(t nori.MemoryTombstone, candID, candSourceInputID, candText, candAbout string) bool {
	if t.MemoryID != "" && candID != "" {
		if candID == t.MemoryID || candID == "demote_"+t.MemoryID || strings.HasPrefix(candID, "demote_"+t.MemoryID+"_") {
			return true
		}
	}
	candText = strings.TrimSpace(candText)
	if candText == "" {
		return false
	}
	// Exact normalized hash and exact normalized phrase matches ALWAYS run before
	// token/specific-token checks so short facts and verbatim source quotes match reliably.
	if t.TextHash != "" && memoryTextHash(candText) == t.TextHash {
		return true
	}
	normCand := normalizeMemoryMatchText(candText)
	if normCand != "" && len(t.Phrases) > 0 {
		for _, phrase := range t.Phrases {
			if len(phrase) >= 2 && normCand == phrase {
				return true
			}
		}
	}

	candCombined := candText
	if a := strings.TrimSpace(candAbout); a != "" && !strings.EqualFold(a, "the user") && !strings.EqualFold(a, "user") {
		candCombined = a + " " + candText
	}
	candTokList := TokenizeMemoryEnglish(candCombined)
	if len(candTokList) == 0 {
		return false
	}
	candSet := make(map[string]struct{}, len(candTokList))
	for _, tok := range candTokList {
		if len(tok) >= 2 && tok != "user" {
			candSet[tok] = struct{}{}
		}
	}
	if len(candSet) == 0 {
		return false
	}

	normCandSource := NormalizeSourceInputID(candSourceInputID)
	sameSource := t.SourceInputID != "" && normCandSource != "" && t.SourceInputID == normCandSource

	if matchesTokenSignature(t.Tokens, t.SpecificTokens, sameSource, candSet) {
		return true
	}

	// Also match paraphrases of stored verbatim Quote / clause phrases without diluting
	// Content's token coverage ratio.
	for _, phrase := range t.Phrases {
		if len(phrase) < 4 {
			continue
		}
		pToks, pSpec := extractTombstoneTokens(phrase, t.About)
		if matchesTokenSignature(pToks, pSpec, sameSource, candSet) {
			return true
		}
	}
	return false
}

func matchesTokenSignature(tokens, specific []string, sameSource bool, candSet map[string]struct{}) bool {
	if len(tokens) == 0 || len(specific) == 0 {
		return false
	}
	sharedAll := 0
	for _, tok := range tokens {
		if _, ok := candSet[tok]; ok {
			sharedAll++
		}
	}
	if sharedAll == 0 {
		return false
	}

	sharedSpecific := 0
	for _, tok := range specific {
		if _, ok := candSet[tok]; ok {
			sharedSpecific++
		}
	}
	if sharedSpecific == 0 {
		return false
	}

	if sameSource {
		// Same source turn: require >= 2 shared tokens (with >= 1 specific), OR
		// for very short 1-2 token facts require >= 1 specific token match.
		// Reliably catches paraphrases while preserving unrelated facts on multi-fact turns.
		if sharedAll >= 2 {
			return true
		}
		if len(tokens) <= 2 && sharedSpecific >= 1 {
			return true
		}
		return false
	}

	// Cross-turn or missing/ui source: apply stricter overlap thresholds to avoid
	// false positives on unrelated facts that share only a single common word.
	if len(tokens) == 1 {
		return sharedSpecific == 1
	}
	if len(tokens) == 2 && len(specific) == 1 && sharedSpecific == 1 && isDistinctiveSingleTerm(specific[0]) {
		return true
	}
	if sharedAll < 2 {
		return false
	}
	candSpecificCount := 0
	for tok := range candSet {
		if _, g1 := genericRelationStems[tok]; g1 {
			continue
		}
		if _, g2 := genericConversationalTerms[tok]; g2 {
			continue
		}
		candSpecificCount++
	}
	tombCoverage := float64(sharedAll) / float64(len(tokens))
	candCoverage := float64(sharedAll) / float64(len(candSet))
	if tombCoverage >= 0.45 || candCoverage >= 0.60 {
		return true
	}
	if sharedSpecific >= 2 && len(specific) > 0 && candSpecificCount > 0 {
		tombSpecCov := float64(sharedSpecific) / float64(len(specific))
		candSpecCov := float64(sharedSpecific) / float64(candSpecificCount)
		return tombSpecCov >= 0.45 || candSpecCov >= 0.60
	}
	return false
}

// MatchesDailyLogEntry reports whether a Daily Log entry matches tombstone t.
// Daily-log identity matching strictly requires BOTH LogDate AND LogEntryID so
// forgetting an entry on one date never deletes a same-ID entry on another date.
func MatchesDailyLogEntry(t nori.MemoryTombstone, e nori.DailyLogEntry) bool {
	if t.LogDate != "" && t.LogEntryID != "" && e.Date == t.LogDate && e.ID == t.LogEntryID {
		return true
	}
	if MatchesTombstone(t, e.ID, e.SourceInputID, e.Content, e.About) {
		return true
	}
	if q := strings.TrimSpace(e.Quote); q != "" {
		return MatchesTombstone(t, "", e.SourceInputID, q, e.About)
	}
	return false
}

// MatchesWorkingSummaryItem reports whether a Working Memory item matches tombstone t.
func MatchesWorkingSummaryItem(t nori.MemoryTombstone, item nori.WorkingSummaryItem) bool {
	text := strings.TrimSpace(item.Quote)
	if body := strings.TrimSpace(item.Text); body != "" {
		if text != "" {
			text = text + " " + body
		} else {
			text = body
		}
	}
	return MatchesTombstone(t, "", item.SourceInputID, text, "")
}

// MatchesAnyTombstone reports whether any tombstone in tombstones matches the candidate.
func MatchesAnyTombstone(tombstones []nori.MemoryTombstone, candID, candSourceInputID, candText, candAbout string) bool {
	for _, tomb := range tombstones {
		if MatchesTombstone(tomb, candID, candSourceInputID, candText, candAbout) {
			return true
		}
	}
	return false
}

// ScrubForgottenSentences removes sentences or clauses from prose summaries
// (such as Working Memory gist) that match any tombstone, while keeping
// unrelated sentences and clauses intact.
func ScrubForgottenSentences(text string, tombstones []nori.MemoryTombstone) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || len(tombstones) == 0 || !textMayMatchAnyTombstone(trimmed, tombstones) {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	keptLines := make([]string, 0, len(lines))
	changed := false
	for _, line := range lines {
		sentences := splitSentences(line)
		kept := make([]string, 0, len(sentences))
		for _, sent := range sentences {
			s := strings.TrimSpace(sent)
			if s == "" {
				continue
			}
			scrubbed, sentChanged := scrubSentenceOrClauses(s, tombstones)
			if sentChanged {
				changed = true
			}
			if scrubbed != "" {
				kept = append(kept, scrubbed)
			}
		}
		if len(kept) > 0 {
			keptLines = append(keptLines, strings.Join(kept, " "))
		}
	}
	if !changed {
		return trimmed
	}
	return strings.TrimSpace(strings.Join(keptLines, "\n"))
}

func scrubSentenceOrClauses(sent string, tombstones []nori.MemoryTombstone) (string, bool) {
	seps := []string{"; ", ", and ", ", but ", " — ", " - "}
	for _, sep := range seps {
		if !strings.Contains(sent, sep) {
			continue
		}
		parts := strings.Split(sent, sep)
		if len(parts) < 2 {
			continue
		}
		matchedAny := false
		var kept []string
		for _, part := range parts {
			if MatchesAnyTombstone(tombstones, "", "", part, "") {
				matchedAny = true
				continue
			}
			if p := strings.TrimSpace(part); p != "" {
				kept = append(kept, p)
			}
		}
		if matchedAny {
			if len(kept) == 0 {
				return "", true
			}
			return strings.Join(kept, sep), true
		}
	}
	if MatchesAnyTombstone(tombstones, "", "", sent, "") {
		return "", true
	}
	return sent, false
}

// RedactForgottenSpans replaces matched forgotten clauses or sentences in text
// with nori.ForgottenRedactionPlaceholder at prompt-build time, preserving
// unrelated clauses on multi-fact turns and leaving stored history untouched.
func RedactForgottenSpans(text, sourceInputID string, tombstones []nori.MemoryTombstone) (string, bool) {
	if strings.TrimSpace(text) == "" || len(tombstones) == 0 {
		return text, false
	}
	if !textMayMatchAnyTombstone(text, tombstones) {
		return text, false
	}

	lines := strings.Split(text, "\n")
	outLines := make([]string, len(lines))
	anyChanged := false
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			outLines[i] = line
			continue
		}
		sentences := splitSentences(line)
		outSents := make([]string, 0, len(sentences))
		lineChanged := false
		for _, sent := range sentences {
			if strings.TrimSpace(sent) == "" {
				continue
			}
			redactedSent, sentChanged := redactSentenceOrClauses(sent, sourceInputID, tombstones)
			if sentChanged {
				lineChanged = true
			}
			outSents = append(outSents, redactedSent)
		}
		if lineChanged {
			outLines[i] = strings.Join(outSents, " ")
			anyChanged = true
		} else if MatchesAnyTombstone(tombstones, "", sourceInputID, line, "") {
			outLines[i] = nori.ForgottenRedactionPlaceholder
			anyChanged = true
		} else {
			outLines[i] = line
		}
	}
	if !anyChanged {
		return text, false
	}
	return strings.Join(outLines, "\n"), true
}

// RedactForgottenJSON recursively redacts forgotten spans inside all string values
// of a JSON document, returning the updated JSON bytes and whether any value changed.
func RedactForgottenJSON(raw json.RawMessage, sourceInputID string, tombstones []nori.MemoryTombstone) (json.RawMessage, bool) {
	if len(raw) == 0 || len(tombstones) == 0 {
		return raw, false
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return raw, false
	}
	redacted, changed := redactJSONValue(decoded, sourceInputID, tombstones)
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(redacted)
	if err != nil {
		return raw, false
	}
	return out, true
}

// RedactForgottenTextOrJSON redacts structured JSON payloads in place when text is
// a valid JSON object/array (preserving valid JSON structure for tool outputs) and
// otherwise applies plain-text RedactForgottenSpans.
func RedactForgottenTextOrJSON(text, sourceInputID string, tombstones []nori.MemoryTombstone) (string, bool) {
	if strings.TrimSpace(text) == "" || len(tombstones) == 0 {
		return text, false
	}
	trimmed := strings.TrimSpace(text)
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
		if redacted, changed := RedactForgottenJSON(json.RawMessage(trimmed), sourceInputID, tombstones); changed {
			return string(redacted), true
		}
		return text, false
	}
	return RedactForgottenSpans(text, sourceInputID, tombstones)
}

func redactJSONValue(v any, sourceInputID string, tombstones []nori.MemoryTombstone) (any, bool) {
	switch val := v.(type) {
	case string:
		redacted, changed := RedactForgottenSpans(val, sourceInputID, tombstones)
		return redacted, changed
	case []any:
		anyChanged := false
		out := make([]any, len(val))
		for i, elem := range val {
			r, ch := redactJSONValue(elem, sourceInputID, tombstones)
			if ch {
				anyChanged = true
			}
			out[i] = r
		}
		if !anyChanged {
			return v, false
		}
		return out, true
	case map[string]any:
		anyChanged := false
		out := make(map[string]any, len(val))
		for k, elem := range val {
			r, ch := redactJSONValue(elem, sourceInputID, tombstones)
			if ch {
				anyChanged = true
			}
			out[k] = r
		}
		if !anyChanged {
			return v, false
		}
		return out, true
	default:
		return v, false
	}
}

func textMayMatchAnyTombstone(text string, tombstones []nori.MemoryTombstone) bool {
	normText := normalizeMemoryMatchText(text)
	textHash := memoryTextHash(text)
	toks := TokenizeMemoryEnglish(text)
	set := make(map[string]struct{}, len(toks))
	for _, tok := range toks {
		set[tok] = struct{}{}
	}
	for _, tomb := range tombstones {
		// Exact hash check always runs before specific-token gating.
		if tomb.TextHash != "" && textHash != "" && tomb.TextHash == textHash {
			return true
		}
		// Never early-skip a short/generic-token tombstone that has no SpecificTokens.
		if len(tomb.SpecificTokens) == 0 {
			return true
		}
		for _, st := range tomb.SpecificTokens {
			if _, ok := set[st]; ok {
				return true
			}
		}
		for _, phrase := range tomb.Phrases {
			if len(phrase) >= 2 && normText != "" && strings.Contains(normText, phrase) {
				return true
			}
			if len(phrase) >= 4 {
				_, pSpec := extractTombstoneTokens(phrase, tomb.About)
				for _, st := range pSpec {
					if _, ok := set[st]; ok {
						return true
					}
				}
			}
		}
	}
	return false
}

func redactSentenceOrClauses(sent, sourceInputID string, tombstones []nori.MemoryTombstone) (string, bool) {
	seps := []string{"; ", ", and ", ", but ", " — ", " - ", " and "}
	for _, sep := range seps {
		if !strings.Contains(sent, sep) {
			continue
		}
		parts := strings.Split(sent, sep)
		if len(parts) < 2 {
			continue
		}
		matchedAny := false
		allMatched := true
		out := make([]string, len(parts))
		for i, part := range parts {
			if MatchesAnyTombstone(tombstones, "", sourceInputID, part, "") {
				out[i] = nori.ForgottenRedactionPlaceholder
				matchedAny = true
			} else {
				out[i] = part
				allMatched = false
			}
		}
		if matchedAny && !allMatched {
			return strings.Join(out, sep), true
		}
		if allMatched {
			return nori.ForgottenRedactionPlaceholder, true
		}
	}
	if MatchesAnyTombstone(tombstones, "", sourceInputID, sent, "") {
		return nori.ForgottenRedactionPlaceholder, true
	}
	return sent, false
}

func splitSentences(line string) []string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c != '.' && c != '!' && c != '?' {
			continue
		}
		// Require whitespace after punctuation (or end of string) so decimals/domains aren't split.
		if i+1 < len(trimmed) && !unicode.IsSpace(rune(trimmed[i+1])) {
			continue
		}
		seg := strings.TrimSpace(trimmed[start : i+1])
		if seg != "" {
			out = append(out, seg)
		}
		j := i + 1
		for j < len(trimmed) && unicode.IsSpace(rune(trimmed[j])) {
			j++
		}
		start = j
		i = j - 1
	}
	if start < len(trimmed) {
		if tail := strings.TrimSpace(trimmed[start:]); tail != "" {
			out = append(out, tail)
		}
	}
	return out
}

// ScrubWorkingMemory returns a copy of wm with forgotten items dismissed and
// forgotten sentences/clauses removed from Gist.
func ScrubWorkingMemory(wm *nori.WorkingMemory, tombstones []nori.MemoryTombstone) (*nori.WorkingMemory, bool) {
	if wm == nil || len(tombstones) == 0 {
		return wm, false
	}
	cp := *wm
	cp.Items = slices.Clone(wm.Items)
	cp.DismissedItemIDs = slices.Clone(wm.DismissedItemIDs)
	changed := false

	if len(cp.Items) > 0 {
		kept := make([]nori.WorkingSummaryItem, 0, len(cp.Items))
		for _, item := range cp.Items {
			matched := false
			for _, tomb := range tombstones {
				if MatchesWorkingSummaryItem(tomb, item) {
					matched = true
					break
				}
			}
			if matched {
				changed = true
				if item.ID != "" && !slices.Contains(cp.DismissedItemIDs, item.ID) {
					cp.DismissedItemIDs = append(cp.DismissedItemIDs, item.ID)
				}
			} else {
				kept = append(kept, item)
			}
		}
		if changed {
			cp.Items = kept
		}
	}

	if strings.TrimSpace(cp.Gist) != "" {
		scrubbed := ScrubForgottenSentences(cp.Gist, tombstones)
		if scrubbed != strings.TrimSpace(cp.Gist) {
			cp.Gist = scrubbed
			changed = true
		}
	}

	if !changed {
		return wm, false
	}
	cp.ByteSize = WorkingMemoryBytes(cp)
	cp.MaxBytes = MaxWorkingMemoryBytes
	cp.CoreBudgetBytes = MaxCoreMemoryBytes
	return &cp, true
}

func tombstoneAppliesToRecord(tomb nori.MemoryTombstone, recVis nori.Visibility, recActor string) bool {
	if tomb.Visibility == nori.VisibilityActorPrivate {
		if recVis != nori.VisibilityActorPrivate {
			return false
		}
		return tomb.SourceActorID != "" && recActor == tomb.SourceActorID
	}
	// Shared tombstone applies to shared records (and same-actor records if applicable).
	if recVis == nori.VisibilityAgentShared {
		return true
	}
	return tomb.SourceActorID != "" && recActor == tomb.SourceActorID
}

func tombstoneAppliesToWorkingMemory(tomb nori.MemoryTombstone, wmRec store.Record, conv *nori.Conversation) bool {
	if conv != nil {
		if tomb.Visibility == nori.VisibilityActorPrivate {
			if conv.Audience != nori.AudiencePrivate {
				return false
			}
			return conv.OwnerActorID == "" || conv.OwnerActorID == tomb.SourceActorID
		}
		// Shared tombstone: scrub shared conversations, or the originating author's private conversation.
		if conv.Audience == nori.AudienceShared {
			return true
		}
		return tomb.SourceActorID != "" && conv.OwnerActorID == tomb.SourceActorID
	}
	// Standalone Working Memory without a persisted Conversation record.
	if tomb.Visibility == nori.VisibilityActorPrivate {
		return wmRec.SourceActorID == "" || wmRec.SourceActorID == tomb.SourceActorID
	}
	return true
}

// cascadeForgetTx atomically persists durable tombstones and scrubs matching
// Daily Log entries and Working Memory items/gist within matching visibility boundaries.
func (s *Service) cascadeForgetTx(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	tombstones []nori.MemoryTombstone,
	skipDailyLogScan bool,
	now time.Time,
) error {
	if len(tombstones) == 0 {
		return nil
	}

	// 1. Persist durable tombstones with matching visibility and actor provenance.
	for _, tomb := range tombstones {
		if tomb.ID == "" {
			continue
		}
		vis := tomb.Visibility
		if vis == "" {
			vis = DefaultVisibility(scope.EffectiveAudience())
		}
		tomb.NamespaceID = scope.NamespaceID
		tomb.AgentID = scope.AgentID
		tomb.Visibility = vis
		if tomb.CreatedAt.IsZero() {
			tomb.CreatedAt = now
		}
		payload, err := json.Marshal(tomb)
		if err != nil {
			return fmt.Errorf("memory: encode tombstone %q: %w", tomb.ID, err)
		}
		if _, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindMemoryTombstone,
			Key:           tomb.ID,
			Visibility:    vis,
			SourceActorID: tomb.SourceActorID,
			Payload:       payload,
			CreatedAt:     tomb.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{}); err != nil {
			return err
		}
	}

	// 2. Scan visible Daily Log entries and delete matching entries within visibility boundaries.
	if !skipDailyLogScan {
		logRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindDailyLog})
		if err != nil {
			return err
		}
		for _, rec := range logRecs {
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
			matched := false
			for _, tomb := range tombstones {
				if !tombstoneAppliesToRecord(tomb, entry.Visibility, entry.SourceActorID) {
					continue
				}
				if MatchesDailyLogEntry(tomb, entry) {
					matched = true
					break
				}
			}
			if matched {
				if err := tx.DeleteRecord(ctx, store.KindDailyLog, rec.Key, rec.Revision); err != nil {
					return err
				}
			}
		}
	}

	// 3. Cascade into Working Memory records respecting conversation ownership/audience boundaries.
	wmRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindWorkingMemory})
	if err != nil {
		return err
	}
	if len(wmRecs) == 0 {
		return nil
	}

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
		if len(applicable) == 0 {
			continue
		}

		scrubbed, changed := ScrubWorkingMemory(&wm, applicable)
		if !changed || scrubbed == nil {
			continue
		}
		scrubbed.Revision = wmRec.Revision + 1
		scrubbed.UpdatedAt = now
		payload, err := json.Marshal(scrubbed)
		if err != nil {
			return fmt.Errorf("memory: encode scrubbed working memory %q: %w", wm.ConversationID, err)
		}
		if _, err := tx.PutRecord(ctx, store.Record{
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			Kind:          store.KindWorkingMemory,
			Key:           wmRec.Key,
			Visibility:    wmRec.Visibility,
			SourceActorID: wmRec.SourceActorID,
			Payload:       payload,
			CreatedAt:     wmRec.CreatedAt,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: wmRec.Revision}); err != nil {
			return err
		}
	}

	return nil
}

// clearMatchingTombstonesTx removes matching forget tombstones in the same
// visibility/actor partition when an authorized caller explicitly re-remembers
// or promotes a fact. For shared tombstones, only the original tombstone author
// or an admin may clear it (another actor saving a related fact never undoes
// the original author's Forget).
func (s *Service) clearMatchingTombstonesTx(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	vis nori.Visibility,
	owner string,
	content string,
	about string,
) error {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindMemoryTombstone})
	if err != nil {
		return err
	}
	for _, rec := range recs {
		var tomb nori.MemoryTombstone
		if err := json.Unmarshal(rec.Payload, &tomb); err != nil {
			continue
		}
		if tomb.Visibility == "" {
			tomb.Visibility = rec.Visibility
		}
		if tomb.SourceActorID == "" {
			tomb.SourceActorID = rec.SourceActorID
		}
		if tomb.Visibility != vis {
			continue
		}
		if vis == nori.VisibilityActorPrivate {
			if tomb.SourceActorID != owner {
				continue
			}
		} else if !scope.IsAdmin {
			if tomb.SourceActorID == "" || scope.ActorID == "" || tomb.SourceActorID != scope.ActorID {
				continue
			}
		}
		if MatchesTombstone(tomb, "", "", content, about) {
			if err := tx.DeleteRecord(ctx, store.KindMemoryTombstone, rec.Key, rec.Revision); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) listMemoryTombstonesTx(ctx context.Context, tx store.Tx, aud nori.Audience, txScope nori.Scope) ([]nori.MemoryTombstone, error) {
	recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindMemoryTombstone})
	if err != nil {
		return nil, err
	}
	out := make([]nori.MemoryTombstone, 0, len(recs))
	for _, rec := range recs {
		var tomb nori.MemoryTombstone
		if err := json.Unmarshal(rec.Payload, &tomb); err != nil {
			return nil, fmt.Errorf("memory: decode memory tombstone %q: %w", rec.Key, err)
		}
		if tomb.Visibility == "" {
			tomb.Visibility = rec.Visibility
		}
		if tomb.SourceActorID == "" {
			tomb.SourceActorID = rec.SourceActorID
		}
		if aud == nori.AudienceShared && tomb.Visibility != nori.VisibilityAgentShared {
			continue
		}
		if aud == nori.AudiencePrivate && tomb.Visibility == nori.VisibilityActorPrivate && !txScope.IsAdmin && tomb.SourceActorID != txScope.ActorID {
			continue
		}
		out = append(out, tomb)
	}
	slices.SortFunc(out, func(a, b nori.MemoryTombstone) int {
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.Before(b.CreatedAt) {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// ListMemoryTombstones returns audience-visible durable MemoryTombstone records
// in deterministic (CreatedAt, ID) order. Actor-private tombstones never leak
// into shared audiences or to other actors.
func (s *Service) ListMemoryTombstones(ctx context.Context, scope nori.Scope, audience nori.Audience) ([]nori.MemoryTombstone, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	aud, err := normalizeAudience(scope, audience)
	if err != nil {
		return nil, err
	}
	txScope := scope
	txScope.Audience = aud
	if aud == nori.AudienceShared {
		txScope.IsAdmin = false
	}

	var out []nori.MemoryTombstone
	err = s.store.WithTx(ctx, txScope, func(tx store.Tx) error {
		var txErr error
		out, txErr = s.listMemoryTombstonesTx(ctx, tx, aud, txScope)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
