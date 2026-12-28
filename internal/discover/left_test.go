package discover

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/source"
)

// dumpFile is a file of a made-up backup.
type dumpFile struct {
	path   string
	made   time.Time
	tables []string // none for one that cannot be read
}

// drillsFor returns the drills' dumps, and everything that is said about them.
func drillsFor(t *testing.T, files []dumpFile) (dumps []string, text string) {
	t.Helper()
	slices.SortFunc(files, func(a, b dumpFile) int { return strings.Compare(a.path, b.path) })
	s := NewScan(now, true, nil)
	content := map[string]string{}
	seen := map[string]bool{}
	for _, f := range files {
		parts := strings.Split(f.path, "/")
		for i := 1; i < len(parts); i++ {
			if d := strings.Join(parts[:i], "/"); !seen[d] {
				seen[d] = true
				s.Add(source.Entry{Path: d, Type: "dir"})
			}
		}
		size := int64(10)
		if f.tables == nil {
			size = 1000
		}
		content[f.path] = pgDump("17.1", f.tables...)
		s.Add(source.Entry{Path: f.path, Type: "file", Size: size, ModTime: f.made})
	}
	for _, e := range s.Peek(100, 100_000) {
		s.Look(t.Context(), e.Path, strings.NewReader(content[e.Path]))
	}
	drills, notes := s.Propose([]string{"/"}, Defaults{"postgres": {"image": "x:17"}})
	for _, d := range drills {
		for _, v := range d.Vars {
			if v.Name == "dump" {
				dumps = append(dumps, v.Value)
				notes = append(notes, v.Note)
			}
		}
		notes = append(notes, d.Notes...)
	}
	slices.Sort(dumps)
	return dumps, strings.Join(notes, "\n")
}

func TestFilesNextToDumpsAreNamed(t *testing.T) {
	custom := "PGDMP\x01\x10\x00\x04\x08\x01\x01" + strings.Repeat("\x00\x01\x00\x00\x00", 7) + "\x00\x01\x00\x00\x00x\x00\x04\x00\x00\x0016.3\x00\x04\x00\x00\x0016.3CREATE TABLE public.orders (\n id"
	tr := tree{"other/a": "x"}
	for _, day := range []string{"2026-06-08", "2026-06-09"} {
		tr["dumps/shop-"+day+".sql.gz"] = zip(pgDump("17.1", "orders"))
		for _, n := range []string{"crm-%s.sql.gpg", "books-%s.sql.zip", "mail-%s.sql.lz4", "wiki-%s.tar.gz", "shop-%s.sql.gz.sha256"} {
			tr["dumps/"+fmt.Sprintf(n, day)] = "x"
		}
		tr["pg/crm-"+day+".sql"] = pgDump("17.1", "people")
		tr["pg/wiki-"+day+".backup"] = custom
		tr["pg/odd-"+day+".backup"] = "something else"
		tr["pg/blog-"+day+".tar"] = "x"
		tr["pg/files-"+day+"/toc.dat"] = "x"
	}
	tr["mongo/x.archive"] = "\x6d\xe2\x99\x81\x00\x00\x00\x00\x02db\x00\x05\x00\x00\x00shop\x00\x02collection\x00\x07\x00\x00\x00orders\x00"
	tr["mongo/dump/shop/orders.bson.gz"], tr["mongo/users.bson.gz"] = "x", "x"
	got, text := tr.propose(t, true, 1<<20, "/")
	want(t, got, "shop", "postgres", "/dumps", "dump=dumps/shop-*.sql.gz")
	want(t, got, "crm", "postgres", "/pg", "dump=pg/crm-*.sql")
	want(t, got, "wiki", "postgres", "/pg", "dump=pg/wiki-*.backup", "image=docker.io/library/postgres:16")
	if len(got) != 4 {
		t.Errorf("%d drills", len(got))
	}
	s := tr.scan(t, true, 1<<20)
	_, notes := s.Propose(nil, Defaults{})
	all := strings.Join(notes, "\n")
	for _, w := range []string{"/other (1 file, 1 bytes)"} {
		if !strings.Contains(all, w) {
			t.Errorf("no %q in %s", w, all)
		}
	}
	if strings.Contains(text, "sha256") || strings.Contains(text, "/pg/wiki-*.backup (") {
		t.Errorf("needless names in %s", text)
	}

	// One folder at a time, so that the list is short enough to show all.
	for folder, names := range map[string][]string{
		"dumps": {"/dumps/crm-*.sql.gpg (2 files", "/dumps/books-*.sql.zip (2", "/dumps/mail-*.sql.lz4 (2", "/dumps/wiki-*.tar.gz (2"},
		"pg":    {"/pg/odd-*.backup (2", "/pg/blog-*.tar (2", "the folder /pg/files-* (2"},
		"mongo": {"/mongo/users.bson.gz (1", "the folder /mongo/dump (1"},
	} {
		part := tree{}
		for p, c := range tr {
			if strings.HasPrefix(p, folder+"/") {
				part[p] = c
			}
		}
		_, text := part.propose(t, true, 1<<20, "/")
		contains(t, text, append(names, "Next to dumps, but in no drill: ")...)
	}
	_, text = tree{"shop-2026-06-09.sql": pgDump("17.1", "a"), "crm.sql.gpg": "x"}.propose(t, false, 0, "")
	contains(t, text, "Next to dumps, but in no drill: crm.sql.gpg (1 file")
	// Beside a dump whose name stays, and in folders with a date.
	_, text = tree{"d/shop.sql": pgDump("17.1", "a"), "d/crm.sql.gpg": "x"}.propose(t, true, 1<<20, "/d")
	contains(t, text, "Next to dumps, but in no drill: /d/crm.sql.gpg (1 file")
	_, text = tree{"d/2026-06-09/shop.sql": pgDump("17.1", "a"), "d/2026-06-09/crm.age": "x", "d/old/a": "x"}.propose(t, true, 1<<20, "/d")
	contains(t, text, "/d/*/crm.age (1 file", "In the backup, but in no drill: /d/old (1 file")
	// On the way to an app.
	_, text = tree{"srv/vault/db.sqlite3": "x", "srv/vault/rsa_key.pem": "x", "srv/all.tar.gz": "x"}.propose(t, true, 0, "/srv")
	contains(t, text, "files directly in /srv (1 file")
}

