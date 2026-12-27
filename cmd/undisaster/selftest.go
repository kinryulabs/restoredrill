package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/internal/drill"
	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
)

// The recipe of a made-up photo app, with one check for each way its backup gets broken.
const selftestRecipe = `
checks:
  - type: sqlite
    name: The accounts are there
    path: app/app.sqlite
    query: SELECT count(*) FROM users
    min: 1
  - type: files_match
    name: Every photo the database lists is there in full
    path: app/app.sqlite
    query: SELECT path, bytes FROM photos
    root: app/photos
  - type: file_types
    name: The photos are photos
    path: app/photos
  - type: files
    name: The newest photo is recent
    path: app/photos
    newest: 2d
`

const selftestPhotos = 40

// selftest answers "who checks the checker?": it drills a good backup of a made-up app,
// and then breaks it in the ways backups break. Nothing real is touched.
func selftest(ctx context.Context, out io.Writer) (int, error) {
	dir, err := os.MkdirTemp("", "undisaster-selftest-")
	if err != nil {
		return 2, err
	}
	defer os.RemoveAll(dir)
	recipe := filepath.Join(dir, "recipe.yaml")
	if err := os.WriteFile(recipe, []byte(selftestRecipe), 0o600); err != nil {
		return 2, err
	}
	loaded, err := config.LoadRecipe(recipe, dir, nil)
	if err != nil {
		return 2, err
	}

	photo := func(n int) string { return filepath.Join("photos", fmt.Sprintf("%03d.jpg", n)) }
	// Seven bytes that never are the start of a photo or of text.
	scramble := []byte{0x9e, 0x00, 0xc1, 0x07, 0xfe, 0x13, 0x88}
	cases := []struct {
		name string
		want model.Status
		harm func(app string) error
	}{
		{"a good backup", model.Pass, func(string) error { return nil }},
		{"one photo is missing", model.Fail, func(app string) error { return os.Remove(filepath.Join(app, photo(7))) }},
		{"one photo is cut short", model.Fail, func(app string) error { return os.Truncate(filepath.Join(app, photo(7)), 100) }},
		{"the photos were encrypted", model.Fail, func(app string) error {
			for n := range selftestPhotos {
				f, err := os.OpenFile(filepath.Join(app, photo(n)), os.O_WRONLY, 0)
				if err != nil {
					return err
				}
				_, err = f.Write(scramble)
				f.Close()
				if err != nil {
					return err
				}
			}
			return nil
		}},
		{"the photo folder was not backed up", model.Fail, func(app string) error { return os.RemoveAll(filepath.Join(app, "photos")) }},
		{"the database is empty", model.Fail, func(app string) error { return selftestSQL(app, "DELETE FROM users") }},
		{"the database is cut short", model.Fail, func(app string) error { return os.Truncate(filepath.Join(app, "app.sqlite"), 5000) }},
		{"most of the backup is gone", model.Fail, func(app string) error {
			for n := range selftestPhotos - 5 {
				if err := os.Remove(filepath.Join(app, photo(n))); err != nil {
					return err
				}
			}
			return selftestSQL(app, "DELETE FROM photos WHERE id < 35")
		}},
		{"the backup job stopped a month ago", model.Fail, func(app string) error {
			old := time.Now().Add(-30 * 24 * time.Hour)
			return filepath.WalkDir(app, func(p string, _ os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				return os.Chtimes(p, old, old)
			})
		}},
		{"the backup is an empty folder", model.Fail, func(app string) error { return os.RemoveAll(app) }},
	}

	wrong := 0
	var good *model.Result
	for i, c := range cases {
		backup := filepath.Join(dir, fmt.Sprintf("backup-%d", i))
		app := filepath.Join(backup, "app")
		if err := selftestApp(app); err != nil {
			return 2, err
		}
		if err := c.harm(app); err != nil {
			return 2, err
		}
		d := model.Drill{Name: "selftest", MaxAge: model.Duration(2 * 24 * time.Hour), Loaded: loaded,
			Source: model.SourceSpec{Type: "dir", Path: backup}}
		src, err := source.New(d.Source)
		if err != nil {
			return 2, err
		}
		res := (&drill.Runner{WorkDir: filepath.Join(dir, "work"), Source: src, Before: good}).Run(ctx, d)
		if ctx.Err() != nil {
			return 2, ctx.Err()
		}
		if i == 0 {
			good = &res
		}
		mark := "ok   "
		if res.Status != c.want {
			mark = "WRONG"
			wrong++
		}
		fmt.Fprintf(out, "%s  %s: %s\n", mark, c.name, strings.ToUpper(string(res.Status)))
		if res.Status != model.Pass {
			fmt.Fprintf(out, "       %s\n", strings.TrimPrefix(res.Summary, "selftest "))
		}
	}
	if wrong > 0 {
		return 2, fmt.Errorf("%d of %d backups were judged wrongly, so do not trust this program's verdicts. Please report it", wrong, len(cases))
	}
	fmt.Fprintf(out, "\nAll %d judged rightly. This tested undisaster itself, not your backups or containers.\n", len(cases))
	return 0, nil
}

func selftestApp(app string) error {
	if err := os.MkdirAll(filepath.Join(app, "photos"), 0o700); err != nil {
		return err
	}
	statements := []string{"CREATE TABLE users (name TEXT)", "INSERT INTO users VALUES ('somebody')", "CREATE TABLE photos (id INTEGER, path TEXT, bytes INTEGER)"}
	body := append([]byte("\xff\xd8\xff\xe0"), make([]byte, 60_000)...)
	for n := range selftestPhotos {
		name := fmt.Sprintf("%03d.jpg", n)
		if err := os.WriteFile(filepath.Join(app, "photos", name), body, 0o600); err != nil {
			return err
		}
		statements = append(statements, fmt.Sprintf("INSERT INTO photos VALUES (%d, '%s', %d)", n, name, len(body)))
	}
	return selftestSQL(app, statements...)
}

func selftestSQL(app string, statements ...string) error {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(app, "app.sqlite"))
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec("BEGIN;" + strings.Join(statements, ";") + ";COMMIT")
	return err
}
