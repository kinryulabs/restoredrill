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
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/check"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

const dumpInContainer = "/tmp/undisaster.dump"

// Values reach these scripts as positional arguments, so they are never parsed as shell.
// Errors go to stdout, where Exec returns all of them and not just the tail. The last
// line is always the client's own exit status. Messages are forced into English,
// because they are read below.
const (
	report = `; printf '\nexit=%s\n' "$?"`
	// Only a superuser may choose the language of messages.
	postgresEnv = `export LC_ALL=C
[ "$(psql -X -tAq -U "$1" -d "$2" -c 'show is_superuser' 2>/dev/null)" != on ] || export PGOPTIONS='-c lc_messages=C'
printf 'server='; psql -X -tAq -U "$1" -d "$2" -c 'show server_version' 2>/dev/null; echo
`
	psqlLoad  = postgresEnv + `psql -X -q -U "$1" -d "$2" -f ` + dumpInContainer + ` 2>&1 >/dev/null` + report
	pgRestore = postgresEnv + `pg_restore -l ` + dumpInContainer + ` 2>/dev/null | grep -i 'dumped from database version'
pg_restore --no-owner --no-acl -U "$1" -d "$2" ` + dumpInContainer + ` 2>&1 >/dev/null` + report
	mysqlLoad = `read -r MYSQL_PWD; export MYSQL_PWD LC_ALL=C
c=mariadb; command -v $c >/dev/null 2>&1 || c=mysql
$c --user="$1" "$2" < ` + dumpInContainer + ` 2>&1 >/dev/null` + report
)

