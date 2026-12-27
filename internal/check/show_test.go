package check

import (
	"strings"
	"testing"
)

func TestFirstLines(t *testing.T) {
	got := firstLines("\na.jpg: FAILED\n\x1b[31mb.jpg: FAILED\n\nc\nd\ne\n", 3)
	if !strings.HasPrefix(got, `"a.jpg: FAILED", `) || !strings.HasSuffix(got, "and 2 more") || strings.Contains(got, "\x1b") {
		t.Error(got)
	}
	if firstLines("\n \n", 3) != "" {
		t.Error("nothing was said")
	}
}
