package attn

import (
	"regexp"
	"strings"
)

var (
	secretPattern   = regexp.MustCompile(`(?i)(bearer\s+|api[_-]?key|token|password|secret)\s*[:=]\s*[^\s,;]+`)
	userinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+(:[^/\s@]+)?@`)
	pathPattern     = regexp.MustCompile(`(?:/Users/[^\s"']+|/home/[^\s"']+|/private/tmp/[^\s"']+|/private/var/[^\s"']+|/tmp/[^\s"']+|/var/tmp/[^\s"']+|/var/folders/[^\s"']+|/opt/[^\s"']+|/srv/[^\s"']+|/root/[^\s"']+|/mnt/[^\s"']+|/Volumes/[^\s"']+|[A-Za-z]:\\Users\\[^\s"']+|[A-Za-z]:\\Program Files\\[^\s"']+)`)
)

// RedactLine collapses text to one line, strips secret-shaped and host-path
// substrings, and bounds the result before storing it in a local note.
func RedactLine(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	text = secretPattern.ReplaceAllString(text, "$1<redacted>")
	text = userinfoPattern.ReplaceAllString(text, "$1<redacted>@")
	text = pathPattern.ReplaceAllString(text, "<path>")
	const limit = 240
	runes := []rune(text)
	if len(runes) > limit {
		text = strings.TrimSpace(string(runes[:limit]))
	}
	return text
}
