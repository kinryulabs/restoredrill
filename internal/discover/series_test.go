package discover

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/check"
	"github.com/kinryulabs/undisaster/internal/source"
)

const digits4, digits2 = "[0-9][0-9][0-9][0-9]", "[0-9][0-9]"
const dateDigits = digits4 + "-" + digits2 + "-" + digits2

func TestPatternFindsOnlyItsOwnDumps(t *testing.T) {
	dump := pgDump("17.1", "orders")
	for name, tc := range map[string]struct {
		files   []string
		pattern string // for the first file's series
		says    string
	}{
		"alone":              {[]string{"d/shop-2026-06-08.sql", "d/shop-2026-06-09.sql"}, "d/shop-*.sql", "Now it fits 2 files, the last of them /d/shop-2026-06-09.sql."},
		"weekdays":           {[]string{"d/shop-mon.sql", "d/shop-tue.sql", "d/shop-wed.sql", "d/shop-test.sql"}, "d/shop-[mtwfs][aehoru][deintu].sql", "because /d/shop-test.sql is something else"},
		"long weekdays":      {[]string{"d/shop-Monday.sql", "d/shop-Tuesday.sql", "d/shop-test.sql"}, "d/shop-[MTWFS]*day.sql", ""},
		"dated folders":      {[]string{"d/2026-06-08/shop.sql", "d/2026-06-09/shop.sql", "d/test/shop.sql"}, "d/" + dateDigits + "/shop.sql", "because /d/test/shop.sql"},
		"a number in a name": {[]string{"d/shop-2026-06-01.sql", "d/shop-2-2026-06-09.sql"}, "d/shop-" + dateDigits + ".sql", "because /d/shop-2-2026-06-09.sql"},
		"older member only":  {[]string{"d/shop-2026-06-01.sql", "d/shop-a-2026-06-02.sql", "e/x.sql"}, "d/shop-" + dateDigits + ".sql", ""},
		"nothing is right":   {[]string{"d/shop-2026-06-01.sql", "d/shop-9999-99-99.sql"}, FillIn, "does not find /d/shop-9999-99-99.sql as well"},
		"in a program":       {[]string{"vendor/shop-2026-06-01.sql"}, "", ""},
		"beside a program's": {[]string{"2026-06-09/shop.sql", "vendor/shop.sql"}, dateDigits + "/shop.sql", ""},
		"date after ending":  {[]string{"d/db.sql-20260609.gz", "d/db.sql-test-20260609.gz"}, "d/db.sql-" + digits4 + digits4 + ".gz", ""},
		"day first":          {[]string{"d/shop_08-06-2026.sql", "d/shop_09-06-2026.sql"}, "d/shop_*.sql", "Now it fits 2 files"},
		"day first, dots":    {[]string{"d/shop_08.06.2026.sql", "d/shop_09.06.2026.sql"}, "d/shop_*.sql", ""},
		"only weekdays":      {[]string{"d/sat.sql", "d/sun.sql"}, "d/*.sql", "CHECK: nothing but a day or date in the names"},
		"only dates":         {[]string{"dumps/2026-06-08.sql", "dumps/2026-06-09.sql"}, "dumps/*.sql", "CHECK: nothing but a day or date in the names"},
		"months":             {[]string{"d/2026-05/shop.sql"}, "d/*/shop.sql", ""},
		"hidden":             {[]string{"2026-06-09/shop.sql", ".old/shop.sql"}, "*/shop.sql", ""},
		"end of the name":    {[]string{"d/shop.sql-20260609"}, "d/shop.sql-" + digits4 + digits4, ""},
	} {
		t.Run(name, func(t *testing.T) {
			tr := tree{}
			for _, f := range tc.files {
				tr[f] = dump
			}
			got, text := tr.propose(t, true, 1<<20, "/")
			found := tc.pattern == ""
			for _, d := range got {
				found = found || d.Vars["dump"] == tc.pattern
			}
			if !found {
				t.Errorf("no pattern %s in:\n%s", tc.pattern, text)
			}
			contains(t, text, tc.says)
		})
	}
}

