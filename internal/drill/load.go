package drill

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kinryulabs/restoredrill/internal/check"
	"github.com/kinryulabs/restoredrill/internal/model"
)

const dumpInContainer = "/tmp/restoredrill.dump"

// Values reach these scripts as positional arguments, so they are never parsed as shell.
// Errors are sent to stdout, where Exec returns all of them and not just the tail.
const (
	psqlScript = `psql -X -q -U "$1" -d "$2" -f ` + dumpInContainer + ` 2>&1 >/dev/null || true`
	pgRestore  = `pg_restore --no-owner --no-acl -U "$1" -d "$2" ` + dumpInContainer + ` 2>&1 >/dev/null || true`
	mysqlLoad  = `read -r MYSQL_PWD; export MYSQL_PWD
c=mariadb; command -v $c >/dev/null 2>&1 || c=mysql
$c --user="$1" "$2" < ` + dumpInContainer + ` 2>&1 >/dev/null || true`
)

func (r *Runner) load(ctx context.Context, runDir string, env *model.Env, svc model.Service, id string) error {
	const claim = "The database dump loads"
	l := svc.Load
	path, err := check.Resolve(env.Root, l.Dump)
	if err != nil {
		return failed(claim, "The backup does not contain the database dump %s.", l.Dump)
	}
	plain := filepath.Join(runDir, "dump")
	limit := freeBytes(runDir) - spaceMargin
	custom, err := unpack(path, plain, limit)
	if err != nil {
		return err
	}
	defer os.Remove(plain)
	if err := r.Engine.CopyIn(ctx, id, plain, dumpInContainer); err != nil {
		return unproven(claim, "Could not copy the dump into the container: %v", err)
	}

	var out string
	switch {
	case l.Engine == "mysql":
		out, err = r.Engine.Exec(ctx, id, []string{"sh", "-c", mysqlLoad, "sh", l.User, l.Database}, []byte(l.Password+"\n"))
	case custom:
		out, err = r.Engine.Exec(ctx, id, []string{"sh", "-c", pgRestore, "sh", l.User, l.Database}, nil)
	default:
		out, err = r.Engine.Exec(ctx, id, []string{"sh", "-c", psqlScript, "sh", l.User, l.Database}, nil)
	}
	if err != nil {
		r.logf("--- database client: %v ---", err)
		return unproven(claim, "The database client could not be run in %s. Run with --verbose to see why.", svc.Name)
	}
	n, first := loadErrors(out)
	if n > 0 {
		r.logf("--- database errors ---\n%s\n---", out)
		return failed(claim, "The database reported %d errors while loading the dump. The first: %s", n, first)
	}
	return nil
}

var (
	errorLine = regexp.MustCompile(`(?i)\b(error|fatal)\b.*:`)
	// Differences between the drill's database server and the real one, not lost data:
	// roles are not recreated here, and pg_dumpall drops and creates what it runs in.
	harmless = regexp.MustCompile(`role "[^"]*" (does not exist|already exists|cannot be dropped)|current user cannot be dropped|database "[^"]*" (does not exist|already exists)|cannot drop the currently open database|errors ignored on restore`)
	// Quoted values in database errors can be row contents.
	quoted = regexp.MustCompile(`'[^']*'|=\([^)]*\)`)
)

func loadErrors(out string) (n int, first string) {
	for _, line := range strings.Split(out, "\n") {
		if !errorLine.MatchString(line) || harmless.MatchString(line) {
			continue
		}
		if n++; n == 1 {
			first = quoted.ReplaceAllString(strings.TrimSpace(line), "…")
			if len(first) > 200 {
				first = strings.ToValidUTF8(first[:200], "") + "…"
			}
		}
	}
	return n, first
}

// unpack writes the dump, decompressed, to dst. It rejects empty and cut-off dumps,
// which a database client would load without complaint.
func unpack(src, dst string, limit int64) (custom bool, err error) {
	const claim = "The database dump is complete"
	in, err := os.Open(src)
	if err != nil {
		return false, unproven(claim, "Could not open the dump: %v", err)
	}
	defer in.Close()
	br := bufio.NewReaderSize(in, 1<<16)
	head, _ := br.Peek(8)
	var rd io.Reader = br
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		if rd, err = gzip.NewReader(br); err != nil {
			return false, failed(claim, "The dump %s is not a readable gzip file.", filepath.Base(src))
		}
	case bytes.HasPrefix(head, []byte("BZh")):
		rd = bzip2.NewReader(br)
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}), bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z'}):
		return false, unproven(claim, "The dump is compressed with zstd or xz, which restoredrill cannot read yet. Use gzip, or leave it to the backup tool to compress.")
	}
	// The run folder is private; the container's user must be able to read the copy.
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return false, err
	}
	defer out.Close()
	ends := &headTail{}
	n, err := io.Copy(io.MultiWriter(out, ends), io.LimitReader(rd, max(limit, 0)+1))
	if err != nil {
		return false, failed(claim, "The dump %s is damaged or cut off: %v", filepath.Base(src), err)
	}
	if n > limit {
		return false, unproven(claim, "The unpacked dump does not fit on the disk.")
	}
	if len(bytes.TrimSpace(ends.head)) == 0 {
		return false, failed(claim, "The dump %s is empty.", filepath.Base(src))
	}
	if bytes.HasPrefix(ends.head, []byte("PGDMP")) {
		return true, nil // pg_restore notices a cut-off archive by itself
	}
	for _, m := range [][2]string{
		{"-- PostgreSQL database cluster dump", "-- PostgreSQL database cluster dump complete"},
		{"-- PostgreSQL database dump", "-- PostgreSQL database dump complete"},
		{"-- MySQL dump", "-- Dump completed"},
		{"-- MariaDB dump", "-- Dump completed"},
	} {
		if bytes.Contains(ends.head, []byte(m[0])) {
			if !bytes.Contains(ends.tail, []byte(m[1])) {
				return false, failed(claim, "The dump %s stops before its end, so data is missing from it.", filepath.Base(src))
			}
			break
		}
	}
	return false, out.Close()
}

// headTail keeps the first and last 4 KB written to it.
type headTail struct{ head, tail []byte }

func (h *headTail) Write(p []byte) (int, error) {
	const size = 4096
	if room := size - len(h.head); room > 0 {
		h.head = append(h.head, p[:min(room, len(p))]...)
	}
	if len(p) >= size {
		h.tail = append(h.tail[:0], p[len(p)-size:]...)
	} else {
		h.tail = append(h.tail, p...)
		if len(h.tail) > size {
			h.tail = append(h.tail[:0], h.tail[len(h.tail)-size:]...)
		}
	}
	return len(p), nil
}
