package discover

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
	"github.com/kinryulabs/undisaster/recipes"
)

var now = time.Date(2026, 6, 10, 4, 0, 0, 0, time.UTC)

// tree is a made-up backup: contents by path. A path ending in / is an empty folder.
type tree map[string]string

func (tr tree) scan(t *testing.T, restic bool, each int64, roots ...string) *Scan {
	t.Helper()
	s := NewScan(now, restic, roots)
	seen := map[string]bool{}
	var paths []string
	for p := range tr {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			if d := strings.Join(parts[:i], "/"); !seen[d] {
				seen[d] = true
				s.Add(source.Entry{Path: d, Type: "dir"})
			}
		}
		if !strings.HasSuffix(p, "/") {
			s.Add(source.Entry{Path: p, Type: "file", Size: int64(len(tr[p])), ModTime: now.Add(-time.Hour)})
		}
	}
	for _, e := range s.Peek(each, each*100) {
		if s.IsSQLite(e.Path) {
			file := filepath.Join(t.TempDir(), "a ?#%.db")
			if err := os.WriteFile(file, []byte(tr[e.Path]), 0o400); err != nil {
				t.Fatal(err)
			}
			s.LookSQLite(t.Context(), e.Path, file)
			if left, _ := os.ReadDir(filepath.Dir(file)); len(left) != 1 {
				t.Errorf("looking into a database left %v", left)
			}
			continue
		}
		s.Look(t.Context(), e.Path, strings.NewReader(tr[e.Path]))
	}
	return s
}

// propose returns the drills as the config loader sees them, by name, and the file.
func (tr tree) propose(t *testing.T, restic bool, each int64, roots ...string) (map[string]model.Drill, string) {
	t.Helper()
	config.SetBuiltins(recipes.FS)
	all, err := config.Builtins()
	if err != nil {
		t.Fatal(err)
	}
	def := Defaults{}
	for _, r := range all {
		def[r.Name] = map[string]string{}
		for k, v := range r.Vars {
			def[r.Name][k] = v.Default
		}
	}
	b := Backup{Title: "Test", MaxAge: "2d", Source: model.SourceSpec{Type: "dir", Path: "/nonexistent/backup"}}
	if restic {
		b.Source = model.SourceSpec{Type: "restic", Repo: "/nonexistent/repo", PasswordFile: "/nonexistent/pw"}
	}
	b.Drills, b.Notes = tr.scan(t, restic, each, roots...).Propose(roots, def)
	return load(t, []Backup{b})
}

