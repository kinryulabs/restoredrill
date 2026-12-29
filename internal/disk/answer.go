package disk

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// look is a variable for tests.
var look = func(path string) {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return
	}
	if f, err := os.Open(path); err == nil {
		_, _ = f.Readdirnames(1)
		f.Close()
	}
}

var (
	patience = 30 * time.Second // a variable for tests
	mute     sync.Map           // the paths that gave no answer, so that each costs time only once
)

// Answers tells whether the disk that holds path answers at all. On a network share
// whose server is gone, any look at it can hang for ever, and no timeout ends that.
// What path holds, and whether it exists, does not matter here.
func Answers(path string) error {
	silent := fmt.Errorf("%s does not answer. If it is on a network share, check that its server is running", path)
	if _, known := mute.Load(path); known {
		return silent
	}
	done, look := make(chan struct{}), look
	go func() {
		defer close(done)
		look(path)
	}()
	select {
	case <-done:
		return nil
	case <-time.After(patience):
		mute.Store(path, true)
		return silent
	}
}
