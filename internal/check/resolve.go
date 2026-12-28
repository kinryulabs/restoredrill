package check

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kinryulabs/undisaster/internal/dated"
)

var (
	// ErrOutside means a path or link climbs out of the restored tree.
	ErrOutside = errors.New("leads outside the restored files")
	// ErrDangling means a link was restored but the thing it points to was not.
	ErrDangling = errors.New("is a link to something that is not in the restored files")

	errEmptyPath = errors.New("no path was given")
)

const maxLinks = 40 // as Linux does

// Resolve finds pattern in the restored tree and returns its real path, with every
// link below root already followed. Globs work per path component (no "**"), skip dot
// files unless they ask for them. The newest match wins: by the dates in the names if all
// have one, then by file time, then by the name that sorts last.
//
// Links are followed as if root were "/", because that is what they meant on the
// machine that was backed up. os.Root refuses absolute links outright, so it cannot be
// used here. An error wraps ErrOutside, ErrDangling or fs.ErrNotExist when the path is
// not in the backup; anything else means it could not be looked up.
func Resolve(root, pattern string) (string, error) {
	p, _, err := ResolveDated(root, pattern)
	return p, err
}

// ResolveDated also returns the date that the name has where the pattern has a wildcard,
// or zero.
func ResolveDated(root, pattern string) (string, time.Time, error) {
	rel, at, err := resolveDated(root, pattern)
	if err != nil {
		return "", at, err
	}
	return filepath.Join(root, rel), at, nil
}

// resolveRel is Resolve, relative to root and slash-separated. "" is root itself.
func resolveRel(root, pattern string) (string, error) {
	rel, _, err := resolveDated(root, pattern)
	return rel, err
}

func resolveDated(root, pattern string) (string, time.Time, error) {
	var none time.Time
	if pattern == "" {
		return "", none, errEmptyPath
	}
	clean, err := cleanRel(pattern)
	if err != nil {
		return "", none, err
	}
	t := tree(root)
	found := []hit{{}}
	for _, part := range strings.Split(clean, "/") {
		if part == "" {
			continue
		}
		var next []hit
		var firstErr error
		for _, at := range found {
			hits, err := t.match(at.path, part)
			if err != nil && (firstErr == nil || errors.Is(firstErr, fs.ErrNotExist)) {
				firstErr = err
			}
			for _, h := range hits {
				next = append(next, hit{h.path, at.name + "/" + h.name})
			}
		}
		if len(next) == 0 {
			if firstErr == nil {
				firstErr = fs.ErrNotExist
			}
			return "", none, firstErr
		}
		found = next
	}
	var dates []time.Time
	calendar := false
	if own, _ := dated.Times([]string{clean}); own == nil { // else the pattern names a date itself
		names := make([]string, len(found))
		for i, f := range found {
			names[i] = f.name
		}
		dates, calendar = dated.Times(names)
	}
	best, bestTime, bestDate := "", none, none
	for i, f := range found {
		var date time.Time
		if dates != nil {
			date = dates[i]
		}
		if len(found) == 1 {
			if !calendar {
				date = none
			}
			return f.path, date, nil
		}
		info, err := os.Lstat(t.host(f.path))
		if err != nil {
			continue
		}
		m := info.ModTime()
		if best == "" || cmp.Or(date.Compare(bestDate), m.Compare(bestTime), strings.Compare(f.path, best)) > 0 {
			best, bestTime, bestDate = f.path, m, date
		}
	}
	if best == "" {
		return "", none, fs.ErrNotExist
	}
	if !calendar { // good enough to put them in order, but not to tell their age
		bestDate = none
	}
	return best, bestDate, nil
}

// hit is a match, and what the wildcards in the pattern found on the way to it.
type hit struct{ path, name string }

// cleanRel makes p relative to the tree. Going above the top is an error.
func cleanRel(p string) (string, error) {
	p = path.Clean(strings.TrimLeft(p, "/"))
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", ErrOutside
	}
	if p == "." {
		p = ""
	}
	return p, nil
}

// tree is a restored tree. Paths in it are relative and slash-separated.
type tree string

func (t tree) host(rel string) string { return filepath.Join(string(t), rel) }

// match returns what one pattern component names inside the folder at.
func (t tree) match(at, part string) ([]hit, error) {
	p, err := t.follow(at, part)
	if err == nil {
		return []hit{{path: p}}, nil
	}
	if !strings.ContainsAny(part, `*?[\`) || !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if _, err := path.Match(part, ""); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(t.host(at))
	if err != nil {
		return nil, bare(err)
	}
	var hits []hit
	var firstErr error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && !strings.HasPrefix(part, ".") {
			continue
		}
		if ok, _ := path.Match(part, e.Name()); !ok {
			continue
		}
		p, err := t.follow(at, e.Name())
		if err == nil {
			hits = append(hits, hit{p, e.Name()})
		} else if firstErr == nil {
			firstErr = err
		}
	}
	return hits, firstErr
}

// follow walks rest from the folder at, resolving every link inside the tree.
// at must itself be free of links.
func (t tree) follow(at, rest string) (string, error) {
	todo := strings.Split(rest, "/")
	links := 0
	for len(todo) > 0 {
		part := todo[0]
		todo = todo[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if at == "" {
				return "", ErrOutside
			}
			if at = path.Dir(at); at == "." {
				at = ""
			}
			continue
		}
		next := path.Join(at, part)
		info, err := os.Lstat(t.host(next))
		if err != nil {
			err = bare(err)
			if links > 0 && errors.Is(err, fs.ErrNotExist) {
				return "", ErrDangling
			}
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			at = next
			continue
		}
		if links++; links > maxLinks {
			return "", ErrDangling
		}
		target, err := os.Readlink(t.host(next))
		if err != nil {
			return "", bare(err)
		}
		if strings.HasPrefix(target, "/") {
			at = ""
		}
		todo = append(strings.Split(target, "/"), todo...)
	}
	return at, nil
}

// bare drops the host path from an error, and folds the ways a path can fail to
// exist into fs.ErrNotExist.
func bare(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	for _, e := range []error{fs.ErrNotExist, syscall.ENOTDIR, syscall.ENAMETOOLONG, syscall.EINVAL} {
		if errors.Is(err, e) {
			return fs.ErrNotExist
		}
	}
	return err
}

// notThere tells "the backup lacks it" from "it could not be looked up".
func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrOutside) || errors.Is(err, ErrDangling)
}

// Nearby says how much of a path that is not there does exist, and what lies there
// instead. A wrong path in the config is the likeliest mistake of all, and the restored
// copy is gone by the time anybody could look. It returns "" when there is nothing to say.
func Nearby(root, pattern string) string {
	clean, err := cleanRel(pattern)
	if err != nil || clean == "" {
		return ""
	}
	parts := strings.Split(clean, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		at, err := resolveRel(root, "/"+strings.Join(parts[:i], "/"))
		if err != nil {
			continue
		}
		entries, err := os.ReadDir(tree(root).host(at))
		if err != nil {
			return ""
		}
		where := "The top level"
		if i > 0 {
			where = show(strings.Join(parts[:i], "/"))
		}
		if len(entries) == 0 {
			return " " + where + " is empty."
		}
		const most = 5
		var names []string
		for _, e := range entries[:min(len(entries), most)] {
			names = append(names, show(e.Name()))
		}
		more := ""
		if n := len(entries) - most; n > 0 {
			more = " and " + count(int64(n)) + " more"
		}
		return " " + where + " holds " + strings.Join(names, ", ") + more + "."
	}
	return ""
}