func TestOnlyRarerDumpsAreDropped(t *testing.T) {
	many := func(more ...string) (out []string) {
		for i := range 30 {
			out = append(out, fmt.Sprintf("t%d", i))
		}
		return append(out, more...)
	}
	for name, tc := range map[string]struct {
		a, b   string
		ta, tb []string
		drills int
		says   string
	}{
		"others, in the name":  {"d/daily_sales-%s.sql", "d/monthly_sales-%s.sql", []string{"orders", "people"}, []string{"totals", "months"}, 2, ""},
		"others, last":         {"d/last_orders-%s.sql", "d/weekly_orders-%s.sql", []string{"a"}, []string{"b"}, 2, ""},
		"others, in folders":   {"daily/reports/%s.sql", "weekly/reports/%s.sql", []string{"a", "b"}, []string{"c", "d"}, 2, ""},
		"half the same":        {"daily/x-%s.sql", "weekly/x-%s.sql", []string{"a", "b", "c", "d"}, []string{"c", "d", "e", "f"}, 2, ""},
		"the same":             {"d/daily_sales-%s.sql", "d/monthly_sales-%s.sql", many(), many(), 1, "The monthly ones of the same database"},
		"a table more":         {"daily/x-%s.sql", "weekly/x-%s.sql", []string{"a", "b", "c"}, []string{"a", "b"}, 1, "The weekly ones"},
		"a tenth more":         {"daily/x-%s.sql", "weekly/x-%s.sql", many("a", "b", "c"), many(), 1, "The weekly ones"},
		"not read, in folders": {"daily/x-%s.sql", "weekly/x-%s.sql", nil, []string{"a"}, 2, "CHECK: it may be a weekly, monthly or similar copy of /daily/x-2026-06-09.sql"},
		"not read, a name":     {"d/daily_sales-%s.sql", "d/weekly_sales-%s.sql", nil, nil, 2, "CHECK: it may be a weekly, monthly or similar copy of /d/daily_sales-2026-06-09.sql"},
	} {
		t.Run(name, func(t *testing.T) {
			at := now.AddDate(0, 0, -1)
			day := at.Format(time.DateOnly)
			got, text := drillsFor(t, []dumpFile{{fmt.Sprintf(tc.a, day), at, tc.ta}, {fmt.Sprintf(tc.b, day), at, tc.tb}})
			if len(got) != tc.drills || !strings.Contains(text, tc.says) {
				t.Errorf("%q\n%s", got, text)
			}
		})
	}
}

