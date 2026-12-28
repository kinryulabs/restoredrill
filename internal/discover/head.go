package discover

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const headSize = 1 << 20

// Look takes in the contents of a file that Peek named, unless IsSQLite says that it is
// one for LookSQLite.
func (s *Scan) Look(ctx context.Context, name string, r io.Reader) {
	if s.lookSettings(name, r) {
		return
	}
	for _, d := range s.dumps {
		if d.newest.Path == name {
			d.head = readHeader(ctx, r)
			return
		}
	}
}

// header is what the start of a dump says about it.
type header struct {
	engine      string // postgres, mysql or mongodb; "" when it is none of their dumps
	mariaDB     bool
	cluster     bool // from pg_dumpall
	server      string
	tool        string // version of pg_dump, which can be newer than the server
	database    string // for mysql and postgres, only when the dump creates it itself
	tables      []string
	collections []string // database.collection
	prefix      string   // of Nextcloud's tables
	prefixes    []string // of WordPress's; several sites can share a database
	app         string
	version     string // of the app
	name        string // of the database it was made from, which is not always said
	cut         bool   // there was more than was read, so tables may be missing
}

// readHeader reads the first megabyte, unpacked, and of a dump by mysqldump more: it has
// each table's rows right behind it.
func readHeader(ctx context.Context, in io.Reader) *header {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	br := bufio.NewReader(in)
	magic, _ := br.Peek(6)
	var r io.Reader = br
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		z, err := gzip.NewReader(br)
		if err != nil {
			return &header{}
		}
		r = z
	case bytes.HasPrefix(magic, []byte("BZh")):
		r = bzip2.NewReader(br)
	case bytes.HasPrefix(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}), bytes.HasPrefix(magic, []byte{0xfd, '7', 'z', 'X', 'Z'}):
		tool := "xz"
		if magic[0] == 0x28 {
			tool = "zstd"
		}
		cmd := exec.CommandContext(ctx, tool, "--decompress", "--stdout", "--quiet")
		cmd.Stdin, cmd.WaitDelay = br, 5*time.Second
		out, err := cmd.StdoutPipe()
		if err != nil || cmd.Start() != nil {
			return nil // as if it had not been looked into
		}
		h := parse(ctx, out)
		cancel()
		_ = cmd.Wait() // it was stopped halfway
		return h
	}
	return parse(ctx, r)
}

func parse(ctx context.Context, r io.Reader) *header {
	text, _ := io.ReadAll(io.LimitReader(r, headSize)) // a dump that breaks off still has a start
	h := parseHeader(text)
	if h.engine == "mysql" && len(text) == headSize {
		h.moreTables(ctx, io.MultiReader(bytes.NewReader(text), r))
	}
	h.recognise()
	return h
}

// moreTables goes through the lines of a dump by mysqldump, where a value cannot start one.
func (h *header) moreTables(ctx context.Context, r io.Reader) {
	left := &io.LimitedReader{R: r, N: 512 << 20}
	defer func() { h.cut = left.N == 0 }()
	rd := bufio.NewReaderSize(left, 1<<16)
	for ctx.Err() == nil {
		line, err := rd.ReadSlice('\n')
		h.addTables(line, false)
		if m := forgejoRow.FindSubmatch(line); m != nil {
			h.version = string(m[1])
		}
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = rd.ReadSlice('\n')
		}
		if err != nil {
			return
		}
	}
}

var (
	pgServer    = regexp.MustCompile(`(?m)^-- Dumped from database version (\d+(?:\.\d+)*)`)
	pgTool      = regexp.MustCompile(`(?m)^-- Dumped by pg_dump(?:all)? version (\d+(?:\.\d+)*)`)
	pgCreates   = regexp.MustCompile(`(?m)^CREATE DATABASE (?:"([^"\n]+)"|(\S+)) WITH`)
	myServer    = regexp.MustCompile(`(?m)^-- Server version\s+(\d+\.\d+)`)
	myCreates   = regexp.MustCompile("(?m)^USE `([^`\n]+)`;")
	createTable = regexp.MustCompile("CREATE (?:UNLOGGED )?TABLE (?:IF NOT EXISTS )?(?:\"?[\\w$-]+\"?\\.)?[`\"]?([\\w$-]{1,64})[`\"]?\\s*\\(")
	tableLine   = regexp.MustCompile("(?m)^" + createTable.String())
	leadingNum  = regexp.MustCompile(`^\d+(?:\.\d+)*`)
	mongoServer = regexp.MustCompile(`(?s)\x02server_version\x00.{4}(\d+\.\d+)[^\x00]*\x00`)
	mongoHolds  = regexp.MustCompile(`(?s)\x02db\x00.{4}([^\x00]{1,64})\x00\x02collection\x00.{4}([^\x00]{1,120})\x00`)
	myName      = regexp.MustCompile(`(?m)^-- Host: .*?\sDatabase: (\S+)[ \t]*$`)
	// Forgejo writes down its own version, and Gitea's that it goes back to.
	forgejoRow = regexp.MustCompile("(?m)^(?:INSERT INTO `forgejo_sem_ver` (?:\\(`version`\\) )?VALUES\\s*\\('|COPY \\w+\\.forgejo_sem_ver \\(version\\) FROM stdin;\n)(\\d+\\.\\d+\\.\\d+)\\+")
	cloudTable = regexp.MustCompile(`^(.*?)(?:filecache|accounts_data|appconfig)$`)
)

