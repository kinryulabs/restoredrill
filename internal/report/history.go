// Package report keeps the history of drills and shows it as text or HTML.
package report

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

func historyFile(stateDir, drill string) (string, error) {
	if stateDir == "" || drill == "" {
		return "", errors.New("history needs a state folder and a drill name")
	}
	var b strings.Builder
	for _, c := range []byte(drill) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02x", c)
		}
	}
	if b.Len() > 200 {
		return "", errors.New("the drill name is too long to be a file name")
	}
	return filepath.Join(stateDir, "history", b.String()+".jsonl"), nil
}

// Append adds r to its drill's history and returns once it is safely on disk.
func Append(stateDir string, r model.Result) (err error) {
	file, err := historyFile(stateDir, r.Drill)
	if err != nil {
		return err
	}
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := lock(f); err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if size > 0 {
		// A line cut off by a power loss must not swallow this one.
		tail := make([]byte, 1)
		if _, err := f.ReadAt(tail, size-1); err != nil {
			return err
		}
		if tail[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if size == 0 { // the names of a new file and its folders must survive too
		for _, d := range []string{dir, stateDir, filepath.Dir(filepath.Clean(stateDir))} {
			if err := syncDir(d); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// History returns a drill's results, oldest first. Lines that a power loss damaged are
// skipped: losing one can only make a drill look less proven, never more.
func History(stateDir, drill string) ([]model.Result, error) {
	file, err := historyFile(stateDir, drill)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []model.Result
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		var r model.Result
		if json.Unmarshal(bytes.TrimSpace(line), &r) == nil && known(r.Status) {
			out = append(out, r)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(out, func(a, b model.Result) int { return a.Started.Compare(b.Started) })
	return out, nil
}

func known(s model.Status) bool {
	return s == model.Pass || s == model.Fail || s == model.Error
}

// State is where one drill stands.
type State struct {
	Drill          model.Drill
	Last, LastPass *model.Result
	History        []model.Result // oldest first
	Overdue        bool           // no pass within Drill.Every, or never one at all
}

// Status reads the history of every drill in cfg, in the order of the config.
func Status(cfg *model.Config, now time.Time) ([]State, error) {
	out := make([]State, 0, len(cfg.Drills))
	for _, d := range cfg.Drills {
		h, err := History(cfg.StateDir, d.Name)
		if err != nil {
			return nil, fmt.Errorf("history of %s: %w", clean(d.Name), err)
		}
		s := State{Drill: d, History: h}
		for i := range h {
			s.Last = &h[i]
			if h[i].Status == model.Pass {
				s.LastPass = &h[i]
			}
		}
		s.Overdue = overdue(s, now)
		out = append(out, s)
	}
	return out, nil
}

func overdue(s State, now time.Time) bool {
	if s.LastPass == nil {
		return true
	}
	age := now.Sub(s.LastPass.Started)
	// A pass dated in the future comes from a wrong clock and must not count for ever.
	if age < -24*time.Hour {
		return true
	}
	return s.Drill.Every > 0 && age > s.Drill.Every.D()
}