// The names that backup programs give, with the days they were made before the snapshot.
func TestBackupProgramsNames(t *testing.T) {
	for name, tc := range map[string]struct {
		files   map[string]int
		pattern string
		says    string
	}{
		"automysqlbackup 2": {map[string]int{
			"b/daily/shop/shop_2026-06-10_04h00m.Wednesday.sql.gz": 0, "b/daily/shop/shop_2026-06-09_04h00m.Tuesday.sql.gz": 1, "b/daily/shop/shop_2026-06-08_04h00m.Monday.sql.gz": 2,
			"b/weekly/shop/shop_week.23.2026-06-06_04h00m.sql.gz": 4, "b/weekly/shop/shop_week.22.2026-05-30_04h00m.sql.gz": 11,
			"b/monthly/shop/shop_2026-06-01_04h00m.June.shop.sql.gz": 9, "b/monthly/shop/shop_2026-05-01_04h00m.May.shop.sql.gz": 40,
		}, "b/daily/shop/shop_*.sql.gz", "The weekly and monthly ones of the same database get no drill."},
		"automysqlbackup 2, one file": {map[string]int{
			"b/daily/2026-06-10_04h00m.Wednesday.sql.gz": 0, "b/daily/2026-06-09_04h00m.Tuesday.sql.gz": 1,
			"b/weekly/week.23.2026-06-06_04h00m.sql.gz": 4, "b/monthly/2026-06-01_04h00m.June.all-databases.sql.gz": 9,
		}, "b/daily/*.sql.gz", ""},
		"automysqlbackup 3, on the day of the weekly one": {map[string]int{
			"b/daily/shop/daily_shop_2026-06-09_04h00m_Tuesday.sql.gz": 1, "b/daily/shop/daily_shop_2026-06-08_04h00m_Monday.sql.gz": 2,
			"b/weekly/shop/weekly_shop_2026-06-10_04h00m_24.sql.gz": 0, "b/monthly/shop/monthly_shop_2026-06-01_04h00m_June.sql.gz": 9,
		}, "b/daily/shop/daily_shop_*.sql.gz", ""},
		"autopostgresqlbackup": {map[string]int{
			"b/daily/shop/shop_2026-06-10_04h00m.sql.gz": 0, "b/weekly/shop/shop_2026-06-07_04h00m.sql.gz": 3, "b/monthly/shop/shop_2026-06-01_04h00m.sql.gz": 9,
		}, "b/daily/shop/shop_*.sql.gz", ""},
		"postgres-backup-local": {map[string]int{
			"b/last/shop-20260610-040000.sql.gz": 0, "b/daily/shop-20260610.sql.gz": 0, "b/weekly/shop-202624.sql.gz": 0, "b/monthly/shop-202606.sql.gz": 0,
		}, "b/last/shop-*.sql.gz", "The daily and weekly and monthly ones"},
		"daily ones stopped": {map[string]int{
			"b/daily/shop-2026-04-10.sql.gz": 61, "b/weekly/shop-2026-06-07.sql.gz": 3,
		}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewScan(now, true, nil)
			for f, days := range tc.files {
				s.Add(source.Entry{Path: f, Type: "file", Size: 9, ModTime: now.AddDate(0, 0, -days)})
			}
			for _, e := range s.Peek(100, 1000) {
				s.Look(t.Context(), e.Path, strings.NewReader(pgDump("17.1", "orders")))
			}
			drills, notes := s.Propose(nil, Defaults{"postgres": {"image": "x:17"}})
			if tc.pattern == "" {
				if len(drills) != 2 {
					t.Errorf("%+v", drills)
				}
				return
			}
			if len(drills) != 1 || drills[0].Vars[0].Value != tc.pattern {
				t.Fatalf("want one drill with %s: %+v", tc.pattern, drills)
			}
			if len(notes) > 0 || !strings.Contains(strings.Join(drills[0].Notes, " "), tc.says) {
				t.Errorf("no %q in %q, or too much in %q", tc.says, drills[0].Notes, notes)
			}
		})
	}
}

