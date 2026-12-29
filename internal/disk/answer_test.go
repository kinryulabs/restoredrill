package disk

import (
	"sync/atomic"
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
	defer func() { look, patience = was, before; mute.Clear() }()
	var asked atomic.Int32
	look, patience = func(string) { asked.Add(1); select {} }, 50*time.Millisecond
	for range 2 {
		if Answers("/dead") == nil {
			t.Error("a dead disk answered")
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("asked %d times", n)
	}
}
