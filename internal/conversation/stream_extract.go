package conversation

import (
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/a-barwick/nori/pkg/nori"
)

func skipJSONWhitespace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// scanJSONStringEnd expects s[0] == '"' and returns the index of the matching
// closing quote and closed=true, or (len(s), false) if the string is incomplete.
func scanJSONStringEnd(s string) (int, bool) {
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i, true
		}
	}
	return len(s), false
}

// hasStrictRoutingTopLevelKeys verifies that raw is a single JSON object whose
// top-level keys are strictly "actions" and "text", each appearing exactly once.
// Go's encoding/json accepts duplicate object keys (last-wins), which would
// diverge from streaming partial inspection if left unchecked.
func hasStrictRoutingTopLevelKeys(raw string) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return false
	}
	seenActions := false
	seenText := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := keyTok.(string)
		if !ok {
			return false
		}
		switch key {
		case "actions":
			if seenActions {
				return false
			}
			seenActions = true
		case "text":
			if seenText {
				return false
			}
			seenText = true
		default:
			return false
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return false
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	return seenActions && seenText
}

// scanJSONArrayEnd expects s[0] == '[' and scans a JSON array value, tracking
// nested brackets/braces and string escapes. It returns (closeIdx, true, true)
// when the matching ']' is present, (len(s), false, true) when the array is
// still incomplete, or (0, false, false) on mismatched delimiters.
func scanJSONArrayEnd(s string) (int, bool, bool) {
	if len(s) == 0 || s[0] != '[' {
		return 0, false, false
	}
	stack := []byte{']'}
	inString := false
	escaped := false
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '[':
			stack = append(stack, ']')
		case '{':
			stack = append(stack, '}')
		case ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != ch {
				return 0, false, false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return i, true, true
			}
		}
	}
	return len(s), false, true
}

// actionFreeStructuredPartial parses a partial or complete structured routing
// JSON object (`{"actions":[],"text":"..."}`) strictly at top level. It returns
// (partialText, true) only when:
//   - "actions" has been seen at most once and is confirmed empty (`[]`),
//   - "text" has been seen at most once and has decoded non-empty content, and
//   - no unknown, duplicate, or trailing top-level key appears anywhere in raw.
func actionFreeStructuredPartial(raw string) (string, bool) {
	text, _, ok := extractStructuredPartial(raw, true)
	return text, ok
}

// structuredTextPartial parses a partial or complete structured routing JSON
// object (`{"actions":[...],"text":"..."}` or `{"text":"...","actions":[...]}`)
// strictly at top level for trusted turns, allowing "text" to stream even when
// "actions" is non-empty. It returns (partialText, hasActions, ok) and still
// rejects unknown, duplicate, malformed, or trailing top-level keys.
func structuredTextPartial(raw string) (string, bool, bool) {
	return extractStructuredPartial(raw, false)
}

