package check

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestDamagedLog(t *testing.T) {
	live := filepath.Join(t.TempDir(), "live.db")
	db, err := sql.Open("sqlite", "file:"+live)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	run := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	run("PRAGMA journal_mode=WAL")
	run("PRAGMA wal_autocheckpoint=0")
	run("CREATE TABLE t (x)")
	run("INSERT INTO t VALUES (1)")
	run("PRAGMA wal_checkpoint(TRUNCATE)")
	for i := range 50 {
		run(fmt.Sprintf("INSERT INTO t VALUES (%d)", i))
	}
	main, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(live + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	at := func(i int) func([]byte) []byte {
		return func(b []byte) []byte { b[i] ^= 0xff; return b }
	}
	last := len(wal) - 4096 - 24
	for _, c := range []struct {
		name string
		harm func([]byte) []byte
		want model.Status
	}{
		{"whole", func(b []byte) []byte { return b }, model.Pass},
		{"page of the first frame", at(32 + 24 + 100), model.Fail},
		{"salt of the first frame", at(32 + 8), model.Fail},
		{"header", at(0), model.Fail},
		{"last frame half written", func(b []byte) []byte { return b[:len(b)-100] }, model.Pass},
		{"last frame scrambled", at(last + 100), model.Pass},
	} {
		root := filepath.Join(t.TempDir(), "data")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string][]byte{"a.db": main, "a.db-wal": c.harm(append([]byte(nil), wal...))} {
			if err := os.WriteFile(filepath.Join(root, name), body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		least := int64(1)
		got := Run(context.Background(), &model.Env{Root: root}, model.Check{Type: "sqlite", Path: "a.db", Query: "SELECT count(*) FROM t", Min: &least})
		if got.Status != c.want {
			t.Errorf("%s: %s: %s", c.name, got.Status, got.Detail)
		}
	}
}