// The word next to a date is only a day or month if it is the right one for that date.
func TestUndateWords(t *testing.T) {
	for in, want := range map[string]string{
		"shop_2026-12-28_04h00m.Monday.sql.gz":     "shop_*.sql.gz",
		"shop_2026-12-28_04h00m.Tuesday.sql.gz":    "shop_*.Tuesday.sql.gz",
		"august-2026-12-28.sql":                    "august-*.sql",
		"december-2026-12-28.sql":                  "*.sql",
		"shop_week.52.2026-12-27_04h00m.sql":       "shop_*.sql",
		"shop_week.7.2026-12-27.sql":               "shop_week.7.*.sql",
		"weekly_shop_2026-12-27_04h00m_52.sql":     "weekly_shop_*.sql",
		"shop_2026-12-27_7.sql":                    "shop_*_7.sql",
		"shop_2026-12-01_04h00m.December.shop.sql": "shop_*.shop.sql",
		"shop-2026-12-28-main.sql":                 "shop-*-main.sql",
		"shop_12-28-2026.sql":                      "shop_*.sql",
		"shop-2-28.12.2026.sql":                    "shop-2-*.sql",
		"shop-202652.sql":                          "shop-*.sql",
		"shop-202699.sql":                          "shop-202699.sql",
	} {
		u := undate(in)
		if u.loose != want {
			t.Errorf("%s: %s, want %s", in, u.loose, want)
		}
		if !findsPart(u.tight, in) || !findsPart(u.loose, in) {
			t.Errorf("%s does not fit %s", in, u.tight)
		}
	}
}

// Another name for each day that is not understood: at least say so.
func TestSplitSeriesIsNamed(t *testing.T) {
	notes := func(apart time.Duration, tables ...string) string {
		s := NewScan(now, true, nil)
		for i, n := range []string{"Montag", "Dienstag", "Mittwoch"} {
			s.Add(source.Entry{Path: "d/shop-" + n + ".sql", Type: "file", Size: 9, ModTime: now.Add(-time.Duration(i) * apart)})
		}
		for i, e := range s.Peek(100, 1000) {
			s.Look(t.Context(), e.Path, strings.NewReader(pgDump("17.1", tables[i%len(tables)])))
		}
		_, notes := s.Propose(nil, Defaults{"postgres": {"image": "x:17"}})
		return strings.Join(notes, " ")
	}
	if got := notes(24*time.Hour, "orders"); !strings.Contains(got, "CHECK: these dumps hold the same tables") || !strings.Contains(got, "/d/shop-Mittwoch.sql") {
		t.Errorf("got %q", got)
	}
	if got := notes(time.Minute, "orders"); got != "" {
		t.Errorf("made in one night: %q", got)
	}
	if got := notes(24*time.Hour, "a", "b", "c"); got != "" {
		t.Errorf("other tables: %q", got)
	}
}

func TestDeepNeighboursAreNamed(t *testing.T) {
	const deep = "home/me/server/docker/volumes/"
	tr := tree{deep + "vault/db.sqlite3": "x", deep + "vault/rsa_key.pem": "x", deep + "photos/2026/a.jpg": "xx", deep + "a/b": "x", "home/me/server/z/y/x/w/v": "x"}
	got, text := tr.propose(t, true, 0, "/home/me")
	want(t, got, "vaultwarden", "vaultwarden", "/"+deep+"vault")
	contains(t, text, "/"+deep+"photos (1 file, 2 bytes)", "/"+deep+"a (1 file", "/home/me/server/z (1 file")
	got, text = tree{deep + "a/x.sql": pgDump("17.1", "orders"), deep + "b/c": "x"}.propose(t, true, 1<<20, "/home/me")
	want(t, got, "x", "postgres", "/"+deep+"a/x.sql")
	contains(t, text, "/"+deep+"b (1 file")

	many := tree{deep + "z/x.sql": pgDump("17.1", "orders")}
	for i := range maxBelow + 1 {
		many[fmt.Sprintf("%sf%d/a", deep, i)] = "x"
	}
	_, text = many.propose(t, true, 1<<20, "/home/me")
	contains(t, text, "not everything was looked at")
}

