package check

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kinryulabs/undisaster/internal/model"
)

// These functions read bytes that came from a backup, which may be damaged or forged.
// "go test" runs the seeds; "go test -fuzz FuzzSQLite ./internal/check" looks for more.

func FuzzWAL(f *testing.F) {
	head := binary.BigEndian.AppendUint32(nil, 0x377f0682)
	head = binary.BigEndian.AppendUint32(head, 3007000)
	head = binary.BigEndian.AppendUint32(head, 512)
	f.Add(append(head, make([]byte, 20+24+512)...))
	f.Add([]byte{})
	f.Add(head)
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, data []byte) {
		file := filepath.Join(dir, "db-wal")
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = walLosesData(file)
		_, _ = namesSuperJournal(file)
	})
}

// Whatever the file holds, the check must end with a verdict, not write anywhere else,
// and not pass a database that is not one.
func FuzzSQLite(f *testing.F) {
	f.Add([]byte("SQLite format 3\x00"), []byte{})
	f.Add([]byte("not a database"), []byte("journal"))
	f.Fuzz(func(t *testing.T, db, journal []byte) {
		root := t.TempDir()
		tree := filepath.Join(root, "data")
		must(t, os.Mkdir(tree, 0o700))
		must(t, os.WriteFile(filepath.Join(tree, "app.db"), db, 0o600))
		if len(journal) > 0 {
			must(t, os.WriteFile(filepath.Join(tree, "app.db-journal"), journal, 0o600))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r := Run(ctx, &model.Env{Root: tree, Snapshot: model.Snapshot{Time: time.Now()}}, model.Check{Type: "sqlite", Path: "app.db"})
		if r.Status == model.Pass && !strings.HasPrefix(string(db), "SQLite format 3\x00") && len(journal) == 0 {
			t.Errorf("passed: %+v", r)
		}
		if got, _ := os.ReadDir(root); len(got) != 1 {
			t.Errorf("left behind: %v", got)
		}
	})
}

func FuzzTimesAndNames(f *testing.F) {
	for _, s := range []string{"2026-05-10 12:00:00+00", "1746878400", "1e400", "../../etc", "a/./b", "\x00", "NaN", "9999999999999999999"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		judgeNewest(s, time.Now(), time.Hour)
		judgeMin(s, 1)
		if rel, err := cleanRel(s); err == nil && rel != "" && !filepath.IsLocal(rel) {
			t.Errorf("%q leads out: %q", s, rel)
		}
		if out := show(s); !utf8.ValidString(out) || strings.ContainsAny(out, "\x1b\n\r\x00") {
			t.Errorf("%q is shown as %q", s, out)
		}
		sound([]byte(s))
		kind(s)
	})
}