func load(t *testing.T, backups []Backup) (map[string]model.Drill, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	text, err := Write(backups)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(file, text, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(file)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	filled := bytes.ReplaceAll(text, []byte(": "+FillIn), []byte(": filled"))
	if err := os.WriteFile(file, filled, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(file); err != nil {
		t.Errorf("once filled in: %v\n%s", err, filled)
	}
	out := map[string]model.Drill{}
	for _, d := range cfg.Drills {
		out[d.Name] = d
	}
	return out, string(text)
}

// want compares the recipe, what is included, and the vars named in it.
func want(t *testing.T, got map[string]model.Drill, name, recipe, include string, vars ...string) {
	t.Helper()
	d, ok := got[name]
	if !ok {
		t.Errorf("no drill %s", name)
		return
	}
	if d.Recipe != recipe || strings.Join(d.Source.Include, " ") != include {
		t.Errorf("%s: recipe %s with %q, want %s with %q", name, d.Recipe, d.Source.Include, recipe, include)
	}
	for _, kv := range vars {
		k, v, _ := strings.Cut(kv, "=")
		if d.Vars[k] != v {
			t.Errorf("%s: %s is %q, want %q", name, k, d.Vars[k], v)
		}
	}
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	flat := strings.Join(strings.Fields(strings.ReplaceAll(text, "\n  #", "")), " ")
	for _, p := range parts {
		if !strings.Contains(flat, p) {
			t.Errorf("no %q in:\n%s", p, text)
		}
	}
}

func pgDump(version string, tables ...string) string {
	s := "--\n-- PostgreSQL database dump\n--\n\n-- Dumped from database version " + version + "\n-- Dumped by pg_dump version " + version + "\n\n"
	for _, t := range tables {
		s += "CREATE TABLE public." + t + " (\n    id integer\n);\n"
	}
	return s
}

func zip(s string) string {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	z.Write([]byte(s))
	z.Close()
	return b.String()
}

const cloudConfigPHP = "<?php\n$CONFIG = array (\n  'passwordsalt' => 'SECRET1',\n  'datadirectory' => '%s',\n  'dbtype' => '%s',\n  'version' => '31.0.4.1',\n  'dbpassword' => 'SECRET2',\n  'dbtableprefix' => 'nc_',\n);\n"

func several() tree {
	return tree{
		"srv/vault/db.sqlite3": "x", "srv/vault/rsa_key.pem": "x",
		"srv/cloud/html/config/config.php":       fmt.Sprintf(cloudConfigPHP, "/var/www/html/data", "pgsql"),
		"srv/cloud/html/occ":                     "x",
		"srv/cloud/html/data/.ncdata":            "x",
		"srv/cloud/html/data/eve/files/evil.sql": pgDump("9.1", "nc_filecache"),
		// An app inside a user's files is not an app that runs here.
		"srv/cloud/html/data/eve/files/v/db.sqlite3": "x", "srv/cloud/html/data/eve/files/v/rsa_key.pem": "x",
		"srv/cloud/db-20260608.sql": pgDump("16.4", "nc_accounts", "nc_accounts_data"), "srv/cloud/db-20260609.sql": pgDump("16.4", "nc_accounts", "nc_accounts_data"),
		"srv/photos/library/a.jpg": "x", "srv/photos/upload/b.jpg": "x", "srv/photos/thumbs/c": "x",
		"srv/photos/backups/immich-db-backup-20260609T020000-v2.1.0-pg14.19.sql.gz": "x",
		"srv/git/git/repositories/a/b.git/HEAD":                                     "x", "srv/git/gitea/gitea.db": "x", "srv/git/gitea/conf/app.ini": "x",
		"srv/paper/media/documents/originals/1.pdf": "x", "srv/paper/media/documents/thumbnails/1.webp": "x",
		"srv/paper/dump.sql.gz":                  zip(pgDump("17.2", "auth_user", "documents_document")),
		"srv/dumps/shop.sql":                     "-- MySQL dump 10.13  Distrib 8.0.36, for Linux (x86_64)\n--\n-- Host: localhost    Database: shop\n-- Server version\t8.0.36\nCREATE TABLE `orders` (\n",
		"home/me/code/migrations/2026-01-01.sql": pgDump("16.4", "x"),
		"home/me/letters/a.txt":                  "hello",
	}
}

func TestSeveralApps(t *testing.T) {
	got, text := several().propose(t, true, 1<<20, "/srv", "/home")
	if len(got) != 6 {
		t.Errorf("%d drills:\n%s", len(got), text)
	}
	want(t, got, "vaultwarden", "vaultwarden", "/srv/vault", "data=srv/vault")
	want(t, got, "nextcloud", "nextcloud", "/srv/cloud", "html=srv/cloud/html", "data=srv/cloud/html/data",
		"dump=srv/cloud/db-*.sql", "version=31.0.4", "postgres=16", "table_prefix=nc_")
	want(t, got, "immich", "immich", "/srv/photos/backups /srv/photos/library /srv/photos/upload", "upload=srv/photos",
		"dump=srv/photos/backups/immich-db-backup-*.sql.gz", "version=v2.1.0")
	want(t, got, "forgejo", "forgejo", "/srv/git", "data=srv/git")
	want(t, got, "paperless", "paperless", "/srv/paper/dump.sql.gz /srv/paper/media", "media=srv/paper/media", "dump=srv/paper/dump.sql.gz", "postgres=17")
	want(t, got, "shop", "mysql", "/srv/dumps/shop.sql", "dump=srv/dumps/shop.sql", "image=docker.io/library/mysql:8.0", "query="+FillIn)
	contains(t, text, "version: 1.38.0 # CHECK: ", "In the backup, but in no drill: /home (2 files", "Gitea", "Tables in it: orders.")
	if strings.Contains(text, "SECRET") {
		t.Error("a password from config.php is in the config")
	}

	// The same as a plain folder, whose paths are relative.
	got, _ = several().propose(t, false, 0, "")
	want(t, got, "vaultwarden", "vaultwarden", "srv/vault", "data=srv/vault")
}

func TestAppIsTheWholeBackup(t *testing.T) {
	got, _ := tree{"db.sqlite3": "x", "rsa_key.pem": "x"}.propose(t, false, 0, "")
	want(t, got, "vaultwarden", "vaultwarden", "", "data=.")
	got, _ = tree{"git/repositories/x/": "", "gitea/gitea.db": "x", "gitea/conf/app.ini": "x"}.propose(t, false, 0, "")
	want(t, got, "forgejo", "forgejo", "git gitea", "data=.")
	got, _ = tree{"upload/a": "x", "backups/immich-db-backup-1.sql.gz": "x"}.propose(t, false, 0, "")
	want(t, got, "immich", "immich", "backups upload", "upload=.", "dump=backups/immich-db-backup-*.sql.gz")
	got, _ = tree{"documents/originals/a": "x", "documents/archive/a": "x"}.propose(t, false, 0, "")
	want(t, got, "paperless", "paperless", "documents", "media=.", "dump="+FillIn)
}

func TestNextcloudVariants(t *testing.T) {
	apart := tree{
		"v/html/config/config.php": fmt.Sprintf(cloudConfigPHP, "/mnt/ncdata", "mysql"), "v/html/occ": "x",
		"v/files/.ocdata": "x", "v/files/eve/files/a": "x",
		"v/nextcloud.sql": "-- MariaDB dump 10.19  Distrib 11.4.2-MariaDB\n-- Server version\t11.4.2-MariaDB\nCREATE TABLE `nc_accounts_data` (\n",
	}
	got, text := apart.propose(t, true, 1<<20, "/v")
	want(t, got, "nextcloud", "nextcloud-mysql", "/v/files /v/html /v/nextcloud.sql", "data=v/files", "dump=v/nextcloud.sql", "image=docker.io/library/mariadb:11.4")
	contains(t, text, "data: v/files # CHECK: ")

	// Too large to look into: the name is a reason, but one to check.
	got, text = apart.propose(t, true, 1, "/v")
	want(t, got, "nextcloud", "nextcloud-mysql", "/v/files /v/html /v/nextcloud.sql", "dump=v/nextcloud.sql", "version=31.0.4")
	contains(t, text, "dump: v/nextcloud.sql # CHECK: ", "image: docker.io/library/mariadb:11.8.10 # CHECK: ")

	delete(apart, "v/nextcloud.sql")
	delete(apart, "v/files/.ocdata")
	got, text = apart.propose(t, true, 1<<20, "/v")
	want(t, got, "nextcloud", "nextcloud-mysql", "/v/html", "data="+FillIn, "dump="+FillIn)
	contains(t, text, "none was found")

	got, text = tree{"c/config/config.php": fmt.Sprintf(cloudConfigPHP, "/d", "sqlite3"), "c/occ": "x"}.propose(t, true, 1<<20, "/c")
	want(t, got, "nextcloud", "files", "/c", "path=c")
	contains(t, text, "no recipe yet")

	// Many programs have a config/config.php.
	got, _ = tree{"c/config/config.php": "<?php return ['db' => 1];", "c/index.php": "x"}.propose(t, true, 1<<20, "/c")
	want(t, got, "c", "files", "/c")
}

func TestDumpIsNotGuessed(t *testing.T) {
	two := tree{}
	for _, n := range []string{"a", "b"} {
		two["srv/"+n+"/media/documents/originals/1"] = "x"
		two["srv/"+n+"/media/documents/archive/1"] = "x"
		two["dumps/"+n+".sql"] = pgDump("17.1", "documents_document")
	}
	got, text := two.propose(t, true, 1<<20, "/srv", "/dumps")
	want(t, got, "paperless", "paperless", "/srv/a/media", "dump="+FillIn)
	want(t, got, "paperless-2", "paperless", "/srv/b/media", "dump="+FillIn)
	contains(t, text, "perhaps dumps/a.sql or dumps/b.sql")
	if len(got) != 2 {
		t.Errorf("%d drills", len(got))
	}
	// Next to the app is a reason.
	two["srv/a/x.sql"], two["srv/b/x.sql"] = two["dumps/a.sql"], two["dumps/b.sql"]
	got, text = two.propose(t, true, 1<<20, "/srv", "/dumps")
	want(t, got, "paperless", "paperless", "/srv/a/media /srv/a/x.sql", "dump=srv/a/x.sql")
	contains(t, text, "# CHECK: one of several")

	sqlite := tree{"p/media/documents/originals/1": "x", "p/media/documents/thumbnails/1": "x", "p/data/db.sqlite3": "x"}
	got, _ = sqlite.propose(t, true, 1<<20, "/p")
	want(t, got, "paperless", "paperless-sqlite", "/p/data /p/media", "media=p/media", "data=p/data")
}

func TestDumps(t *testing.T) {
	mongo := "\x6d\xe2\x99\x81\x00\x00\x00\x00\x02server_version\x00\x07\x00\x00\x007.0.14\x00" +
		"\x02db\x00\x05\x00\x00\x00shop\x00\x02collection\x00\x07\x00\x00\x00orders\x00"
	text := func(s string) string { return "\x00" + string(rune(len(s))) + "\x00\x00\x00" + s }
	custom := "PGDMP\x01\x10\x00\x04\x08\x01\x01" + strings.Repeat("\x00\x01\x00\x00\x00", 7) + text("shop") + text("16.3 (Debian)") + text("17.4") + "\x00CREATE TABLE public.orders (\n id"
	got, out := tree{
		"d/2026-06-08/shop/db.sql.gz": zip(pgDump("15.2", "a")), "d/2026-06-09/shop/db.sql.gz": zip(pgDump("15.2", "a")),
		"e/wiki-2026-06-09_0200.dump": custom,
		"e/wiki-old-2026-06-09.dump":  custom,
		"f/m[1].archive":              mongo,
		"g/all.sql":                   "--\n-- PostgreSQL database cluster dump\n--\n-- Dumped from database version 16.1\nCREATE DATABASE shop WITH TEMPLATE = template0;\n\\connect shop\nCREATE TABLE public.orders (\n",
		"h/empty.sql":                 "",
		"i/notes.sql":                 "select 1;",
	}.propose(t, true, 1<<20, "/")
	want(t, got, "shop", "postgres", "/d", "dump=d/*/shop/db.sql.gz", "image=docker.io/library/postgres:15")
	want(t, got, "wiki", "postgres", "/e", "dump=e/wiki-[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]_[0-9][0-9][0-9][0-9].dump", "image=docker.io/library/postgres:17.12")
	want(t, got, "wiki-old", "postgres", "/e", "dump=e/wiki-old-*.dump")
	want(t, got, "m-1", "mongodb", "/f/m[1].archive", "folder=f", `dump=m\[1].archive`, "database=shop", "collection="+FillIn, "version=7.0")
	want(t, got, "shop-2", "postgres", "/g/all.sql", "database=shop")
	want(t, got, "empty", "postgres", "/h/empty.sql")
	contains(t, out, "/h/empty.sql, is empty", "Not used, because not made by pg_dump, mysqldump, mariadb-dump or mongodump --archive: /i/notes.sql.", "Collections in it: shop.orders.")

	// Not looked into: the kind is a guess, and said to be one.
	got, out = tree{"d/maria.sql": "xx", "d/other.sql": "xx"}.propose(t, true, 1, "/d")
	want(t, got, "maria", "mysql", "/d/maria.sql")
	want(t, got, "other", "postgres", "/d/other.sql")
	contains(t, out, "CHECK: it is too large to look into here")
}

func TestDatedCopies(t *testing.T) {
	tr := tree{}
	for _, d := range []string{"2026-06-07", "2026-06-08", "2026-06-09"} {
		tr["b/"+d+"/vault/db.sqlite3"], tr["b/"+d+"/vault/rsa_key.pem"] = "x", "x"
	}
	got, text := tr.propose(t, true, 0, "/b")
	if len(got) != 1 {
		t.Errorf("%d drills", len(got))
	}
	want(t, got, "vaultwarden", "vaultwarden", "/b/2026-06-09/vault")
	contains(t, text, "is there 3 times")
}

func TestNothingRecognised(t *testing.T) {
	photos := tree{"home/me/photos/": "", "home/me/etc/a": "x"}
	for i := range 9 {
		photos[fmt.Sprintf("home/me/photos/%d.jpg", i)] = "xxxx"
	}
	got, _ := photos.propose(t, true, 0, "/home/me/photos", "/home/me/etc")
	want(t, got, "photos", "files", "/home/me/photos", "path=home/me/photos", "min_files=4")
	want(t, got, "etc", "files", "/home/me/etc", "min_files=1")

	// Backed up with a relative path, the snapshot names another folder than it holds.
	got, _ = tree{"me/photos/a": "x", "me/photos/b/c": "x"}.propose(t, true, 0, "/home/me/photos")
	want(t, got, "photos", "files", "/me/photos", "path=me/photos")

	got, _ = tree{"usr/bin/x": "x", "proc/": "", "home/me/a": "x", "root/b": "x"}.propose(t, true, 0, "/")
	want(t, got, "home", "files", "/home")
	want(t, got, "root", "files", "/root")
	if len(got) != 2 {
		t.Errorf("whole machine: %d drills", len(got))
	}

	got, text := tree{"mnt/disk/": ""}.propose(t, true, 0, "/mnt/disk")
	want(t, got, "disk", "files", "/mnt/disk", "min_files=1")
	contains(t, text, "Was the disk mounted")

	got, _ = tree{"a": "x", "b/c": "x"}.propose(t, false, 0, "")
	want(t, got, "files", "files", "", "path=.", "min_files=1")
}

func TestOddNames(t *testing.T) {
	odd := "a\nevil: \"x\"\x1b[31m\u202e # ${data}"
	got, text := tree{"s/" + odd + "/db.sqlite3": "x", "s/" + odd + "/rsa_key.pem": "x",
		"s/b\ufffd/db.sqlite3": "x", "s/b\ufffd/rsa_key.pem": "x", "s/c\nd/f": "x"}.propose(t, true, 0, "/s")
	want(t, got, "vaultwarden", "vaultwarden", "/s/"+odd, "data=s/"+odd)
	contains(t, text, "was left out")
	if len(got) != 1 {
		t.Errorf("%d drills", len(got))
	}
	if strings.ContainsAny(text, "\x1b\u202e") {
		t.Errorf("control characters in %q", text)
	}
	if strings.Contains(text, "\nevil") || strings.Contains(text, "\nd ") {
		t.Errorf("a name broke out of its line:\n%s", text)
	}
}

func TestNames(t *testing.T) {
	d := func(n string) Drill {
		return Drill{Name: n, Title: "x", Recipe: "files", Vars: []Var{{"path", ".", ""}}}
	}
	src := model.SourceSpec{Type: "dir", Path: "/nonexistent"}
	got, _ := load(t, []Backup{
		{Title: "a", Label: "Web 1", MaxAge: "2d", Source: src, Drills: []Drill{d("vault"), d("Größe"), d("只")}},
		{Title: "b", Label: "db", MaxAge: "2d", Source: src, Drills: []Drill{d("vault"), d("vault")}},
	})
	for _, n := range []string{"web-1-vault", "gr-e", "backup", "db-vault", "db-vault-2"} {
		if _, ok := got[n]; !ok {
			t.Errorf("no %s", n)
		}
	}
}

func TestMaxAge(t *testing.T) {
	every := func(gaps ...time.Duration) (out []time.Time) {
		at := now
		out = append(out, at)
		for _, g := range gaps {
			at = at.Add(-g)
			out = append(out, at)
		}
		return out
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		times []time.Time
		want  string
	}{
		{every(), "2d"},
		{every(time.Hour, time.Hour, time.Hour), "1d"},
		{every(day, day, 25*time.Hour), "2d"},
		{every(5*time.Minute, day, 5*time.Minute, day), "2d"},
		{every(7*day, 7*day), "9d"},
		{every(30*day, 31*day), "39d"},
		{every(day, day, day, day, day, day, day, 30*day, 30*day, 30*day, 30*day, 30*day, 30*day, 30*day, 30*day), "2d"},
	} {
		if got, note := MaxAge(tc.times); got != tc.want {
			t.Errorf("%s (%s), want %s", got, note, tc.want)
		}
	}
}

func TestUndate(t *testing.T) {
	for in, want := range map[string]string{
		"shop.sql": "shop.sql", "shop-2026-06-09.sql.gz": "shop-*.sql.gz", "shop_20260609_0200.sql": "shop_*.sql",
		"shop-2026-06-09T02:00:00Z.sql": "shop-*.sql", "shop-1780970400.sql": "shop-*.sql", "db_Mon.sql": "db_*.sql",
		"a*b-20260609.sql": `a\*b-*.sql`, "money.sql": "money.sql", "v1.2.3.sql": "v1.2.3.sql",
	} {
		if got := undate(in).loose; got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestOldDump(t *testing.T) {
	s := NewScan(now, true, nil)
	s.Add(source.Entry{Path: "d/shop.sql", Type: "file", Size: 5, ModTime: now.AddDate(0, 0, -12)})
	s.Peek(1, 1)
	drills, _ := s.Propose([]string{"/d"}, Defaults{})
	if len(drills) != 1 || !strings.Contains(strings.Join(drills[0].Notes, " "), "12 days older than the backup") {
		t.Errorf("%+v", drills)
	}
}

func TestBounded(t *testing.T) {
	s := NewScan(now, true, nil)
	for i := range 110_000 {
		s.Add(source.Entry{Path: fmt.Sprintf("m/%d/data", i), Type: "dir"})
		s.Add(source.Entry{Path: fmt.Sprintf("m/%d/x%d.sql", i, i), Type: "file"})
	}
	for _, f := range []string{"db.sqlite3", "rsa_key.pem"} {
		s.Add(source.Entry{Path: "z/vault/" + f, Type: "file"})
	}
	for i := range maxNames + maxLinks {
		s.remember(fmt.Sprintf("n/%d.sql", i), "")
		if i <= maxLinks {
			s.Add(source.Entry{Path: fmt.Sprintf("l/%d", i), Type: "symlink"})
		}
	}
	if s.remembered > maxNames || !s.namesLost || len(s.links) > maxLinks {
		t.Errorf("kept %d names, %d links", s.remembered, len(s.links))
	}
	if len(s.marked) > maxMarked || len(s.dumps) > maxGroups || len(s.stats) > 3*maxStats {
		t.Errorf("kept %d, %d, %d", len(s.marked), len(s.dumps), len(s.stats))
	}
	if !isVault(s.marked["z/vault"]) {
		t.Error("common names crowded out an app")
	}
}

func TestDumpByAnotherClient(t *testing.T) {
	for server, want := range map[string]string{"8.0.46": "docker.io/library/mysql:8.0", "11.4.2-MariaDB-log": "docker.io/library/mariadb:11.4", "5.5.5-10.6.9-MariaDB": "docker.io/library/mariadb:10.6"} {
		h := parse(context.Background(), strings.NewReader("-- MariaDB dump 10.19  Distrib 10.11.6-MariaDB\n-- Host: db    Database: shop\n-- Server version\t"+server+"\n"))
		var d Drill
		(&proposer{}).mysqlImage(&d, h)
		if got := fmt.Sprint(d); !strings.Contains(got, want) {
			t.Errorf("%s: %s", server, got)
		}
	}
}