func TestNumbersBehindDates(t *testing.T) {
	type at struct{ hour, minute int }
	series := func(days int, name string, times map[string]at) (out []dumpFile) {
		for n, a := range times {
			for i := range days {
				day := time.Date(2026, 6, 9-i, a.hour, a.minute, 20, 0, time.UTC)
				p := strings.NewReplacer("DATE", day.Format(time.DateOnly), "DAY", day.Format("20060102"), "N", n).Replace(name)
				out = append(out, dumpFile{p, day, []string{"orders"}})
			}
		}
		return out
	}
	every := func(step int, form string) map[string]at {
		out := map[string]at{}
		for m := 0; m < 24*60; m += step {
			out[strings.NewReplacer("HH", fmt.Sprintf("%02d", m/60), "MM", fmt.Sprintf("%02d", m%60)).Replace(form)] = at{m / 60, m%60 + 1}
		}
		return out
	}
	night := map[string]at{"1001": {2, 0}, "1002": {2, 1}}
	const unclear = "the names differ by a number behind the date, which can be a time or a database: "
	for name, tc := range map[string]struct {
		files []dumpFile
		dumps string
		says  string // "" for no unclear
	}{
		"numbers behind a time": {series(3, "d/db-DATE_145406_N.sql", night), "d/db-*_1001.sql d/db-*_1002.sql", ""},
		"numbers behind a date": {series(3, "d/DATE_N.sql", night), "d/*_1001.sql d/*_1002.sql", ""},
		"far apart":             {series(3, "d/db-DAY-N.sql", map[string]at{"1001": {2, 0}, "2259": {2, 1}}), "d/db-*-1001.sql d/db-*-2259.sql", ""},
		"like hours":            {series(3, "d/db-DATE-N.sql", map[string]at{"01": {2, 0}, "02": {2, 0}, "12": {2, 1}}), "d/db-*-01.sql d/db-*-02.sql d/db-*-12.sql", ""},
		"one day only":          {series(1, "d/db-DAY-N.sql", night), FillIn, unclear + "d/db-*.sql if it is the time; if not, a drill for each, with d/db-*-1001.sql and d/db-*-1002.sql"},
		"one second":            {series(1, "d/db-DAY-145406-N.sql", night), FillIn, unclear},
		"twice a day":           {series(3, "d/db-DATE_N.sql", map[string]at{"0200": {0, 4}, "1400": {12, 9}}), "d/db-*.sql", ""},
		"every hour":            {series(3, "d/db-DATE-N.sql", every(60, "HH")), "d/db-*.sql", ""},
		"every quarter":         {series(2, "d/db-DATE_N.sql", every(15, "HHMM")), "d/db-*.sql", ""},
		"at any time":           {series(1, "d/db-DATE_N.sql", map[string]at{"0917": {9, 17}, "1702": {17, 3}}), "d/db-*.sql", ""},
		"one number":            {series(3, "d/db-DATE_N.sql", map[string]at{"1001": {2, 0}}), "d/db-*.sql", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, text := drillsFor(t, tc.files)
			if strings.Join(got, " ") != tc.dumps {
				t.Errorf("%q, want %s", got, tc.dumps)
			}
			if strings.Contains(text, unclear) != (tc.says != "") || !strings.Contains(text, tc.says) {
				t.Errorf("unclear or not:\n%s", text)
			}
		})
	}

	// A copy without the files' own times.
	copied := series(3, "d/db-DATE_N.sql", map[string]at{"0200": {2, 0}, "1400": {14, 0}})
	for i := range copied {
		copied[i].made = now
	}
	if got, text := drillsFor(t, copied); len(got) != 1 || got[0] != FillIn || !strings.Contains(text, unclear) {
		t.Errorf("%q\n%s", got, text)
	}
}

