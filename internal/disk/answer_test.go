package disk

import (
	"testing"
	"time"
)

func TestAnswers(t *testing.T) {
	if err := Answers(t.TempDir()); err != nil {
		t.Error(err)
	}
	if err := Answers("/no/such/folder"); err != nil {
		t.Error(err)
	}
	was, before := look, patience
	defer func() { look, patience = was, before }()
	asked := 0
	look, patience = func(string) { asked++; select {} }, 50*time.Millisecond
	for range 2 {
		if Answers("/dead") == nil {
			t.Error("a dead disk answered")
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
}
