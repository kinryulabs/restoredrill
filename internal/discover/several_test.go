package discover

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/source"
)

func inDatabase(name string, tables ...string) string {
	var b strings.Builder
	b.WriteString("CREATE DATABASE /*!32312 IF NOT EXISTS*/ `" + name + "`;\n\nUSE `" + name + "`;\n")
	for _, t := range tables {
		b.WriteString("CREATE TABLE `" + t + "` (\n  `id` int\n);\nINSERT INTO `" + t + "` VALUES (1,'\\nUSE `trap`;');\n")
	}
	return b.String()
}

func TestSeveralDatabasesInOneDump(t *testing.T) {
	all := maria("nextcloud") + inDatabase("mysql", "user", "db") + inDatabase("nextcloud", "oc_filecache", "oc_appconfig") + inDatabase("shop", "orders") +
		inDatabase("wordpress", pressTables("wp_")...) + inDatabase("nothing") + inDatabase("shop")
	apps := with(site("w", pressDocker, "7.2"), tree{"n/config/config.php": fmt.Sprintf(cloudConfigPHP, "/d", "mysql"), "n/occ": "x", "n/data/.ncdata": "x"})
	got, text := with(apps, tree{"d/all.sql": all}).propose(t, true, 1<<20, "/")
	want(t, got, "wordpress", "wordpress", "/d/all.sql /w", "dump=d/all.sql", "table_prefix=wp_")
	want(t, got, "nextcloud", "nextcloud-mysql", "/d/all.sql /n", "dump=d/all.sql")
	want(t, got, "shop", "mysql", "/d/all.sql", "database=shop", "dump=d/all.sql")
	contains(t, text, "/d/all.sql holds 4 databases: nextcloud, shop, wordpress, nothing. No tables were seen in nothing.")
	if len(got) != 3 {
		t.Errorf("%d drills: %s", len(got), text)
	}

	// Under another name the app's recipe cannot take it, but the one for any database can.
	got, text = with(site("w", pressDocker, "7.2"), tree{"d.sql": maria("shop") + inDatabase("shop", "orders") + inDatabase("blog", pressTables("wp_")...)}).propose(t, true, 1<<20, "/")
	want(t, got, "wordpress", "wordpress", "/d.sql /w", "dump="+FillIn)
	want(t, got, "blog", "mysql", "/d.sql", "database=blog")
	want(t, got, "shop", "mysql", "/d.sql", "database=shop")
	contains(t, text, "a dump of the database blog alone, made without --databases")

	got, _ = tree{"d.sql": maria("") + inDatabase("mysql", "user")}.propose(t, true, 1<<20, "/")
	want(t, got, "d", "mysql", "/d.sql", "database="+FillIn)
	got, _ = tree{"d.sql": maria("") + inDatabase("mysql", "user") + inDatabase("shop", "orders")}.propose(t, true, 1<<20, "/")
	want(t, got, "d", "mysql", "/d.sql", "database=shop")

	cluster := "--\n-- PostgreSQL database cluster dump\n--\n\\connect template1\n-- Dumped from database version 17.2\nCREATE DATABASE \"my d\"\"b's\" WITH TEMPLATE = template0;\n" +
		"\\connect -reuse-previous=on \"dbname='my d\"\"b\\'s'\"\nCREATE TABLE public.a (\nCOPY public.a (x) FROM stdin;\nCREATE TABLE public.trap (\n\\\\connect trap\n\\.\n" +
		"\\connect postgres\nCREATE DATABASE nextcloud WITH TEMPLATE = template0;\n\\connect nextcloud\nCREATE TABLE public.oc_filecache (\n"
	got, text = with(tree{"n/config/config.php": fmt.Sprintf(cloudConfigPHP, "/d", "pgsql"), "n/occ": "x", "n/data/.ncdata": "x"}, tree{"all.sql": cluster}).propose(t, true, 1<<20, "/")
	want(t, got, "nextcloud", "nextcloud", "/all.sql /n", "dump="+FillIn, "postgres=17.12")
	want(t, got, "nextcloud-2", "postgres", "/all.sql", "database=nextcloud", "image=docker.io/library/postgres:17.12")
	want(t, got, "my-d-b-s", "postgres", "/all.sql", `database=my d"b's`)
	contains(t, text, "/all.sql is made by pg_dumpall", "Tables in it: a.")
	if strings.Contains(text, "trap") || len(got) != 3 {
		t.Errorf("%d drills: %s", len(got), text)
	}

	// Far behind the first megabyte.
	long := maria("a") + inDatabase("a", "x") + strings.Repeat("INSERT INTO `x` VALUES ('"+strings.Repeat("y", 100_000)+"');\n", 20) + inDatabase("b", "z")
	if h := readHeader(context.Background(), strings.NewReader(long)); len(h.parts) != 2 || h.parts[1].tables[0] != "z" {
		t.Errorf("%+v", h)
	}
}

