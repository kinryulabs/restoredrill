package drill

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/kinryulabs/restoredrill/internal/check"
	"github.com/kinryulabs/restoredrill/internal/disk"
	"github.com/kinryulabs/restoredrill/internal/model"
)

const dumpInContainer = "/tmp/restoredrill.dump"

// Values reach these scripts as positional arguments, so they are never parsed as shell.
// Errors go to stdout, where Exec returns all of them and not just the tail. The last
// line is always the client's own exit status. Messages are forced into English,
// because they are read below.
const (
	report   = `; printf '\nexit=%s\n' "$?"`
	psqlLoad = `export LC_ALL=C PGOPTIONS='-c lc_messages=C'
psql -X -q -U "$1" -d "$2" -f ` + dumpInContainer + ` 2>&1 >/dev/null` + report
	pgRestore = `export LC_ALL=C PGOPTIONS='-c lc_messages=C'
pg_restore --no-owner --no-acl -U "$1" -d "$2" ` + dumpInContainer + ` 2>&1 >/dev/null` + report
	mysqlLoad = `read -r MYSQL_PWD; export MYSQL_PWD LC_ALL=C
c=mariadb; command -v $c >/dev/null 2>&1 || c=mysql
$c --user="$1" "$2" < ` + dumpInContainer + ` 2>&1 >/dev/null` + report
)

func (r *Runner) load(ctx context.Context, svc model.Service, id string, p plan) error {
	const claim = "The database dump loads"
	l := svc.Load
	if err := r.Engine.CopyIn(ctx, id, p.dump, dumpInContainer); err != nil {
		r.logf("--- %v ---", err)
		return unproven(claim, "Could not copy the dump into the container. Run with --verbose to see why.")
	}
	os.Remove(p.dump)

	script, stdin := psqlLoad, []byte(nil)
	switch {
	case l.Engine == "mysql":
		script, stdin = mysqlLoad, []byte(l.Password+"\n")
	case p.custom:
		script = pgRestore
	}
	out, err := r.Engine.Exec(ctx, id, []string{"sh", "-c", script, "sh", l.User, l.Database}, stdin)
	if err != nil {
		r.logf("--- database client: %v ---", err)
		return unproven(claim, "The database client could not be run in %s. Run with --verbose to see why.", svc.Name)
	}
	err = judgeLoad(out)
	if err != nil {
		r.logf("--- database client ---\n%s\n---", out)
	}
	return err
}

var (
	errorLine = regexp.MustCompile(`(?:^|: )(?:error|ERROR|FATAL|PANIC|fatal):|^ERROR \d+`)
	// The client never got to load anything, or lost the server.
	noServer = regexp.MustCompile(`(?:FATAL|PANIC):|connection to server|server closed the connection|^ERROR (?:1044|1045|1049|2002|2003|2005|2006|2013)\b`)
	tooNew   = regexp.MustCompile(`unsupported version \(.*\) in file header`)
	// Differences between the drill's database server and the real one, not lost data.
	// Roles are not recreated here; pg_dumpall drops and creates the database it runs in;
	// newer dumps name settings and psql commands that older servers do not know.
	harmless = regexp.MustCompile(`ERROR:\s+(?:` + strings.Join([]string{
		`role "[^"]*" (?:does not exist|already exists|cannot be dropped.*)`,
		`current user cannot be dropped`,
		`database "[^"]*" (?:does not exist|already exists)`,
		`cannot drop the currently open database`,
		`unrecognized configuration parameter "(?:transaction_timeout|idle_in_transaction_session_timeout|default_table_access_method|row_security|xmloption)"`,
	}, "|") + `)$|error: invalid command \\(?:un)?restrict$`)
)

// judgeLoad reads a load script's output. Row contents can appear in it, so nothing of
// it goes into the result.
func judgeLoad(out string) error {
	const claim = "The database dump loads"
	out = strings.TrimRight(out, "\n")
	cut := strings.LastIndex(out, "exit=")
	if cut < 0 {
		return unproven(claim, "The database client was interrupted.")
	}
	code, err := strconv.Atoi(out[cut+len("exit="):])
	if err != nil {
		return unproven(claim, "The database client was interrupted.")
	}
	var bad, ignored int
	for _, line := range strings.Split(out[:cut], "\n") {
		line = strings.TrimSpace(line)
		switch {
		case noServer.MatchString(line):
			return unproven(claim, "The database client could not work with the database server. Check the database and user in the recipe; run with --verbose to see the message.")
		case tooNew.MatchString(line):
			return unproven(claim, "The dump was made by a newer database version than the image in this drill. Set the image to the version of the live server.")
		case harmless.MatchString(line):
			ignored++
		case errorLine.MatchString(line):
			bad++
		}
	}
	switch {
	case code == 126 || code == 127:
		return unproven(claim, "The image has no working client for this kind of dump.")
	case code > 128:
		return unproven(claim, "The database client was killed while loading, perhaps for lack of memory.")
	case bad == 1:
		return failed(claim, "The database reported an error while loading the dump, so data may be missing. Run with --verbose to see it.")
	case bad > 1:
		return failed(claim, "The database reported %d errors while loading the dump, so data may be missing. Run with --verbose to see them.", bad)
	// pg_restore exits with 1 after errors it carried on from, and those were all harmless.
	case code == 0, code == 1 && ignored > 0 && strings.Contains(out, "errors ignored on restore"):
		return nil
	}
	return unproven(claim, "The database client stopped with status %d. Run with --verbose to see why.", code)
}

// findDump unpacks the dump at pattern in the restored tree to dst.
func findDump(ctx context.Context, root, pattern, dst string) (custom bool, err error) {
	path, err := check.Resolve(root, pattern)
	if err != nil {
		return false, failed("The database dump is there", "The backup does not contain the database dump %s.", pattern)
	}
	free, err := disk.Free(filepath.Dir(dst))
	if err != nil {
		return false, err
	}
	return unpack(ctx, path, dst, free-disk.Margin)
}

// ctxReader stops a long copy when the drill is stopped.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// unpack writes the dump, decompressed, to dst. It rejects empty and cut-off dumps,
// which a database client would load without complaint.
func unpack(ctx context.Context, src, dst string, limit int64) (custom bool, err error) {
	const claim = "The database dump is complete"
	in, err := check.OpenFile(src)
	if err != nil {
		return false, unproven(claim, "The dump %s could not be opened as a file.", filepath.Base(src))
	}
	defer in.Close()
	br := bufio.NewReaderSize(ctxReader{ctx, in}, 1<<16)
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
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var pe *os.PathError // reading or writing here failed, not the decompression
	if errors.As(err, &pe) {
		return false, unproven(claim, "The dump could not be unpacked: %v", pe.Err)
	}
	if err != nil {
		return false, failed(claim, "The dump %s is damaged or cut off: %v", filepath.Base(src), err)
	}
	if n > limit {
		return false, unproven(claim, "The unpacked dump does not fit on the disk.")
	}
	if len(bytes.TrimSpace(ends.head)) == 0 {
		return false, failed(claim, "The dump %s is empty.", filepath.Base(src))
	}
	// pg_restore loads a cut-off tar archive without a word, so it could not be trusted.
	if len(ends.head) >= 262 && string(ends.head[257:262]) == "ustar" {
		return false, unproven(claim, "The dump is a tar archive, in which missing data cannot be noticed. Make it with pg_dump --format=custom instead.")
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