func TestLinksAreNotTakenForDumps(t *testing.T) {
	s := NewScan(now, true, nil)
	for _, e := range []source.Entry{
		{Path: "d/2026-06-08/shop.sql", Type: "file"}, {Path: "d/2026-06-09/shop.sql", Type: "file"}, {Path: "d/test", Type: "symlink"},
		{Path: "e/wiki-2026-06-09.sql", Type: "file"}, {Path: "e/wiki-now.sql", Type: "symlink"},
	} {
		s.Add(e)
	}
	for _, d := range s.sorted() {
		if w := s.place(d, false); w.clash != "" || strings.Contains(w.path(), "*") {
			t.Errorf("%+v", w)
		}
	}
}

func TestTooManyNamesToCompare(t *testing.T) {
	s := NewScan(now, true, nil)
	s.Add(source.Entry{Path: "d/shop-2026-06-08.sql", Type: "file"})
	s.namesLost = true
	if w := s.place(s.sorted()[0], false); w.clash == "" {
		t.Errorf("%+v", w)
	}
}

func TestImmichPattern(t *testing.T) {
	own := "p/backups/immich-db-backup-20260609T020000-v2.1.0-pg14.19.sql.gz"
	got, _ := tree{"p/upload/a": "x", own: "x", "p/backups/immich-db-backup-test.sql.gz": "x"}.propose(t, true, 1<<20, "/p")
	want(t, got, "immich", "immich", "/p/backups /p/upload", "dump=p/backups/immich-db-backup-[0-9]*.sql.gz")
}

func TestMongoPatternCrossesFolders(t *testing.T) {
	s := tree{"d/shop-2026-06-08.archive": "x", "d/shop-x/y.archive": "x"}.scan(t, true, 1)
	for _, d := range s.sorted() {
		if d.newest.Path == "d/shop-2026-06-08.archive" {
			if w := s.place(d, true); w.name != "shop-"+dateDigits+".archive" {
				t.Errorf("%+v", w)
			}
			if w := s.place(d, false); w.name != "shop-*.archive" {
				t.Errorf("%+v", w)
			}
		}
	}
}