func extractStructuredPartial(raw string, requireEmptyActions bool) (string, bool, bool) {
	i := skipJSONWhitespace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return "", false, false
	}
	i++

	seenActions := false
	actionsEmpty := false
	hasActions := false
	seenText := false
	textVal := ""
	textOK := false

	for {
		i = skipJSONWhitespace(raw, i)
		if i >= len(raw) {
			break
		}
		if raw[i] == '}' {
			if skipJSONWhitespace(raw, i+1) != len(raw) {
				return "", false, false
			}
			break
		}
		if raw[i] != '"' {
			return "", false, false
		}
		keyEnd, keyClosed := scanJSONStringEnd(raw[i:])
		if !keyClosed {
			break
		}
		var key string
		if err := json.Unmarshal([]byte(raw[i:i+keyEnd+1]), &key); err != nil {
			return "", false, false
		}
		i += keyEnd + 1
		if key != "actions" && key != "text" {
			return "", false, false
		}
		if (key == "actions" && seenActions) || (key == "text" && seenText) {
			return "", false, false
		}

		i = skipJSONWhitespace(raw, i)
		if i >= len(raw) {
			break
		}
		if raw[i] != ':' {
			return "", false, false
		}
		i = skipJSONWhitespace(raw, i+1)
		if i >= len(raw) {
			break
		}

		if key == "actions" {
			seenActions = true
			if raw[i] != '[' {
				return "", false, false
			}
			next := skipJSONWhitespace(raw, i+1)
			if next >= len(raw) {
				if !requireEmptyActions {
					hasActions = true
				}
				break
			}
			if raw[next] == ']' {
				actionsEmpty = true
				i = next + 1
			} else if requireEmptyActions {
				return "", false, false
			} else {
				hasActions = true
				arrEnd, arrClosed, arrValid := scanJSONArrayEnd(raw[i:])
				if !arrValid {
					return "", false, false
				}
				if !arrClosed {
					break
				}
				i += arrEnd + 1
			}
		} else {
			seenText = true
			if raw[i] != '"' {
				return "", false, false
			}
			textVal, textOK = decodePartialJSONString(raw[i:])
			valEnd, valClosed := scanJSONStringEnd(raw[i:])
			if !valClosed {
				break
			}
			i += valEnd + 1
		}

		i = skipJSONWhitespace(raw, i)
		if i >= len(raw) {
			break
		}
		if raw[i] == ',' {
			if seenActions && seenText {
				// Any third top-level field must be either duplicate or unknown.
				return "", false, false
			}
			i++
			continue
		}
		if raw[i] == '}' {
			if skipJSONWhitespace(raw, i+1) != len(raw) {
				return "", false, false
			}
			break
		}
		return "", false, false
	}

	if (requireEmptyActions && !actionsEmpty) || !textOK {
		return "", false, false
	}
	return textVal, hasActions, true
}

// isRoutingJSONPrefix reports whether raw (already starting at '{') could still
// be a strict routing JSON envelope (`{"actions":...,"text":...}`).
func isRoutingJSONPrefix(raw string) bool {
	i := skipJSONWhitespace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return false
	}
	i = skipJSONWhitespace(raw, i+1)
	if i >= len(raw) {
		return true
	}
	if raw[i] != '"' {
		return false
	}
	end, closed := scanJSONStringEnd(raw[i:])
	if !closed {
		partial := raw[i+1:]
		return strings.HasPrefix("actions", partial) || strings.HasPrefix("text", partial)
	}
	var key string
	if err := json.Unmarshal([]byte(raw[i:i+end+1]), &key); err != nil {
		return false
	}
	return key == "actions" || key == "text"
}

func decodePartialJSONString(s string) (string, bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if ch == '"' {
			return b.String(), true
		}
		if ch == '\\' {
			if i+1 >= len(s) {
				break
			}
			next := s[i+1]
			switch next {
			case '"', '\\', '/':
				b.WriteByte(next)
				i++
			case 'b':
				b.WriteByte('\b')
				i++
			case 'f':
				b.WriteByte('\f')
				i++
			case 'n':
				b.WriteByte('\n')
				i++
			case 'r':
				b.WriteByte('\r')
				i++
			case 't':
				b.WriteByte('\t')
				i++
			case 'u':
				if i+6 > len(s) {
					return b.String(), b.Len() > 0
				}
				u1, err := strconv.ParseUint(s[i+2:i+6], 16, 16)
				if err != nil {
					return b.String(), b.Len() > 0
				}
				r1 := rune(u1)
				if utf16.IsSurrogate(r1) {
					if r1 >= 0xD800 && r1 <= 0xDBFF {
						// High surrogate: wait for the trailing low surrogate \uXXXX.
						if i+12 > len(s) {
							return b.String(), b.Len() > 0
						}
						if s[i+6] == '\\' && s[i+7] == 'u' {
							if u2, err2 := strconv.ParseUint(s[i+8:i+12], 16, 16); err2 == nil {
								r2 := rune(u2)
								if r2 >= 0xDC00 && r2 <= 0xDFFF {
									b.WriteRune(utf16.DecodeRune(r1, r2))
									i += 11
									continue
								}
							}
						}
					}
					b.WriteRune(utf8.RuneError)
					i += 5
					continue
				}
				b.WriteRune(r1)
				i += 5
			default:
				return b.String(), b.Len() > 0
			}
			continue
		}
		if ch < utf8.RuneSelf {
			b.WriteByte(ch)
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			break
		}
		b.WriteRune(r)
		i += size - 1
	}
	return b.String(), b.Len() > 0
}

