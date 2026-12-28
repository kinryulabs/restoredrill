package discover

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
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
	got, _ := tree{"d/shop-2026-06-08.archive": "x", "d/shop-x/y.archive": "x"}.propose(t, true, 0, "/d")
	_ = got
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
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(seed, 0))
	open, written := 0, 0
	for range 150 {
		root := t.TempDir()
		owner := map[string]string{}
		s := NewScan(now, true, nil)
		for _, i := range r.Perm(len(names))[:2+r.IntN(5)] {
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
				s.Add(source.Entry{Path: p, Type: "file", ModTime: now.Add(time.Duration(day) * time.Hour)})
			}
		}
		for _, d := range s.sorted() {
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
				if owner[rel] != mine {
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
	t.Logf("%d written, %d left open", written, open)
	if open > written/10 {
		t.Error("too many were left open to be of use")
	}
}
