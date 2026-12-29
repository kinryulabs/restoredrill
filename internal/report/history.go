// Package report keeps the history of drills and shows it as text or HTML.
package report

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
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
	f, err := openLocked(file)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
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
	// r is safe by now. If the trim fails, the history is only longer than it should
	// be, and the next append tries again.
	_ = trim(f, file)
	return nil
}

const (
	trimAbove = 1200 // lines
	trimTo    = 1000
)

// openLocked opens a history file for appending and takes its lock, which lasts until
// the file is closed.
func openLocked(file string) (*os.File, error) {
	for {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		err = lock(f)
		if err == nil {
			err = f.Chmod(0o600)
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		// While this waited for the lock, a trim may have put a new file in place.
		mine, err1 := f.Stat()
		named, err2 := os.Stat(file)
		if err1 == nil && err2 == nil && os.SameFile(mine, named) {
			return f, nil
		}
		f.Close()
		if err := errors.Join(err1, err2); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
}

// trim replaces a history that has grown too long with its latest lines. The new file
// is complete on disk before it takes the old one's name. f holds the lock.
func trim(f *os.File, file string) error {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	all, err := io.ReadAll(io.NewSectionReader(f, 0, size))
	if err != nil {
		return err
	}
	lines := bytes.SplitAfter(all, []byte{'\n'}) // the last one is empty
	if len(lines)-1 <= trimAbove {
		return nil
	}
	tmp := file + ".tmp" // a leftover from a crash is overwritten
	defer os.Remove(tmp)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = out.Write(bytes.Join(lines[len(lines)-1-trimTo:], nil))
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, file); err != nil {
		return err
	}
	return syncDir(filepath.Dir(file))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// History returns a drill's results in the order they were saved, oldest first. That
// is not always the order of their dates, since clocks can be wrong. Lines that a power
// loss damaged are skipped.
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
	return out, nil
}

func known(s model.Status) bool {
	return s == model.Pass || s == model.Fail || s == model.Error
}

// clockSlack is how far in the future a result may be dated before its clock was wrong.
const clockSlack = 10 * time.Minute

// State is where one drill stands. Only results made with the drill's present settings
// count, except in History.
type State struct {
	Drill model.Drill
	Last  *model.Result
	// LastPass is the last proof. It is nil when the latest result is a pass dated in
	// the future: that clock was wrong, so nobody knows when it happened.
	LastPass *model.Result
	History  []model.Result // in the order they were saved, oldest first
	// Compare is the last pass even if its date lies in the future, or if it was made with
	// other settings for the same source. Its size is still right.
	Compare *model.Result
	// Seed picks the files of the last sample again if they did not pass. Others would say nothing
	// about the damage.
	Seed    int64
	Overdue bool // no pass within Drill.Every, or never one at all
	// Problem says why nothing is known, for what other machines sent.
	Problem string
	// Changed means the latest result was made with other settings.
	Changed bool
}

// Add puts a result that could not be saved after the others.
func (s *State) Add(r model.Result) {
	s.Last, s.Changed = &r, false
	s.History = append(s.History, r)
	if r.Status == model.Pass {
		s.LastPass, s.Compare, s.Overdue = &r, &r, false
	}
	s.reseed(r)
}

func (s *State) reseed(r model.Result) {
	switch r.Status {
	case model.Pass:
		s.Seed = 0
	case model.Fail, model.Error: // a file that cannot be read is damage too
		s.Seed = cmp.Or(r.SampleSeed, s.Seed)
	}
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
			r := &h[i]
			s.reseed(*r)
			if r.Status == model.Pass && r.Backup != "" && r.Backup == d.Backup {
				s.Compare = r
			}
			if s.Changed = !current(d, *r); s.Changed {
				continue
			}
			s.Last = r
			if r.Status == model.Pass {
				s.Compare = r
				if !fromFuture(*r, now) {
					s.LastPass = r
				}
			}
		}
		if s.Last != nil && s.Last.Status == model.Pass && fromFuture(*s.Last, now) {
			s.LastPass = nil
		}
		s.Overdue = s.LastPass == nil || (d.Every > 0 && now.Sub(s.LastPass.Started) > d.Every.D())
		out = append(out, s)
	}
	return out, nil
}

// current tells whether r was made with the drill's present source and recipe.
func current(d model.Drill, r model.Result) bool { return r.Fingerprint == d.Fingerprint }

func fromFuture(r model.Result, now time.Time) bool { return r.Started.Sub(now) > clockSlack }