func (r *Runner) load(ctx context.Context, svc model.Service, id string, p plan) error {
	const claim = "The database dump loads"
	l := svc.Load
	if err := r.Engine.CopyIn(ctx, id, p.file, dumpInContainer); err != nil {
		r.logf("--- %v ---", err)
		return unproven(claim, "Could not copy the dump into the container. Run with --verbose to see why.")
	}
	os.Remove(p.file)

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
	err = judgeLoad(out, p.version)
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
	// The dump needs something that this server was not built with.
	noExtension = regexp.MustCompile(`(?:extension "([\w-]+)" is not available|could not open extension control file ".*/([\w-]+)\.control"|could not access file "(?:\$libdir/)?([\w./-]+)")`)
	otherServer = regexp.MustCompile(`unrecognized (?:configuration )?parameter "|unrecognized privilege type|must be loaded via shared_preload_libraries`)
	serverLine  = regexp.MustCompile(`(?m)^server=(\d+)\S*`)
	dumpedFrom  = regexp.MustCompile(`(?i)dumped from database version:? (\d+)\S*`)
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
func judgeLoad(out, dumpVersion string) error {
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
	var bad, ignored, foreign int
	extension := ""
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
			if m := noExtension.FindStringSubmatch(line); m != nil && extension == "" {
				extension = m[1] + m[2] + m[3]
			}
			if otherServer.MatchString(line) {
				foreign++
			}
		}
	}
	switch {
	case code == 126 || code == 127:
		return unproven(claim, "The image has no working client for this kind of dump.")
	case code > 128:
		return unproven(claim, "The database client was killed while loading, perhaps for lack of memory.")
	case extension != "":
		return unproven(claim, "The dump needs the database extension %s, which the image in this drill does not have. Set the image to the one the live server uses.", strconv.Quote(extension))
	case bad > 0 && newer(dumpVersion, out):
		return unproven(claim, "The dump comes from database version %s, which is newer than the image in this drill, and it did not load without errors. Set the image to the version of the live server.", dumpVersion)
	case bad > 0 && bad == foreign:
		return unproven(claim, "The dump uses settings that the database in this drill does not know. Set the image to exactly the one the live server uses.")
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

// newer reports whether the dump comes from a later major version than the server's.
func newer(dumpVersion, out string) bool {
	if dumpVersion == "" { // a custom archive says it through pg_restore
		if m := dumpedFrom.FindStringSubmatch(out); m != nil {
			dumpVersion = m[1]
		}
	}
	m := serverLine.FindStringSubmatch(out)
	if m == nil {
		return false
	}
	server, err1 := strconv.Atoi(m[1])
	dump, err2 := strconv.Atoi(dumpVersion)
	return err1 == nil && err2 == nil && dump > server
}

// findDump unpacks the dump at pattern in the restored tree to dst.
func findDump(ctx context.Context, root, pattern, dst string) (d dump, err error) {
	path, err := check.Resolve(root, pattern)
	if err != nil {
		return dump{}, failed("The database dump is there", "The backup does not contain the database dump %s.", pattern)
	}
	free, err := disk.Free(filepath.Dir(dst))
	if err != nil {
		return dump{}, err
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

// dump is what has been found out about a dump file.
type dump struct {
	custom  bool   // pg_dump's own archive format
	version string // major version of the PostgreSQL server it was made from, if it says so
}

// unpack writes the dump, decompressed, to dst. It rejects empty and cut-off dumps,
// which a database client would load without complaint.
func unpack(ctx context.Context, src, dst string, limit int64) (d dump, err error) {
	const claim = "The database dump is complete"
	in, err := check.OpenFile(src)
	if err != nil {
		return dump{}, unproven(claim, "The dump %s could not be opened as a file.", filepath.Base(src))
	}
	defer in.Close()
	br := bufio.NewReaderSize(ctxReader{ctx, in}, 1<<16)
	head, _ := br.Peek(8)
	var rd io.Reader = br
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		if rd, err = gzip.NewReader(br); err != nil {
			return dump{}, failed(claim, "The dump %s is not a readable gzip file.", filepath.Base(src))
		}
	case bytes.HasPrefix(head, []byte("BZh")):
		rd = bzip2.NewReader(br)
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}), bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z'}):
		tool := "xz"
		if head[0] == 0x28 {
			tool = "zstd"
		}
		if _, err := exec.LookPath(tool); err != nil {
			return dump{}, unproven(claim, "The dump is compressed with %s, which is not installed here.", tool)
		}
		p := startUnpacker(ctx, tool, br)
		defer p.Close()
		rd = p
	}
	// The run folder is private; the container's user must be able to read the copy.
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return dump{}, err
	}
	defer out.Close()
	ends := &headTail{}
	n, err := io.Copy(io.MultiWriter(out, ends), io.LimitReader(rd, max(limit, 0)+1))
	if ctx.Err() != nil {
		return dump{}, ctx.Err()
	}
	var pe *os.PathError // reading or writing here failed, not the decompression
	if errors.As(err, &pe) {
		return dump{}, unproven(claim, "The dump could not be unpacked: %v", pe.Err)
	}
	if err != nil {
		return dump{}, failed(claim, "The dump %s is damaged or cut off: %v", filepath.Base(src), err)
	}
	if n > limit {
		return dump{}, unproven(claim, "The unpacked dump does not fit on the disk.")
	}
	if len(bytes.TrimSpace(ends.head)) == 0 {
		return dump{}, failed(claim, "The dump %s is empty.", filepath.Base(src))
	}
	// pg_restore loads a cut-off tar archive without a word, so it could not be trusted.
	if len(ends.head) >= 262 && string(ends.head[257:262]) == "ustar" {
		return dump{}, unproven(claim, "The dump is a tar archive, in which missing data cannot be noticed. Make it with pg_dump --format=custom instead.")
	}
	if bytes.HasPrefix(ends.head, []byte("PGDMP")) {
		return dump{custom: true}, out.Close() // pg_restore notices a cut-off archive by itself
	}
	for _, m := range [][2]string{
		{"-- PostgreSQL database cluster dump", "-- PostgreSQL database cluster dump complete"},
		{"-- PostgreSQL database dump", "-- PostgreSQL database dump complete"},
		{"-- MySQL dump", "-- Dump completed"},
		{"-- MariaDB dump", "-- Dump completed"},
	} {
		if bytes.Contains(ends.head, []byte(m[0])) {
			if !bytes.Contains(ends.tail, []byte(m[1])) {
				return dump{}, failed(claim, "The dump %s stops before its end, so data is missing from it.", filepath.Base(src))
			}
			break
		}
	}
	if m := dumpedFrom.FindSubmatch(ends.head); m != nil {
		d.version = string(m[1])
	}
	return d, out.Close()
}

// unpacker reads what a program makes of its input. A failure of the program shows up
// as an error at the end.
type unpacker struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func startUnpacker(ctx context.Context, tool string, in io.Reader) *unpacker {
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	cmd := exec.CommandContext(ctx, tool, "--decompress", "--stdout", "--quiet")
	cmd.Stdin, cmd.Stdout = in, w
	cmd.WaitDelay = 5 * time.Second
	go func() {
		if err := cmd.Run(); err != nil {
			w.CloseWithError(errors.New(tool + " cannot decompress it"))
			return
		}
		w.Close()
	}()
	return &unpacker{r, cancel}
}

func (u *unpacker) Close() error {
	u.cancel()
	return u.ReadCloser.Close()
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