// Many databases, each with a habit of naming its dumps, in shared folders. Whatever
// place writes is looked up in real files, with the other databases' dumps the newer ones.
func TestNoPatternFindsAnotherDatabase(t *testing.T) {
	names := []string{"shop", "shop-2", "shop-test", "test", "shop_a", "shop2", "2", "a[b]", "sh*p", ".shop", "shop-20", "t"}
	habits := []func(db string, day int) string{
		func(db string, day int) string { return db + ".sql" },
		func(db string, day int) string { return fmt.Sprintf("%s-2026-05-%02d.sql", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s_202605%02d_0200.sql", db, day) },
		func(db string, day int) string { return fmt.Sprintf("2026-05-%02d-%s.sql", day, db) },
		func(db string, day int) string { return fmt.Sprintf("%s.sql-202605%02d", db, day) },
		func(db string, day int) string {
			return db + "-" + []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}[day%7] + ".sql"
		},
		func(db string, day int) string { return fmt.Sprintf("2026-05-%02d/%s.sql", day, db) },
		func(db string, day int) string { return fmt.Sprintf("2026-05-%02d/%s/db.sql", day, db) },
		func(db string, day int) string { return fmt.Sprintf("%s/2026-05-%02d.sql", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s/db.sql", db) },
		func(db string, day int) string { return fmt.Sprintf("%s.sql-202605%02d.gz", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s_%02d-05-2026.sql", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s_%02d.05.2026.sql", db, day) },
		func(db string, day int) string {
			return fmt.Sprintf("%s_2026-05-%02d_04h00m.%s.sql.gz", db, day, time.Date(2026, 5, day, 0, 0, 0, 0, time.UTC).Weekday())
		},
		func(db string, day int) string {
			return fmt.Sprintf("%s_week.%d.2026-05-%02d_04h00m.sql.gz", db, 18+(day+3)/7, day)
		},
		func(db string, day int) string {
			return fmt.Sprintf("%s_2026-05-%02d_04h00m.May.%s.sql.gz", db, day, db)
		},
		func(db string, day int) string { return fmt.Sprintf("%s-20260%d.sql", db, day) },
		func(db string, day int) string {
			return fmt.Sprintf("all-2026-05-%02d_%d.sql", day, 1001+slices.Index(names, db))
		},
		func(db string, day int) string {
			return fmt.Sprintf("all-2026-05-%02d_145406_%d.sql", day, 1001+slices.Index(names, db))
		},
		func(db string, day int) string { return fmt.Sprintf("%s-%02d.sql", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s-2026-05-%02d.backup", db, day) },
		// Not dumps, or not recognised as such.
		func(db string, day int) string { return fmt.Sprintf("shop.sql-%s-202605%02d.gz", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s.sql-notes%d.gz", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s-2026-05-%02d.txt", db, day) },
		func(db string, day int) string { return fmt.Sprintf("%s-00%d.sql/toc.dat", db, day) },
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(seed, 0))
	open, written, unclear := 0, 0, 0
	for range 300 {
		root := t.TempDir()
		owner := map[string]string{}
		s := NewScan(now, true, nil)
		for nth, i := range r.Perm(len(names))[:2+r.IntN(5)] {
			db, habit := names[i], habits[r.IntN(len(habits))]
			for day := range 1 + r.IntN(4) {
				p := path.Join("d", habit(db, day+1))
				if _, taken := owner[p]; taken {
					continue
				}
				owner[p] = db
				full := filepath.Join(root, p)
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if up := path.Dir(p); up != "d" {
					s.Add(source.Entry{Path: up, Type: "dir"})
				}
				s.Add(source.Entry{Path: p, Type: "file", ModTime: now.AddDate(0, 0, day).Add(time.Duration(nth) * 20 * time.Second)})
			}
		}
		s.untangle()
		for _, d := range s.sorted() {
			if d.unclear {
				unclear++
				continue // and that is said
			}
			mine := owner[d.newest.Path]
			for p, db := range owner { // the others are newer
				at := now
				if db != mine {
					at = now.AddDate(1, 0, 0)
				}
				if err := os.Chtimes(filepath.Join(root, p), at, at); err != nil {
					t.Fatal(err)
				}
			}
			for _, across := range []bool{false, true} {
				w := s.place(d, across)
				if w.clash != "" {
					open++
					continue
				}
				written++
				got, err := check.Resolve(root, w.path())
				if err != nil {
					t.Fatalf("%s finds nothing: %v\n%v", w.path(), err, owner)
				}
				rel, _ := filepath.Rel(root, got)
				if info, err := os.Stat(got); err != nil || !info.Mode().IsRegular() || owner[rel] != mine {
					t.Fatalf("%s, for %s, finds %s\n%v", w.path(), d.newest.Path, rel, owner)
				}
				if dir, name := d.varies(); across && !dir && name { // as the recipe for MongoDB does
					cmd := exec.Command("find", ".", "-type", "f", "-path", "./"+w.name)
					cmd.Dir = filepath.Join(root, d.firstDir)
					out, err := cmd.Output()
					if err != nil {
						t.Fatal(err)
					}
					for _, f := range strings.Fields(string(out)) {
						if p := path.Join(d.firstDir, f); owner[p] != mine {
							t.Fatalf("find: %s, for %s, finds %s\n%v", w.name, d.newest.Path, p, owner)
						}
					}
				}
			}
		}
	}
	t.Logf("%d written, %d left open, %d unclear", written, open, unclear)
	if open+unclear > written/10 {
		t.Error("too many were left open to be of use")
	}
}