func TestNamesTellTheNewestDump(t *testing.T) {
	copied := now.Add(-3 * time.Hour)
	for name, tc := range map[string]struct {
		files  map[string]time.Time
		newest string
		says   string // "" for no word about a name
	}{
		"copied, up to date": {map[string]time.Time{"d/shop-2026-06-07.sql": copied.Add(time.Minute), "d/shop-2026-06-09.sql": copied}, "d/shop-2026-06-09.sql", ""},
		"copied, stopped": {map[string]time.Time{"d/shop-2026-05-01.sql": copied.Add(time.Minute), "d/shop-2026-05-03_0200.sql": copied}, "d/shop-2026-05-03_0200.sql",
			"CHECK: by its name, the newest dump, /d/shop-2026-05-03_0200.sql, is from 3 May 2026, but by its file time from 10 Jun 2026."},
		"folders":              {map[string]time.Time{"d/2026-05-01/shop.sql": copied.Add(time.Minute), "d/2026-05-03/shop.sql": copied}, "d/2026-05-03/shop.sql", "38 days older than the backup"},
		"the day first":        {map[string]time.Time{"d/shop-28-04-2026.sql": copied.Add(time.Minute), "d/shop-03-05-2026.sql": copied}, "d/shop-03-05-2026.sql", "from 3 May 2026"},
		"the month first":      {map[string]time.Time{"d/shop-04-28-2026.sql": copied.Add(time.Minute), "d/shop-05-03-2026.sql": copied}, "d/shop-05-03-2026.sql", "from 3 May 2026"},
		"a folder that stays":  {map[string]time.Time{"old-2020-01-01/shop.sql": copied}, "old-2020-01-01/shop.sql", ""},
		"day or month":         {map[string]time.Time{"d/shop-06-09-2026.sql": copied, "d/shop-07-08-2026.sql": copied.Add(-time.Minute)}, "d/shop-06-09-2026.sql", ""},
		"seconds since 1970":   {map[string]time.Time{"d/shop-1777777777.sql": copied, "d/shop-1777777000.sql": copied.Add(time.Minute)}, "d/shop-1777777777.sql", "from 3 May 2026"},
		"the name is of later": {map[string]time.Time{"d/shop-2026-06-20.sql": copied}, "d/shop-2026-06-20.sql", "Is the date in its name right?"},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewScan(now, true, nil)
			for p, made := range tc.files {
				s.Add(source.Entry{Path: p, Type: "file", Size: 9, ModTime: made})
			}
			s.Peek(1, 1)
			found := false
			for _, d := range s.dumps {
				found = found || d.newest.Path == tc.newest
			}
			drills, _ := s.Propose([]string{"/"}, Defaults{})
			text := ""
			for _, d := range drills {
				text += strings.Join(d.Notes, " ")
			}
			if !found || !strings.Contains(text, tc.says) || tc.says == "" && strings.Contains(text, "by its name") {
				t.Errorf("found: %v\n%s", found, text)
			}
		})
	}

	// One without a date, and only the times count.
	var l latest
	for i, f := range []string{"a-2026-06-09.sql", "a-mon.sql", "a-2026-06-01.sql"} {
		l.add(source.Entry{Path: f, ModTime: copied.Add(time.Duration(i) * time.Minute)})
	}
	if e, named := l.newest(); e.Path != "a-2026-06-01.sql" || !named.IsZero() {
		t.Error(e, named)
	}

	// Immich's own dumps, too.
	s := NewScan(now, true, nil)
	for i, f := range []string{"20260502T020000-v2.1.0-pg14.19", "20260501T020000-v2.0.0-pg14.19"} {
		s.Add(source.Entry{Path: "i/backups/immich-db-backup-" + f + ".sql.gz", Type: "file", ModTime: copied.Add(time.Duration(i) * time.Minute)})
	}
	drills, _ := s.Propose([]string{"/"}, Defaults{})
	if text := strings.Join(drills[0].Notes, " "); !strings.Contains(text, "from 2 May 2026") {
		t.Error(text)
	}
}

func TestVaultwardenThatMoved(t *testing.T) {
	for _, newer := range []bool{true, false} {
		s := NewScan(now, true, nil)
		s.Add(source.Entry{Path: "v/db.sqlite3", Type: "file", Size: 5, ModTime: now.AddDate(0, 0, -1)})
		s.Add(source.Entry{Path: "v/rsa_key.pem", Type: "file", Size: 5, ModTime: now})
		made := now.AddDate(0, 0, -3)
		if newer {
			made = now
		}
		s.Add(source.Entry{Path: "d/vw.sql", Type: "file", Size: 5, ModTime: made})
		for _, e := range s.Peek(100, 1000) {
			if !s.IsSQLite(e.Path) {
				s.Look(t.Context(), e.Path, strings.NewReader(pgDump("17.2", "ciphers", "users")))
			}
		}
		drills, _ := s.Propose([]string{"/"}, Defaults{})
		if len(drills) != 2 || strings.Contains(strings.Join(drills[0].Notes, " "), "a dump with Vaultwarden's tables, /d/vw.sql, and it is newer") != newer {
			t.Errorf("%v: %+v", newer, drills)
		}
	}
}

func TestDumpsAmongUsersFilesAreNamed(t *testing.T) {
	tr := tree{"n/config/config.php": fmt.Sprintf(cloudConfigPHP, "/d", "pgsql"), "n/occ": "x", "n/data/.ncdata": "x", "n/data/me/files/crm.sql": pgDump("17.2", "customers")}
	_, text := with(tr, tree{"d/nc.sql": pgDump("17.2", "oc_filecache")}).propose(t, true, 1<<20, "/")
	contains(t, text, "Among the files of Nextcloud's users, and not looked into, as users can put anything there: /n/data/me/files/crm.sql.")
	_, text = tr.propose(t, true, 1<<20, "/")
	if strings.Count(text, "crm.sql") != 1 {
		t.Error(text)
	}
}
