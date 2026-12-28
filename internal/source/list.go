package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Entry is one thing in a backup. What a backup names its files is up to whoever could
// write to the live system: clean Path before it is printed.
type Entry struct {
	Path    string // where Restore puts it below its dest, without a slash in front
	Type    string // file, dir, symlink, or what else restic calls it: dev, chardev, fifo, socket
	Size    int64  // 0 unless it is a file
	ModTime time.Time
}

// Lister is a source that can tell what a snapshot holds without restoring it: restic
// and dir can.
type Lister interface {
	// List calls each for everything that Restore would write, folders before what is in
	// them, without keeping any of it. The folders that lead to an include are left out.
	// An error from each stops the listing and is returned as it is. After any other
	// error the listing may have been incomplete.
	List(ctx context.Context, snap model.Snapshot, each func(Entry) error) error
}

var (
	_ Lister = (*restic)(nil)
	_ Lister = (*dir)(nil)
)

// List shows a byte that is not UTF-8 as U+FFFD, because restic does.
func (r *restic) List(ctx context.Context, s model.Snapshot, each func(Entry) error) error {
	if !snapshotID.MatchString(s.ID) {
		return fmt.Errorf("%q is not a restic snapshot ID", s.ID)
	}
	args := []string{"--json"}
	missing := map[string]bool{}
	for _, inc := range r.spec.Include {
		missing[strings.TrimPrefix(path.Join("/", inc), "/")] = true
	}
	all := len(missing) == 0 || missing[""]
	args = append(args, s.ID)
	if !all {
		args = append([]string{"--recursive"}, args...)
		for inc := range missing {
			args = append(args, "/"+inc) // plain paths here, no patterns
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := &lineWriter{each: func(line []byte) error {
		var n struct {
			Kind  string    `json:"struct_type"` // message_type only from restic 0.17 on
			Path  string    `json:"path"`
			Type  string    `json:"type"`
			Size  int64     `json:"size"`
			MTime time.Time `json:"mtime"`
		}
		if err := json.Unmarshal(line, &n); err != nil {
			return fmt.Errorf("cannot understand restic's list of files: %w", err)
		}
		if n.Kind != "node" {
			return nil // the first line is about the snapshot
		}
		e := Entry{Path: strings.TrimPrefix(path.Clean(n.Path), "/"), Type: n.Type, ModTime: n.MTime}
		if e.Path == "" {
			return nil
		}
		if e.Type == "file" {
			e.Size = n.Size
		}
		delete(missing, e.Path)
		return each(e)
	}}
	err := r.stream(ctx, lines, "ls", args...)
	if lines.err != nil {
		return lines.err
	}
	if err != nil {
		return err
	}
	for _, inc := range r.spec.Include {
		if !all && missing[strings.TrimPrefix(path.Join("/", inc), "/")] {
			return explain(ErrNotInBackup, "the snapshot has no %s, which include asks for", inc)
		}
	}
	return nil
}

// List looks at the folder as it is now. The snapshot is not needed to find it.
func (d *dir) List(ctx context.Context, _ model.Snapshot, each func(Entry) error) error {
	root, err := d.root()
	if err != nil {
		return err
	}
	return d.walk(ctx, root, func(rel string, info fs.FileInfo) error {
		if rel == "." || !d.inside(rel) {
			return nil
		}
		e := Entry{Path: rel, ModTime: info.ModTime()}
		switch m := info.Mode(); {
		case m.IsRegular():
			e.Type, e.Size = "file", info.Size()
		case m.IsDir():
			e.Type = "dir"
		case m&fs.ModeSymlink != 0:
			e.Type = "symlink"
		default:
			return nil // Restore leaves out sockets, devices and pipes
		}
		return each(e)
	})
}

// inside tells what is included from the folders that only lead there.
func (d *dir) inside(rel string) bool {
	for _, inc := range d.include {
		if inc == "." || rel == inc || strings.HasPrefix(rel, inc+"/") {
			return true
		}
	}
	return len(d.include) == 0
}

// lineWriter hands over whole lines. After an error it takes nothing more.
type lineWriter struct {
	each func([]byte) error
	rest []byte
	err  error
}

const longestLine = 1 << 20

func (w *lineWriter) Write(p []byte) (int, error) {
	size := len(p)
	for w.err == nil {
		line, more, found := bytes.Cut(p, []byte("\n"))
		if len(w.rest)+len(line) > longestLine {
			w.err = errors.New("cannot understand restic's list of files: a line is too long")
			break
		}
		if !found {
			w.rest = append(w.rest, line...)
			return size, nil
		}
		if len(w.rest) > 0 {
			line = append(w.rest, line...)
			w.rest = w.rest[:0]
		}
		if len(bytes.TrimSpace(line)) > 0 {
			w.err = w.each(line)
		}
		p = more
	}
	return 0, w.err
}