func TestNumbersThatComeRound(t *testing.T) {
	files := func(name string, from, to int, made func(n int) time.Time) (out []dumpFile) {
		for n := from; n <= to; n++ {
			out = append(out, dumpFile{fmt.Sprintf(name, n), made(n), []string{"orders"}})
		}
		return out
	}
	hour := func(n int) time.Time { return time.Date(2026, 6, 9, (n+22)%24, 5, 0, 0, time.UTC) }
	day := func(n int) time.Time { return time.Date(2026, 6, n, 3, 0, 0, 0, time.UTC) }
	same := func(int) time.Time { return now }
	const unclear = "CHECK: these names differ only by a number"
	for name, tc := range map[string]struct {
		files  []dumpFile
		drills int
		dump   string
		says   string
	}{
		"hours":            {files("d/shop-%02d.sql.gz", 0, 23, hour), 1, "d/shop-*.sql.gz", ""},
		"hours, new":       {files("d/shop-%02d.sql.gz", 2, 9, hour), 1, "d/shop-*.sql.gz", ""},
		"hours, copied":    {files("d/shop-%02dh.sql", 0, 23, same), 1, "d/shop-*h.sql", ""},
		"days":             {files("d/shop_%02d.sql", 1, 9, day), 1, "d/shop_*.sql", ""},
		"beside another":   {append(files("d/shop-%02d.sql", 0, 23, hour), dumpFile{"d/shop-test.sql", now, []string{"x"}}), 2, "d/shop-[0-9][0-9].sql", ""},
		"three customers":  {files("d/shop-%02d.sql", 1, 3, same), 3, "d/shop-01.sql", unclear},
		"numbers too high": {files("d/shop-%02d.sql", 30, 35, same), 6, "d/shop-30.sql", unclear},
	} {
		t.Run(name, func(t *testing.T) {
			got, text := drillsFor(t, tc.files)
			if len(got) != tc.drills || !slices.Contains(got, tc.dump) || strings.Contains(text, unclear) != (tc.says != "") {
				t.Errorf("%q\n%s", got, text)
			}
		})
	}
}

func TestDumpInsideTheAppsFiles(t *testing.T) {
	cloud := func(dump string) tree {
		return tree{"nc/config/config.php": fmt.Sprintf(cloudConfigPHP, "/var/www/html/data", "pgsql"), "nc/occ": "x", "nc/data/.ocdata": "x",
			"nc/data/eve/files/a.sql": "x", dump: pgDump("17.1", "nc_filecache")}
	}
	got, _ := cloud("nc/data/nextcloud.sql").propose(t, true, 1<<20, "/")
	want(t, got, "nextcloud", "nextcloud", "/nc", "dump=nc/data/nextcloud.sql")
	got, text := cloud("nc/data/eve/files/nextcloud.sql").propose(t, true, 1<<20, "/")
	want(t, got, "nextcloud", "nextcloud", "/nc", "dump="+FillIn)
	contains(t, text, "Among the app's files there is", "nc/data/eve/files/nextcloud.sql")
}

