package discover

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"io"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const headSize = 1 << 20

// cloudSettings is what is of use in Nextcloud's config.php. The rest of that file,
// passwords included, is never kept.
type cloudSettings struct {
	read                            bool
	database, version, prefix, data string
}

var phpSetting = regexp.MustCompile(`(?m)^\s*['"](dbtype|version|dbtableprefix|datadirectory)['"]\s*=>\s*['"]([^'"\\\n]{0,300})['"]`)

// Look takes in the contents of a file that Peek named.
func (s *Scan) Look(ctx context.Context, name string, r io.Reader) {
	if path.Base(name) == "config.php" {
		text, _ := io.ReadAll(io.LimitReader(r, headSize))
		c := cloudSettings{read: true}
		for _, m := range phpSetting.FindAllSubmatch(text, -1) {
			v := string(m[2])
			switch string(m[1]) {
			case "dbtype":
				c.database = v
			case "version":
				c.version = v
			case "dbtableprefix":
				c.prefix = v
			case "datadirectory":
				c.data = v
			}
		}
		s.configs[parent(parent(name))] = c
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
	app         string
}

// readHeader reads the first megabyte, unpacked.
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
		text, _ := io.ReadAll(io.LimitReader(out, headSize))
		cancel()
		_ = cmd.Wait() // it was stopped halfway
		return parseHeader(text)
	}
	text, _ := io.ReadAll(io.LimitReader(r, headSize)) // a dump that breaks off still has a start
	return parseHeader(text)
}

var (
	pgServer    = regexp.MustCompile(`(?m)^-- Dumped from database version (\d+(?:\.\d+)*)`)
	pgTool      = regexp.MustCompile(`(?m)^-- Dumped by pg_dump(?:all)? version (\d+(?:\.\d+)*)`)
	pgCreates   = regexp.MustCompile(`(?m)^CREATE DATABASE (?:"([^"\n]+)"|(\S+)) WITH`)
	myServer    = regexp.MustCompile(`(?m)^-- Server version\s+(\d+\.\d+)`)
	myCreates   = regexp.MustCompile("(?m)^USE `([^`\n]+)`;")
	createTable = regexp.MustCompile("CREATE (?:UNLOGGED )?TABLE (?:IF NOT EXISTS )?(?:\"?[\\w$-]+\"?\\.)?[`\"]?([\\w$-]{1,64})[`\"]?\\s*\\(")
	leadingNum  = regexp.MustCompile(`^\d+(?:\.\d+)*`)
	mongoServer = regexp.MustCompile(`(?s)\x02server_version\x00.{4}(\d+\.\d+)[^\x00]*\x00`)
	mongoHolds  = regexp.MustCompile(`(?s)\x02db\x00.{4}([^\x00]{1,64})\x00\x02collection\x00.{4}([^\x00]{1,120})\x00`)
	cloudTable  = regexp.MustCompile(`^(.*?)(?:filecache|accounts_data|appconfig)$`)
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
		h.server, h.tool = customHeader(b)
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
	for _, m := range createTable.FindAllSubmatch(b, -1) {
		if t := string(m[1]); !slices.Contains(h.tables, t) && len(h.tables) < 1000 {
			h.tables = append(h.tables, t)
		}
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
			break
		}
	}
	return h
}

// customHeader reads the versions from the start of pg_dump's own format. All of it may
// be made up, so nothing is taken at its word.
func customHeader(b []byte) (server, tool string) {
	if len(b) < 12 {
		return "", ""
	}
	minor, intSize := b[6], int(b[8])
	if b[5] != 1 || minor < 10 || intSize < 1 || intSize > 8 {
		return "", ""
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
	text() // the database
	server, tool = leadingNum.FindString(text()), leadingNum.FindString(text())
	return server, tool
}

func major(version string) int {
	first, _, _ := strings.Cut(version, ".")
	n, _ := strconv.Atoi(first)
	return n
}