type byteSpan struct{ start, end int }

// markdownCodeSpans returns byte ranges [start, end) covering fenced code
// blocks (``` / ~~~) and inline backtick code spans (`...`, “...“, etc.).
// When allowUnclosedInline is true (used while streaming), an unclosed inline
// backtick run extends to the next blank line (\n\n) or end of input so
// partial inline code is not stripped mid-stream.
func markdownCodeSpans(s string, allowUnclosedInline bool) []byteSpan {
	var spans []byteSpan
	var fenced []byteSpan

	pos := 0
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	fenceStart := 0
	for pos <= len(s) {
		nl := strings.IndexByte(s[pos:], '\n')
		var line string
		var nextPos int
		if nl < 0 {
			line = s[pos:]
			nextPos = len(s) + 1
		} else {
			line = s[pos : pos+nl]
			nextPos = pos + nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				ch := trimmed[0]
				n := 0
				for n < len(trimmed) && trimmed[n] == ch {
					n++
				}
				if n >= 3 && (ch == '~' || !strings.ContainsRune(trimmed[n:], '`')) {
					inFence = true
					fenceChar = ch
					fenceLen = n
					fenceStart = pos
				}
			}
		} else if len(trimmed) >= fenceLen && trimmed[0] == fenceChar {
			n := 0
			for n < len(trimmed) && trimmed[n] == fenceChar {
				n++
			}
			if n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				inFence = false
				fenced = append(fenced, byteSpan{start: fenceStart, end: min(nextPos, len(s))})
			}
		}
		pos = nextPos
	}
	if inFence {
		fenced = append(fenced, byteSpan{start: fenceStart, end: len(s)})
	}
	spans = append(spans, fenced...)

	inFenced := func(offset int) (int, bool) {
		for _, sp := range fenced {
			if offset >= sp.start && offset < sp.end {
				return sp.end, true
			}
		}
		return 0, false
	}

	i := 0
	for i < len(s) {
		if end, ok := inFenced(i); ok {
			i = end
			continue
		}
		if s[i] != '`' {
			i++
			continue
		}
		openStart := i
		for i < len(s) && s[i] == '`' {
			i++
		}
		ticks := i - openStart

		j := i
		closed := false
		for j < len(s) {
			if end, ok := inFenced(j); ok {
				j = end
				continue
			}
			if s[j] != '`' {
				j++
				continue
			}
			runStart := j
			for j < len(s) && s[j] == '`' {
				j++
			}
			if j-runStart == ticks {
				spans = append(spans, byteSpan{start: openStart, end: j})
				i = j
				closed = true
				break
			}
		}
		if !closed && allowUnclosedInline {
			end := len(s)
			if blank := strings.Index(s[i:], "\n\n"); blank >= 0 {
				end = i + blank
			}
			for _, sp := range fenced {
				if sp.start >= i && sp.start < end {
					end = sp.start
				}
			}
			spans = append(spans, byteSpan{start: openStart, end: end})
			i = end
		}
	}
	return spans
}

func offsetInSpans(offset int, spans []byteSpan) bool {
	for _, sp := range spans {
		if offset >= sp.start && offset < sp.end {
			return true
		}
	}
	return false
}

var (
	validTagNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	tagRegexCache  sync.Map // tag string -> *compiledTagPair
)

type compiledTagPair struct {
	openRe  *regexp.Regexp
	closeRe *regexp.Regexp
}

func getCompiledTagPair(tag string) *compiledTagPair {
	if cached, ok := tagRegexCache.Load(tag); ok {
		return cached.(*compiledTagPair)
	}
	escaped := regexp.QuoteMeta(tag)
	pair := &compiledTagPair{
		openRe:  regexp.MustCompile(`(?i)<` + escaped + `(?:\s+[^>]*?)?>`),
		closeRe: regexp.MustCompile(`(?i)</` + escaped + `\s*>`),
	}
	actual, _ := tagRegexCache.LoadOrStore(tag, pair)
	return actual.(*compiledTagPair)
}