// What people really have. Every dump and folder has to be in a drill or be named.
func TestRealisticTrees(t *testing.T) {
	yesterday := now.AddDate(0, 0, -1)
	pg := func(p string, tables ...string) dumpFile { return dumpFile{p, yesterday, tables} }
	raw := func(p string) dumpFile { return dumpFile{p, yesterday, nil} }
	for name, tc := range map[string]struct {
		files []dumpFile
		dumps string
		says  []string
	}{
		"pg_dumpall next to single ones": {[]dumpFile{pg("var/backups/pg/globals-2026-06-09.sql"), pg("var/backups/pg/shop-2026-06-09.sql", "a"), raw("var/backups/pg/shop-2026-06-09.sql.md5"), raw("var/backups/dpkg.status.0")},
			"var/backups/pg/globals-*.sql var/backups/pg/shop-*.sql", []string{"files directly in /var/backups (1 file"}},
		"rotated by logrotate": {[]dumpFile{pg("d/db.sql", "a"), pg("d/db.sql.1", "a"), pg("d/db.sql.2.gz", "a"), raw("d/db.sql.1.gpg")},
			"d/db.sql", []string{"Older ones with a number at the end get no drill", "/d/db.sql.1.gpg (1 file"}},
		"a folder for each day": {[]dumpFile{pg("b/2026-06-08_0300/shop.sql", "a"), pg("b/2026-06-09_0300/shop.sql", "a"), raw("b/2026-06-08_0300/www.tar.gz"), raw("b/2026-06-09_0300/www.tar.gz"), raw("b/2026-06-09_0300/etc/passwd")},
			"b/*/shop.sql", []string{"/b/*/www.tar.gz (2", "the folder /b/*/etc (1"}},
		"a folder for each database": {[]dumpFile{pg("b/shop/20260608T030000Z.dump", "a"), pg("b/shop/20260609T030000Z.dump", "a"), pg("b/wiki/20260609T030100Z.dump", "b"), raw("b/mail/20260609T030100Z.dump.age")},
			"b/shop/*.dump b/wiki/*.dump", []string{"/b/mail (1 file"}},
		"home folder": {[]dumpFile{pg("home/me/projects/app/schema.sql", "a"), raw("home/me/photos/a.jpg"), raw("home/me/.bashrc"), raw("home/me/projects/app/main.go")},
			"home/me/projects/app/schema.sql", []string{"/home/me/photos (1", "files directly in /home/me (1", "/home/me/projects/app/main.go (1"}},
		"same database, two servers": {[]dumpFile{pg("b/web1/shop-2026-06-09.sql", "a"), pg("b/web2/shop-2026-06-09.sql", "a")},
			"b/web1/shop-*.sql b/web2/shop-*.sql", nil},
		"customers by number": {[]dumpFile{pg("b/kunde-1001-2026-06-09.sql", "a"), pg("b/kunde-1002-2026-06-09.sql", "a"), pg("b/kunde-10-2026-06-09.sql", "a")},
			"b/kunde-10-*.sql b/kunde-1001-*.sql b/kunde-1002-*.sql", nil},
		"names of the owner's own": {[]dumpFile{pg("b/backup (1).sql", "a"), pg("b/backup (2).sql", "b"), raw("b/Backup final NEU.zip")},
			"b/backup (1).sql b/backup (2).sql", []string{"/b/Backup final NEU.zip (1"}},
		"split and unfinished": {[]dumpFile{pg("b/shop-2026-06-09.sql.gz", "a"), raw("b/big-2026-06-09.sql.gz.aa"), raw("b/big-2026-06-09.sql.gz.ab"), raw("b/shop-2026-06-10.sql.gz.tmp")},
			"b/shop-*.sql.gz", []string{"/b/big-*.sql.gz.aa (1", "/b/shop-*.sql.gz.tmp (1"}},
		"four times a day, for longer by the week": {[]dumpFile{
			{"b/hourly/shop-2026-06-09_0000.sql", now.Add(-28 * time.Hour), []string{"a", "b"}}, {"b/hourly/shop-2026-06-09_0600.sql", now.Add(-22 * time.Hour), []string{"a", "b"}},
			{"b/hourly/shop-2026-06-09_1200.sql", now.Add(-16 * time.Hour), []string{"a", "b"}}, {"b/hourly/shop-2026-06-09_1800.sql", now.Add(-10 * time.Hour), []string{"a", "b"}},
			{"b/weekly/shop-2026-06-07_0000.sql", now.Add(-76 * time.Hour), []string{"a"}}, {"b/monthly/crm-2026-06-01_0000.sql", now.Add(-9 * 24 * time.Hour), []string{"c"}}},
			"b/hourly/shop-*.sql b/monthly/crm-*.sql", []string{"The weekly ones of the same database get no drill"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, text := drillsFor(t, tc.files)
			if strings.Join(got, " ") != tc.dumps {
				t.Errorf("%q, want %s", got, tc.dumps)
			}
			for _, w := range tc.says {
				if !strings.Contains(text, w) {
					t.Errorf("no %q", w)
				}
			}
			if len(tc.says) == 0 && strings.Contains(text, "no drill") {
				t.Errorf("needless notes")
			}
			if t.Failed() {
				t.Log(text)
			}
		})
	}
}
