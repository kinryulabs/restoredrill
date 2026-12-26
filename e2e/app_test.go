//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kinryulabs/restoredrill/internal/model"
)

// An app that comes up, looks ready, and is gone two seconds later has not come back,
// even when none of the recipe's checks asks for it again.
func TestAppThatStopsAgain(t *testing.T) {
	l := newLab(t)
	l.must(os.WriteFile(filepath.Join(l.live, "file"), []byte("x"), 0o644))
	l.backup("app")
	recipe := filepath.Join(l.dir, "stops.yaml")
	l.must(os.WriteFile(recipe, []byte(`
services:
  - name: app
    image: docker.io/library/busybox:1.37
    command: [sleep, "2"]
    mounts: [{from: ., to: /data}]
    ready: {exec: ["true"]}
  - name: slow
    image: docker.io/library/busybox:1.37
    command: [sleep, "600"]
    ready: {exec: [sleep, "4"]}
checks:
  - {type: files, name: The files are there, path: file, min_files: 1}
  - {type: exec, name: The other service works, service: slow, command: ["true"]}
`), 0o600))
	l.drill(drill{name: "stops", tag: "app", recipe: recipe, want: model.Fail, says: []string{"app"}})
}