func configuredStreamStripTags(cfg nori.FormattingConfig) []string {
	if len(cfg.StripStreamTags) > 0 {
		seen := make(map[string]bool, len(cfg.StripStreamTags))
		out := make([]string, 0, len(cfg.StripStreamTags))
		for _, raw := range cfg.StripStreamTags {
			tag := strings.ToLower(strings.TrimSpace(raw))
			if tag == "" || seen[tag] || !validTagNameRe.MatchString(tag) {
				continue
			}
			seen[tag] = true
			out = append(out, tag)
		}
		return out
	}
	if cfg.SupportsCards {
		return []string{"card"}
	}
	return nil
}

func stripTagsOutsideCode(s string, tags []string, allowUnclosedInline bool) string {
	if s == "" || len(tags) == 0 {
		return s
	}
	lower := strings.ToLower(s)
	anyPresent := false
	for _, tag := range tags {
		if strings.Contains(lower, "<"+tag) || strings.Contains(lower, "</"+tag) {
			anyPresent = true
			break
		}
	}
	if !anyPresent {
		return s
	}

	spans := markdownCodeSpans(s, allowUnclosedInline)
	pairs := make([]*compiledTagPair, len(tags))
	for i, tag := range tags {
		pairs[i] = getCompiledTagPair(tag)
	}

	var b strings.Builder
	b.Grow(len(s))
	cursor := 0
	for cursor < len(s) {
		bestStart := -1
		bestEnd := -1
		for _, p := range pairs {
			if loc := p.openRe.FindStringIndex(s[cursor:]); loc != nil {
				if bestStart < 0 || loc[0] < bestStart {
					bestStart, bestEnd = loc[0], loc[1]
				}
			}
			if loc := p.closeRe.FindStringIndex(s[cursor:]); loc != nil {
				if bestStart < 0 || loc[0] < bestStart {
					bestStart, bestEnd = loc[0], loc[1]
				}
			}
		}
		if bestStart < 0 {
			b.WriteString(s[cursor:])
			break
		}
		matchStart := cursor + bestStart
		matchEnd := cursor + bestEnd
		if offsetInSpans(matchStart, spans) {
			b.WriteString(s[cursor:matchEnd])
		} else {
			b.WriteString(s[cursor:matchStart])
		}
		cursor = matchEnd
	}
	return b.String()
}

func isPartialStreamTagTail(tail string, tags []string) bool {
	if tail == "" || tail[0] != '<' || strings.Contains(tail, ">") {
		return false
	}
	for _, tag := range tags {
		openPrefix := "<" + tag
		closePrefix := "</" + tag
		if strings.HasPrefix(openPrefix, tail) || strings.HasPrefix(closePrefix, tail) {
			return true
		}
		if strings.HasPrefix(tail, openPrefix) && len(tail) > len(openPrefix) {
			next := tail[len(openPrefix)]
			if next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == '/' {
				return true
			}
		}
		if strings.HasPrefix(tail, closePrefix) {
			return true
		}
	}
	return false
}

// unclosedInlineCodeStart returns the byte offset of an unclosed inline
// backtick run in the trailing paragraph (outside fenced code blocks), or -1
// if all inline backtick runs are closed.
func unclosedInlineCodeStart(s string) int {
	closedSpans := markdownCodeSpans(s, false)
	withUnclosed := markdownCodeSpans(s, true)
	if len(withUnclosed) <= len(closedSpans) {
		return -1
	}
	// Find any span present in withUnclosed that extends to len(s) and is not in closedSpans.
	closedSet := make(map[byteSpan]bool, len(closedSpans))
	for _, sp := range closedSpans {
		closedSet[sp] = true
	}
	for i := len(withUnclosed) - 1; i >= 0; i-- {
		sp := withUnclosed[i]
		if !closedSet[sp] && sp.end == len(s) {
			return sp.start
		}
	}
	return -1
}