func parseHeader(b []byte) *header {
	h := &header{}
	first := b[:min(len(b), 8<<10)]
	find := func(re *regexp.Regexp, in []byte) string {
		for _, g := range slices.Backward(re.FindSubmatch(in)) {
			if len(g) > 0 {
				return string(g)
			}
		}
		return ""
	}
	switch {
	case bytes.HasPrefix(b, []byte("PGDMP")):
		h.engine = "postgres"
		h.name, h.server, h.tool = customHeader(b)
	case bytes.Contains(first, []byte("-- PostgreSQL database dump")), bytes.Contains(first, []byte("-- PostgreSQL database cluster dump")):
		h.engine = "postgres"
		h.cluster = bytes.Contains(first, []byte("-- PostgreSQL database cluster dump"))
		// pg_dumpall says the version only where the first database begins.
		h.server, h.tool = find(pgServer, b), find(pgTool, b)
		h.database = find(pgCreates, b)
	case bytes.Contains(first, []byte("-- MySQL dump")), bytes.Contains(first, []byte("-- MariaDB dump")):
		h.engine = "mysql"
		h.mariaDB = bytes.Contains(first, []byte("MariaDB"))
		h.server = find(myServer, first)
		h.database = find(myCreates, b)
		h.name = find(myName, first)
	case bytes.HasPrefix(b, []byte{0x6d, 0xe2, 0x99, 0x81}):
		h.engine = "mongodb"
		h.server = find(mongoServer, first)
		for _, m := range mongoHolds.FindAllSubmatch(b, -1) {
			db := string(m[1])
			name := db + "." + string(m[2])
			if db != "admin" && db != "config" && db != "local" && !slices.Contains(h.collections, name) && len(h.collections) < 1000 {
				h.collections = append(h.collections, name)
			}
		}
		return h
	default:
		return h
	}
	h.addTables(b, bytes.HasPrefix(b, []byte("PGDMP")))
	h.version = find(forgejoRow, b)
	return h
}

// addTables notes the tables that b creates. In a dump that is text, that has to be at the
// start of a line: a page in a wiki can speak of it too.
func (h *header) addTables(b []byte, anywhere bool) {
	re := tableLine
	if anywhere {
		re = createTable
	}
	for _, m := range re.FindAllSubmatch(b, -1) {
		if t := string(m[1]); !slices.Contains(h.tables, t) && len(h.tables) < 1000 {
			h.tables = append(h.tables, t)
		}
	}
}

// recognise names the app by its tables.
func (h *header) recognise() {
	has := func(names ...string) bool {
		return !slices.ContainsFunc(names, func(n string) bool { return !slices.Contains(h.tables, n) })
	}
	for _, t := range h.tables {
		switch {
		case t == "documents_document":
			h.app = "paperless"
		case t == "smart_search" || t == "asset_exif":
			h.app = "immich"
		case cloudTable.MatchString(t):
			h.app, h.prefix = "nextcloud", cloudTable.FindStringSubmatch(t)[1]
		}
		if h.app != "" {
			return
		}
	}
	for _, t := range h.tables {
		// Of the sites in a network only the first has users.
		if prefix, ok := strings.CutSuffix(t, "usermeta"); ok && tablePrefix.MatchString(prefix) && has(prefix+"commentmeta", prefix+"options", prefix+"posts") {
			h.app = "wordpress"
			h.prefixes = append(h.prefixes, prefix)
		}
	}
	switch {
	case h.app != "":
	case has("joint_permissions", "page_revisions", "bookshelves_books"):
		h.app = "bookstack"
	default:
		h.app = forge(h.tables)
	}
}

// forge tells Forgejo from Gitea by the names of all tables, or of those up to repository
// in the order of the alphabet, which is the order in dumps. Forgejo started as Gitea and
// calls the tables it has added forgejo_*.
func forge(tables []string) string {
	if !slices.Contains(tables, "repository") || !slices.Contains(tables, "lfs_meta_object") || !slices.Contains(tables, "access_token") {
		return ""
	}
	if slices.ContainsFunc(tables, func(t string) bool { return strings.HasPrefix(t, "forgejo_") }) {
		return "forgejo"
	}
	return "gitea"
}

// customHeader reads the versions from the start of pg_dump's own format. All of it may
// be made up, so nothing is taken at its word.
func customHeader(b []byte) (name, server, tool string) {
	if len(b) < 12 {
		return "", "", ""
	}
	minor, intSize := b[6], int(b[8])
	if b[5] != 1 || minor < 10 || intSize < 1 || intSize > 8 {
		return "", "", ""
	}
	rest := b[11:] // after offset size and format
	number := func() int {
		if len(rest) < 1+intSize {
			rest = nil
			return -1
		}
		n := 0
		for i := min(intSize, 4); i > 0; i-- {
			n = n<<8 | int(rest[i])
		}
		if rest[0] != 0 {
			n = -1
		}
		rest = rest[1+intSize:]
		return n
	}
	text := func() string {
		n := number()
		if n < 0 || n > len(rest) {
			return ""
		}
		s := string(rest[:n])
		rest = rest[n:]
		return s
	}
	if minor >= 15 { // the compression became a single byte with PostgreSQL 16
		rest = rest[1:]
	} else {
		number()
	}
	for range 7 { // when it was made
		number()
	}
	name = text()
	server, tool = leadingNum.FindString(text()), leadingNum.FindString(text())
	return name, server, tool
}

func major(version string) int {
	first, _, _ := strings.Cut(version, ".")
	n, _ := strconv.Atoi(first)
	return n
}
