package attn

import (
	"strings"
	"testing"
)

func TestRedactLineStripsSecretsUserinfoAndHostPaths(t *testing.T) {
	in := "Error:\n  dial postgres://alice:supersecret@db.local:5432/app\ttoken=abc123 at /Users/alice/app/.env"
	got := RedactLine(in)
	for _, forbidden := range []string{"supersecret", "abc123", "/Users/alice", "\n", "\t"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("RedactLine leaked %q in %q", forbidden, got)
		}
	}
	for _, want := range []string{"postgres://<redacted>@db.local:5432/app", "token<redacted>", "<path>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("RedactLine missing %q in %q", want, got)
		}
	}
}

func TestRedactLineCapsLength(t *testing.T) {
	got := RedactLine(strings.Repeat("x", 400))
	if len([]rune(got)) > 240 {
		t.Fatalf("len = %d, want <= 240", len([]rune(got)))
	}
}
