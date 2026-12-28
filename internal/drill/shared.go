package drill

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Shared lets drills on the same backup restore it once. Only drills whose containers
// see none of the restored files take part, so that no app can change what another
// drill looks at.
type Shared struct {
	mu   sync.Mutex
	left map[string]int // drills that have yet to finish, per source
	kept map[string]*keptTree
}

type keptTree struct {
	turn chan struct{} // holds one token
	snap string
	id   string
	tree *tree
}

func sharedKey(d model.Drill) (string, bool) {
	if d.SampleBytes > 0 || d.Loaded == nil || slices.ContainsFunc(d.Loaded.Services, func(s model.Service) bool { return len(s.Mounts) > 0 }) {
		return "", false
	}
	key, err := json.Marshal(d.Source)
	return string(key), err == nil
}

// NewShared counts which of the drills can share a restore.
func NewShared(drills []model.Drill) *Shared {
	s := &Shared{left: map[string]int{}, kept: map[string]*keptTree{}}
	for _, d := range drills {
		if key, ok := sharedKey(d); ok {
			s.left[key]++
		}
	}
	for key, n := range s.left {
		if n < 2 {
			delete(s.left, key)
		}
	}
	return s
}

// find returns nil when d has nobody to share with.
func (s *Shared) find(d model.Drill) *keptTree {
	key, ok := sharedKey(d)
	if s == nil || !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.left[key] == 0 {
		return nil
	}
	k := s.kept[key]
	if k == nil {
		k = &keptTree{turn: make(chan struct{}, 1)}
		k.turn <- struct{}{}
		s.kept[key] = k
	}
	return k
}

// get returns the restored tree of snap, which the first to ask makes. If that fails,
// the next one tries again.
func (k *keptTree) get(ctx context.Context, snap model.Snapshot, make func() (*tree, string, error)) (t *tree, reused bool, err error) {
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-k.turn:
	}
	defer func() { k.turn <- struct{}{} }()
	if k.tree != nil {
		if k.snap != snap.ID { // a new backup came in between
			return nil, false, nil
		}
		return k.tree, true, nil
	}
	t, id, err := make()
	if err == nil {
		k.tree, k.snap, k.id = t, snap.ID, id
	}
	return t, false, err
}

// done is called once for every drill, and returns what the last one has to remove.
func (s *Shared) done(d model.Drill) (id string) {
	key, ok := sharedKey(d)
	if s == nil || !ok {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.left[key] == 0 {
		return ""
	}
	if s.left[key]--; s.left[key] > 0 {
		return ""
	}
	if k := s.kept[key]; k != nil {
		id = k.id
	}
	delete(s.kept, key)
	return id
}

// Close removes what is still there because some of the drills never started. Call it when
// none is running any more.
func (s *Shared) Close(ctx context.Context, workDir string, eng model.Engine) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer stop()
	var errs []error
	for key, k := range s.kept {
		if k.id != "" {
			errs = append(errs, removeTree(ctx, eng, filepath.Join(workDir, k.id)))
		}
		delete(s.kept, key)
	}
	clear(s.left)
	return errors.Join(errs...)
}

// newRunDir makes a folder that Clean recognises, should this process be killed.
func newRunDir(dir string) error {
	return errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, marker), nil, 0o600))
}
