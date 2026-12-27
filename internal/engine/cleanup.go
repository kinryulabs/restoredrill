package engine

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MarkerFile must sit directly inside a folder before RemoveTree will delete it.
// The caller creates it, and must mount only what is below that folder.
const MarkerFile = ".undisaster-run"

// list returns IDs (names, for volumes) of kind that carry our labels. runID ""
// means every run in this engine's scope.
func (c *cli) list(ctx context.Context, kind, runID string) ([]string, error) {
	filter, format := c.label+".scope="+c.scope, "{{.ID}}"
	if runID != "" {
		filter = c.label + ".run=" + runID
	}
	args := []string{kind, "ls", "--filter=label=" + filter}
	switch kind {
	case "container":
		args = append(args, "--all", "--no-trunc")
	case "network":
		args = append(args, "--no-trunc")
	case "volume":
		format = "{{.Name}}"
	}
	out, err := c.run(ctx, nil, nil, append(args, "--format="+format)...)
	return strings.Fields(out), err
}

// Cleanup implements model.Engine. It can be repeated, and carries on past
// errors. After a cancelled drill, pass a fresh context: a cancelled one stops
// Cleanup too. runID "" also removes runs that are still active in this engine's
// scope, so the caller must make sure there are none.
func (c *cli) Cleanup(ctx context.Context, runID string) error {
	if runID != "" && !runIDRe.MatchString(runID) {
		return fmt.Errorf("bad run ID %q", runID)
	}
	defer c.lockRun(runID)()
	c.mu.Lock()
	if runID == "" {
		clear(c.helpers)
		c.nets.Clear()
	} else {
		delete(c.helpers, runID)
		c.nets.Delete(runID)
	}
	c.mu.Unlock()
	var errs []error
	for _, kind := range []string{"container", "volume", "network"} {
		ids, err := c.list(ctx, kind, runID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, id := range ids {
			if err := c.remove(ctx, kind, id, runID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// remove deletes one item after reading its labels again: the filter alone is
// not trusted with other people's containers.
func (c *cli) remove(ctx context.Context, kind, id, runID string) error {
	o, err := c.inspect(ctx, kind, id)
	if err != nil {
		return c.unlessGone(ctx, kind, id, runID, err)
	}
	l := o.labels()
	if !c.owned(l) || (runID != "" && l[c.label+".run"] != runID) {
		return nil
	}
	if kind == "container" {
		id = o.ID // the caller may have given a name; unlessGone compares IDs
	}
	_, err = c.run(ctx, nil, nil, c.removeArgs(kind, id)...)
	return c.unlessGone(ctx, kind, id, runID, err)
}

func (c *cli) removeArgs(kind, id string) []string {
	switch kind {
	case "container":
		a := []string{"container", "rm", "--force", "--volumes"}
		if c.bin == "podman" {
			a = append(a, "--time=0") // docker always kills at once
		}
		return append(a, id)
	default:
		// Never forced: podman would remove containers that are not ours along
		// with the network or volume they use.
		return []string{kind, "rm", id}
	}
}

// unlessGone drops err when the item no longer exists.
func (c *cli) unlessGone(ctx context.Context, kind, id, runID string, err error) error {
	if err == nil {
		return nil
	}
	ids, lerr := c.list(ctx, kind, runID)
	if lerr != nil {
		return err
	}
	for _, x := range ids {
		if x == id {
			return err
		}
	}
	return nil
}

// RemoveTree deletes dir. It refuses anything that is not an absolute path to a
// real folder, at least three levels deep, holding MarkerFile and with nothing
// mounted inside. Call Cleanup first, so that no container is still writing. A
// folder that does not exist is not an error.
//
// The marker goes last, so an interrupted removal can be repeated.
func (c *cli) RemoveTree(ctx context.Context, dir string) error {
	return removeTree(ctx, dir, c)
}

// RemoveOwn is RemoveTree without an engine. Files that belong to container users stay,
// and with them the marker, so that a later run with an engine can finish.
func RemoveOwn(ctx context.Context, dir string) error { return removeTree(ctx, dir, nil) }

func removeTree(ctx context.Context, dir string, c *cli) error {
	real, err := checkTree(dir)
	if errors.Is(err, errGone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("refusing to delete %q: %w", dir, err)
	}
	if err := removeContents(ctx, real); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var args []string
		if c != nil {
			args = c.removeTreeArgs(real)
		}
		if args == nil {
			return leftovers(real)
		}
		// Not trusted blindly: the check below decides.
		_, ferr := c.run(ctx, nil, nil, args...)
		if left := leftovers(real); left != nil {
			if ferr != nil { // its text can name restored files
				return fmt.Errorf("%w, not even through %s", left, c.bin)
			}
			return left
		}
	}
	if err := os.Remove(filepath.Join(real, MarkerFile)); err != nil {
		return err
	}
	return os.Remove(real)
}

var errGone = errors.New("does not exist")

// checkTree applies every refusal and returns dir with parent symlinks resolved.
func checkTree(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.ContainsRune(dir, 0) {
		return "", errors.New("not a clean absolute path")
	}
	if depth(dir) < 3 {
		return "", errors.New("too close to the top of the file system")
	}
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", errGone
	}
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("it is a symlink")
	}
	if !fi.IsDir() {
		return "", errors.New("not a folder")
	}
	// A parent may be a symlink, as /home is on some systems, so the rules must
	// also hold for where the path really leads.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if depth(real) < 3 {
		return "", errors.New("too close to the top of the file system")
	}
	for _, get := range []func() (string, error){os.UserHomeDir, os.Getwd} {
		p, err := get()
		if err != nil {
			continue
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		if within(real, p) {
			return "", errors.New("it contains the home or current folder")
		}
	}
	m, err := os.Lstat(filepath.Join(real, MarkerFile))
	if err != nil {
		return "", fmt.Errorf("no %s file in it", MarkerFile)
	}
	if !m.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", MarkerFile)
	}
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if m := mountWithin(string(info), real); m != "" {
		return "", fmt.Errorf("%s is a mount point", m)
	}
	return real, nil
}

func depth(p string) int {
	n := 0
	for _, s := range strings.Split(p, string(filepath.Separator)) {
		if s != "" {
			n++
		}
	}
	return n
}

// within reports whether p is dir or below it.
func within(dir, p string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// mountWithin returns the first mount point at or below dir. A mounted file
// system would otherwise be emptied along with the tree.
func mountWithin(mountinfo, dir string) string {
	for _, line := range strings.Split(mountinfo, "\n") {
		if f := strings.Fields(line); len(f) > 4 {
			if p := unescapeMount(f[4]); within(dir, p) {
				return p
			}
		}
	}
	return ""
}

// unescapeMount decodes the \040 style octal escapes of mountinfo.
func unescapeMount(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// removeContents deletes everything in dir except the marker. os.RemoveAll works
// relative to open folders and does not follow symlinks.
func removeContents(ctx context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
	errs := []error{err}
	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e.Name() != MarkerFile {
			errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	return errors.Join(errs...)
}

func leftovers(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != MarkerFile {
			return fmt.Errorf("could not delete everything in %s", dir)
		}
	}
	return nil
}

// removeTreeArgs is the way to delete files owned by container users, or nil
// when there is none. rm does not follow symlinks.
func (c *cli) removeTreeArgs(real string) []string {
	find := func(dir string) []string {
		return []string{dir, "-mindepth", "1", "-maxdepth", "1", "!", "-name", MarkerFile,
			"-exec", "rm", "-rf", "--", "{}", "+"}
	}
	if c.bin == "podman" {
		if !c.rootless {
			return nil
		}
		return append([]string{"unshare", "find"}, find(real)...)
	}
	var mount strings.Builder
	w := csv.NewWriter(&mount)
	_ = w.Write([]string{"type=bind", "source=" + real, "target=/tree"}) // a Builder cannot fail
	w.Flush()
	a := append([]string{"run", "--rm", "--pull=never", "--network=none"}, c.labels("remove-tree")...)
	a = append(a, "--read-only", "--cap-drop=ALL", "--cap-add=DAC_OVERRIDE", "--cap-add=FOWNER",
		"--security-opt=no-new-privileges", "--security-opt=label=disable", "--user=0",
		"--mount="+strings.TrimSpace(mount.String()), "--entrypoint=find", helperImage)
	return append(a, find("/tree")...)
}
