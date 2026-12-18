package engine

import (
	"regexp"
	"strings"
)

// liveText turns the raw pieces of a streaming reply into what a person should see while it is written: <think> blocks
// are hidden and so are the leading [[语音]] / [[文字]] / [[声:name]] markers, which the engine consumes after the
// reply is complete. Anything that might still turn out to be one of those is held back until it is clear. The text it
// emits is always a prefix of the final reply's visible text, except in the rare case the engine rewrites the reply
// afterwards (then the final text event wins).
type liveText struct {
	raw     strings.Builder
	emitted int // bytes of the visible text already delivered
}

var (
	liveThinkRe  = regexp.MustCompile(`(?s)<think>.*?</think>`)
	liveMarkerRe = regexp.MustCompile(`^\s*(\[\[[^\]\n]{0,40}\]\]\s*)+`)
)

// visible computes the part of the raw text that is safe to show so far.
func (l *liveText) visible() string {
	s := liveThinkRe.ReplaceAllString(l.raw.String(), "")
	if i := strings.Index(s, "<think>"); i >= 0 { // an unfinished block hides everything after it
		s = s[:i]
	}
	if i := strings.Index(s, "</think>"); i >= 0 { // a dangling closing tag: what came before was thinking
		s = s[i+len("</think>"):]
	}
	s = strings.TrimLeft(s, " \t\r\n")
	s = liveMarkerRe.ReplaceAllString(s, "")
	if t := strings.TrimLeft(s, " \t\r\n"); strings.HasPrefix(t, "[") && !strings.Contains(t, "]]") && len(t) < 48 && (len(t) < 2 || t[1] == '[') {
		return "" // might be the start of a marker
	}
	// a half-written "<think>" or "</think>" at the very end
	for _, tag := range []string{"</think>", "<think>"} {
		for n := len(tag) - 1; n > 0; n-- {
			if strings.HasSuffix(s, tag[:n]) {
				return s[:len(s)-n]
			}
		}
	}
	return s
}

// push adds a raw piece and returns the newly visible text ("" when there is none yet).
func (l *liveText) push(piece string) string {
	l.raw.WriteString(piece)
	v := l.visible()
	if len(v) <= l.emitted {
		return ""
	}
	out := v[l.emitted:]
	l.emitted = len(v)
	return out
}

// liveSink is the preview state of one model round.
type liveSink struct {
	lt   liveText
	sent bool // a delta was shown, so a reset is due before the next round
}
