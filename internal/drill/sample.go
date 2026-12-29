package drill

import (
	"bufio"
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
)

const (
	// If 1 file in 300 is damaged, 1,000 files picked at random include one of those
	// 96 times in 100. More files would mostly cost time.
	sampleFiles = 1000
	// What is always restored is named one by one to the source.
	maxNamed      = 2000    // restic compares every file with every name
	maxNamedBytes = 1 << 20 // the system limits a command line to about 2 MB
)

const sampleClaim = "A sample can be taken"

// sampling splits a backup into what is restored and what is only looked up in the
// backup's own list.
type sampling struct {
	folders []string // clean, relative; "." is the whole backup
	listed  []string // those of them from which nothing is picked
	keep    map[string]bool
	limit   int64

	named      []string // restored whatever the sample is
	namedBytes int      // length of those names
	inside     string   // below this folder, everything is already named
	size       int64    // of what is restored
	tooLarge   int64    // files that no sample of this size can ever open
	rest       struct{ files, bytes int64 }
	seed       int64
	roots      []string // what was backed up, if its names change
	picked     picks

	list string // the files in folders, on disk because there may be millions
	out  *bufio.Writer
}

// sample lists the snapshot and chooses. It returns nil when the whole backup is small
// enough to be restored.
func sample(ctx context.Context, src source.Lister, snap model.Snapshot, rule *model.Sampling, limit, seed int64, roots []string, list string) (*sampling, error) {
	s := &sampling{keep: map[string]bool{}, limit: limit, seed: seed, list: list}
	for _, r := range roots {
		s.roots = append(s.roots, path.Join("/", r))
	}
	for _, f := range rule.Paths {
		s.folders = append(s.folders, path.Clean(strings.TrimLeft(f, "/")))
	}
	for _, f := range rule.Listed {
		s.listed = append(s.listed, path.Clean(strings.TrimLeft(f, "/")))
	}
	s.folders = append(s.folders, s.listed...)
	for _, k := range rule.Keep {
		s.keep[k] = true
	}
	f, err := os.OpenFile(list, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s.out = bufio.NewWriterSize(f, 1<<20)
	if err := src.List(ctx, snap, s.add); err != nil {
		return nil, err
	}
	if err := errors.Join(s.out.Flush(), f.Close()); err != nil {
		return nil, err
	}
	if s.rest.files <= sampleFiles && s.rest.bytes <= limit {
		return nil, nil
	}
	s.choose()
	if len(s.paths()) == 0 {
		return nil, nil // nothing to leave out either: the checks will have something to say
	}
	if len(s.picked) == 0 && s.tooLarge > 0 {
		return nil, unproven(sampleClaim, "Not one of the files fits into the %s that sample allows. Raise it.", disk.Text(limit))
	}
	return s, nil
}

func (s *sampling) add(e source.Entry) error {
	if s.inside != "" && strings.HasPrefix(e.Path, s.inside) {
		s.count(e)
		return nil
	}
	switch in, above := s.place(e.Path); {
	case above && e.Type == "dir":
		if slices.Contains(s.folders, e.Path) {
			return s.write(e) // nothing brings an empty one along
		}
		return nil // comes along with what is in it
	case in && !s.keep[path.Base(e.Path)] && e.Type == "dir":
		return s.write(e)
	case in && !s.keep[path.Base(e.Path)] && e.Type == "file":
		return s.offer(e)
	}
	if e.Type == "dir" {
		s.inside = e.Path + "/"
	}
	s.count(e)
	return s.name(e.Path)
}

// place tells whether p lies in a sampled folder, or is one or leads to one.
func (s *sampling) place(p string) (in, above bool) {
	for _, f := range s.folders {
		if f == "." || strings.HasPrefix(p, f+"/") {
			in = true
		}
		if p == f || strings.HasPrefix(f, p+"/") {
			above = true
		}
	}
	return in, above && !in
}

func (s *sampling) count(e source.Entry) { s.size += e.Size }

func (s *sampling) name(p string) error {
	if strings.ContainsRune(p, '\uFFFD') {
		return unproven(sampleClaim, "The backup has names that are not proper text, which a sample cannot deal with. Leave out sample.")
	}
	s.named = append(s.named, p)
	if s.namedBytes += len(p); len(s.named) > maxNamed || s.namedBytes > maxNamedBytes {
		return unproven(sampleClaim, "Too many files and folders would have to be restored one by one beside the sample. Leave out sample.")
	}
	return nil
}

// picks are the files with the lowest numbers so far, the highest of them first.
type picks []pick

type pick struct {
	source.Entry
	number uint64
}

func (p picks) Len() int           { return len(p) }
func (p picks) Less(i, k int) bool { return p[i].number > p[k].number }
func (p picks) Swap(i, k int)      { p[i], p[k] = p[k], p[i] }
func (p *picks) Push(x any)        { *p = append(*p, x.(pick)) }
func (p *picks) Pop() any {
	last := (*p)[len(*p)-1]
	*p = (*p)[:len(*p)-1]
	return last
}

// number is as good as random, and the same for the same seed and name. So a file that was
// picked is picked again, even if others have come since.
// The folders that were given to the backup program can have other names every time.
func (s *sampling) number(name string) uint64 {
	for i, root := range s.roots {
		// Given a relative path, restic stores only its last folders.
		for left := root[1:]; left != ""; _, left, _ = strings.Cut(left, "/") {
			if rest, ok := strings.CutPrefix(name, left+"/"); ok {
				h := sha256.New()
				fmt.Fprintf(h, "%d %d %s", s.seed, i, rest)
				return binary.BigEndian.Uint64(h.Sum(nil))
			}
		}
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d %s", s.seed, name)
	return binary.BigEndian.Uint64(h.Sum(nil))
}

// offer gives every file the same chance to be picked, without knowing how many come.
func (s *sampling) offer(e source.Entry) error {
	s.rest.files++
	s.rest.bytes += e.Size
	if slices.ContainsFunc(s.listed, func(f string) bool { return f == "." || strings.HasPrefix(e.Path, f+"/") }) {
		return s.write(e)
	}
	if e.Size > s.limit {
		s.tooLarge++
	}
	if e.Size > 0 && e.Size <= s.limit && !strings.ContainsRune(e.Path, '\uFFFD') {
		heap.Push(&s.picked, pick{e, s.number(e.Path)})
		if len(s.picked) > sampleFiles {
			heap.Pop(&s.picked)
		}
	}
	return s.write(e)
}

// choose keeps as many of the picked files as fit.
func (s *sampling) choose() {
	slices.SortFunc(s.picked, func(a, b pick) int { return cmp.Compare(a.number, b.number) })
	left, letters := s.limit, maxNamedBytes-s.namedBytes
	s.picked = slices.DeleteFunc(s.picked, func(e pick) bool {
		if e.Size > left || len(e.Path) > letters {
			return true
		}
		left, letters = left-e.Size, letters-len(e.Path)
		s.size += e.Size
		return false
	})
}

// paths is what to restore.
func (s *sampling) paths() []string {
	all := slices.Clone(s.named)
	for _, e := range s.picked {
		all = append(all, e.Path)
	}
	return all
}

func (s *sampling) write(e source.Entry) error {
	size := e.Size
	if e.Type == "dir" {
		size = -1
	}
	b := binary.AppendVarint(nil, size)
	b = binary.AppendVarint(b, e.ModTime.UnixNano())
	b = binary.AppendUvarint(b, uint64(len(e.Path)))
	_, err := s.out.Write(append(b, e.Path...))
	return err
}

// standIns puts an empty file of the right name, size and date in the place of each one
// that was not restored, and returns them. They take no space: their content is a hole.
// Their sticky bit is set, so that a command in a container can tell them apart too.
func (s *sampling) standIns(ctx context.Context, dir string) (*unopened, error) {
	f, err := os.Open(s.list)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	defer os.Remove(s.list)
	// Names come from the backup. Root keeps them inside the folder, whatever links it holds.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	u := &unopened{ids: map[fileID]struct{}{}, locked: map[string]fs.FileMode{}}
	in := bufio.NewReaderSize(f, 1<<20)
	for n := 0; ; n++ {
		if n%1024 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		size, err := binary.ReadVarint(in)
		if err == io.EOF {
			return u, u.relock(root)
		}
		date, err1 := binary.ReadVarint(in)
		length, err2 := binary.ReadUvarint(in)
		if err := errors.Join(err, err1, err2); err != nil {
			return nil, err
		}
		name := make([]byte, length)
		if _, err := io.ReadFull(in, name); err != nil {
			return nil, err
		}
		if err := u.standIn(root, filepath.FromSlash(string(name)), size, time.Unix(0, date)); err != nil {
			return nil, fmt.Errorf("could not note a file that was only looked up: %w", err)
		}
	}
}

func (u *unopened) standIn(root *os.Root, name string, size int64, date time.Time) error {
	if size < 0 {
		return u.mkdir(root, name)
	}
	f, err := create(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		if err = u.mkdir(root, filepath.Dir(name)); err == nil {
			f, err = create(root, name)
		}
	}
	if errors.Is(err, fs.ErrPermission) && u.unlock(root, filepath.Dir(name)) {
		f, err = create(root, name)
	}
	if errors.Is(err, fs.ErrExist) {
		return nil // it is in the sample
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := errors.Join(f.Truncate(size), f.Chmod(0o644|fs.ModeSticky)); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	u.files++
	u.bytes += size
	if id, ok := idOf(info); ok && size > 0 { // of an empty file, everything is known
		u.ids[id] = struct{}{}
	}
	return root.Chtimes(name, date, date)
}

func create(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
}

func (u *unopened) mkdir(root *os.Root, name string) error {
	err := root.MkdirAll(name, 0o755)
	// The deepest folder that is there is the one that may be read-only.
	for up := filepath.Dir(name); errors.Is(err, fs.ErrPermission); up = filepath.Dir(up) {
		if info, statErr := root.Lstat(up); statErr == nil && info.IsDir() {
			if !u.unlock(root, up) {
				return err
			}
			return root.MkdirAll(name, 0o755)
		}
		if up == "." {
			return err
		}
	}
	return err
}

// unlock lets files be put into a folder that was backed up read-only, until relock.
func (u *unopened) unlock(root *os.Root, dir string) bool {
	info, err := root.Lstat(dir)
	if _, done := u.locked[dir]; done || err != nil || !info.IsDir() || root.Chmod(dir, info.Mode().Perm()|0o700) != nil {
		return false
	}
	u.locked[dir] = info.Mode()
	return true
}

func (u *unopened) relock(root *os.Root) error {
	var errs []error
	for dir, mode := range u.locked {
		errs = append(errs, root.Chmod(dir, mode&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)))
	}
	return errors.Join(errs...)
}

// unopened knows the files of which only name, size and date are known.
type unopened struct {
	ids          map[fileID]struct{}
	files, bytes int64
	locked       map[string]fs.FileMode // read-only folders, with the mode to put back
}

type fileID struct{ dev, ino uint64 }

func idOf(info fs.FileInfo) (fileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{uint64(st.Dev), uint64(st.Ino)}, true
}

func (u *unopened) has(info fs.FileInfo) bool {
	id, ok := idOf(info)
	if ok {
		_, ok = u.ids[id]
	}
	return ok
}
