package unifiedexec

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Token arithmetic and middle truncation, as Codex does it
// (utils/string/src/truncate.rs, utils/output-truncation): a token is
// about four bytes, and text over budget keeps its two ends around a
// "…N tokens truncated…" marker.

const bytesPerToken = 4

// ApproxTokens is Codex's token estimate for n bytes: ceil(n/4).
func ApproxTokens(n int) int { return (n + bytesPerToken - 1) / bytesPerToken }

func floorBoundary(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

func ceilBoundary(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// truncateTokens keeps maxTokens*4 bytes of s, half from each end (on
// character boundaries), with "…N tokens truncated…" between them. The
// marker is outside the budget.
func truncateTokens(s string, maxTokens int) string {
	budget := maxTokens * bytesPerToken
	if len(s) <= budget {
		return s
	}
	left := budget / 2
	right := budget - left
	start, end := floorBoundary(s, left), ceilBoundary(s, len(s)-right)
	marker := fmt.Sprintf("…%d tokens truncated…", ApproxTokens(len(s)-budget))
	return s[:start] + marker + s[end:]
}

// formattedTruncate is truncateTokens with Codex's warning header when it
// cut anything.
func formattedTruncate(s string, maxTokens int) string {
	if len(s) <= maxTokens*bytesPerToken {
		return s
	}
	lines := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		lines++
	}
	return fmt.Sprintf("Warning: truncated output (original token count: %d)\nTotal output lines: %d\n\n",
		ApproxTokens(len(s)), lines) + truncateTokens(s, maxTokens)
}

// renderOutput is what the model sees of collected output (Codex's
// CapturedStream::render with a token policy): text is the collected
// bytes with their omission marker, omitted how many bytes the 1 MiB
// collection cap dropped, original the token count of everything the
// process wrote during the call.
func renderOutput(text string, omitted, maxTokens, original int) string {
	if omitted == 0 {
		return formattedTruncate(text, maxTokens)
	}
	truncated := truncateTokens(text, maxTokens)
	marker := omissionMarker(omitted)
	notice := ""
	if !strings.Contains(truncated, marker) {
		notice = marker + "\n"
	}
	if len(text) <= maxTokens*bytesPerToken {
		return notice + truncated
	}
	return fmt.Sprintf("Warning: truncated output (original token count: %d)\n%s\n%s", original, notice, truncated)
}