// StripTagsForStream removes configured XML-like wrapper tags outside Markdown
// code blocks and inline code spans, and holds back any incomplete trailing
// tag prefix (or an unclosed inline code run containing '<') so raw markup
// never flashes mid-stream and streaming output stays prefix-consistent with Flush.
func StripTagsForStream(s string, tags []string) string {
	if s == "" || len(tags) == 0 {
		return s
	}
	work := s
	if openTick := unclosedInlineCodeStart(work); openTick >= 0 && strings.ContainsRune(work[openTick:], '<') {
		work = work[:openTick]
	}
	cleaned := stripTagsOutsideCode(work, tags, false)
	if idx := strings.LastIndexByte(cleaned, '<'); idx >= 0 {
		tail := strings.ToLower(cleaned[idx:])
		if !strings.Contains(tail, ">") && !offsetInSpans(idx, markdownCodeSpans(cleaned, false)) {
			if isPartialStreamTagTail(tail, tags) {
				cleaned = cleaned[:idx]
			}
		}
	}
	return strings.TrimRight(cleaned, " \t")
}

// streamDeltaSanitizer incrementally sanitizes model token chunks so raw
// structured wrapper tags and partial JSON routing envelopes never flash in
// live ephemeral token.delta events while preserving full text for settlement.
// Safe for concurrent Push/Flush/Reset calls across streaming callbacks.
type streamDeltaSanitizer struct {
	mu        sync.Mutex
	tags      []string
	untrusted bool
	raw       strings.Builder
	emitted   string
}

func newStreamDeltaSanitizer(cfg nori.FormattingConfig, untrusted bool) *streamDeltaSanitizer {
	return &streamDeltaSanitizer{
		tags:      configuredStreamStripTags(cfg),
		untrusted: untrusted,
	}
}

func (s *streamDeltaSanitizer) Reset() {
	s.mu.Lock()
	s.raw.Reset()
	s.emitted = ""
	s.mu.Unlock()
}

func (s *streamDeltaSanitizer) Push(chunk string) string {
	if chunk == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.raw.WriteString(chunk)
	visible, ok := s.extractVisibleLocked(true)
	if !ok {
		return ""
	}
	return s.advanceLocked(visible)
}

func (s *streamDeltaSanitizer) Flush() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.raw.Len() == 0 {
		return ""
	}
	visible, ok := s.extractVisibleLocked(false)
	if !ok {
		return ""
	}
	return s.advanceLocked(visible)
}

func (s *streamDeltaSanitizer) extractVisibleLocked(holdPartialTags bool) (string, bool) {
	full := s.raw.String()
	trimmedLeft := strings.TrimLeft(full, " \t\r\n")
	if strings.HasPrefix(trimmedLeft, "{") && isRoutingJSONPrefix(trimmedLeft) {
		var text string
		var ok bool
		if s.untrusted {
			text, ok = actionFreeStructuredPartial(trimmedLeft)
		} else {
			text, _, ok = structuredTextPartial(trimmedLeft)
		}
		if !ok {
			// Never leak malformed, truncated, or action-bearing routing JSON envelopes
			// on either mid-stream Push or final Flush.
			return "", false
		}
		full = text
	}

	if len(s.tags) == 0 {
		return full, true
	}
	if holdPartialTags {
		return StripTagsForStream(full, s.tags), true
	}
	cleaned := stripTagsOutsideCode(full, s.tags, false)
	if idx := strings.LastIndexByte(cleaned, '<'); idx >= 0 {
		tail := strings.ToLower(cleaned[idx:])
		if !strings.Contains(tail, ">") && !offsetInSpans(idx, markdownCodeSpans(cleaned, false)) {
			for _, tag := range s.tags {
				if strings.HasPrefix(tail, "<"+tag) || strings.HasPrefix(tail, "</"+tag) {
					cleaned = cleaned[:idx]
					break
				}
			}
		}
	}
	return cleaned, true
}

func (s *streamDeltaSanitizer) advanceLocked(visible string) string {
	if len(visible) <= len(s.emitted) {
		return ""
	}
	if !strings.HasPrefix(visible, s.emitted) {
		return ""
	}
	delta := visible[len(s.emitted):]
	s.emitted = visible
	return delta
}
