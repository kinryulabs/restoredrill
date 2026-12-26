package check

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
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
// files unless they ask for them, and the most recently modified match wins; equal
// times go to the name that sorts last, which suits names with dates in them.
//
// Links are followed as if root were "/", because that is what they meant on the
// machine that was backed up. os.Root refuses absolute links outright, so it cannot be
// used here. An error wraps ErrOutside, ErrDangling or fs.ErrNotExist when the path is
// not in the backup; anything else means it could not be looked up.
func Resolve(root, pattern string) (string, error) {
	rel, err := resolveRel(root, pattern)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, rel), nil
}

// resolveRel is Resolve, relative to root and slash-separated. "" is root itself.
func resolveRel(root, pattern string) (string, error) {
	if pattern == "" {
		return "", errEmptyPath
	}
	clean, err := cleanRel(pattern)
	if err != nil {
		return "", err
	}
	t := tree(root)
	found := []string{""}
	for _, part := range strings.Split(clean, "/") {
		if part == "" {
			continue
		}
		var next []string
		var firstErr error
		for _, at := range found {
			hits, err := t.match(at, part)
			if err != nil && (firstErr == nil || errors.Is(firstErr, fs.ErrNotExist)) {
				firstErr = err
			}
			next = append(next, hits...)
		}
		if len(next) == 0 {
			if firstErr == nil {
				firstErr = fs.ErrNotExist
			}
			return "", firstErr
		}
		found = next
	}
	if len(found) == 1 {
		return found[0], nil
	}
	best, bestTime := "", time.Time{}
	for i, f := range found {
		info, err := os.Lstat(t.host(f))
		if err != nil {
			continue
		}
		if m := info.ModTime(); i == 0 || m.After(bestTime) || (m.Equal(bestTime) && f > best) {
			best, bestTime = f, m
		}
	}
	if best == "" {
		return "", fs.ErrNotExist
	}
	return best, nil
}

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
func (t tree) match(at, part string) ([]string, error) {
	p, err := t.follow(at, part)
	if err == nil {
		return []string{p}, nil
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
	var hits []string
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
			hits = append(hits, p)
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
