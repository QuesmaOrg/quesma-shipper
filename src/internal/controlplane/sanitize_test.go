package controlplane

import (
	"strings"
	"testing"
)

func TestSanitizeErrorBodyStripsControlsAndCapsLength(t *testing.T) {
	raw := []byte("\x1b[31merror:\x00\u009b2J\n\ttoo\r\nmany   spaces " + strings.Repeat("x", 5000))
	got := sanitizeErrorBody(raw, 200)
	if strings.ContainsAny(got, "\x00\x1b\n\r\t\u009b") {
		t.Fatalf("control bytes survived: %q", got)
	}
	if !strings.HasPrefix(got, "[31merror:2J too many spaces ") {
		t.Fatalf("unexpected sanitized prefix: %q", got)
	}
	if !strings.HasSuffix(got, "…") || len([]rune(got)) != 201 {
		t.Fatalf("unexpected length %d: %q", len([]rune(got)), got)
	}
}
