package check

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

const (
	sqliteCorrupt = 11
	sqliteNotADB  = 26

	copyTries = 5
	copyPause = 300 * time.Millisecond
)

// verdictError carries a finished verdict through an error return.
type verdictError struct{ verdict }

func (e *verdictError) Error() string { return e.detail }

// openSQLite opens a private copy of the database at pattern. A copy, because even a
// read-only connection may create or rewrite the -wal and -shm files beside it, and the
// app may be using them. The copy goes next to the restored tree, where the drill
// deletes it even after a crash.
func openSQLite(ctx context.Context, env *model.Env, pattern string) (db *sql.DB, done func(), err error) {
	rel, err := resolveRel(env.Root, pattern)
	if err != nil {
		return nil, nil, &verdictError{missingPath(env.Root, pattern, err)}
	}
	if info, err := os.Lstat(tree(env.Root).host(rel)); err == nil && env.OnlyListed(info) {
		return nil, nil, &verdictError{unproven("The database %s was not in the sample. Leave out sample.", show(pattern))}
	}
	dir, err := os.MkdirTemp(filepath.Dir(filepath.Clean(env.Root)), "sqlite-")
	if err != nil {
		return nil, nil, &verdictError{unproven("There was nowhere to put a working copy of the database.")}
	}
	cleanup := func() { os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	file := filepath.Join(dir, "copy.db")
	if err := copyDatabase(ctx, env.Root, rel, file); err != nil {
		var v *verdictError
		if !errors.As(err, &v) {
			v = &verdictError{unproven("The database %s could not be copied for checking.", show(pattern))}
			if errors.Is(err, fs.ErrPermission) {
				v = &verdictError{unproven("undisaster is not allowed to read the database %s.", show(pattern))}
			}
		}
		return nil, nil, v
	}
	if named, err := namesSuperJournal(file + "-journal"); err != nil {
		return nil, nil, err
	} else if named {
		return nil, nil, &verdictError{unproven("The database was saved in the middle of a change that spans several databases, so it cannot be opened safely.")}
	}
	if lost, err := walLosesData(file + "-wal"); err != nil {
		return nil, nil, err
	} else if lost {
		return nil, nil, &verdictError{fail("The database's log of recent changes (%s) is damaged, so changes that were already saved are lost.", show(filepath.Base(rel)+"-wal"))}
	}
	u := url.URL{Scheme: "file", Path: file, RawQuery: "mode=rw"}
	db, err = sql.Open("sqlite", u.String())
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1) // so the settings below hold for every query
	// Restored rows that SQLite has to put aside stay in the run folder too. The pragma is
	// old, but unlike the variable SQLITE_TMPDIR it works in a running program.
	temp := "PRAGMA temp_store_directory='" + strings.ReplaceAll(dir, "'", "''") + "'"
	for _, q := range []string{temp, "PRAGMA trusted_schema=OFF", "PRAGMA query_only=ON"} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			db.Close()
			return nil, nil, err
		}
	}
	// A crafted view can return values of a gigabyte, one after the other.
	conn, err := db.Conn(ctx)
	if err == nil {
		_, err = sqlite.Limit(conn, 0 /* SQLITE_LIMIT_LENGTH */, 256<<20)
		err = errors.Join(err, conn.Close())
	}
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return db, func() { db.Close(); cleanup() }, nil
}

// namesSuperJournal reports whether a rollback journal ends in the name of another
// file. SQLite would open that file and then delete it, wherever on this machine it
// lies, so a crafted backup could delete anything the user can.
func namesSuperJournal(file string) (bool, error) {
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() < 16 {
		return false, err
	}
	end := make([]byte, 8)
	_, err = f.ReadAt(end, info.Size()-8)
	return string(end) == "\xd9\xd5\x05\xf9\x20\xa1\x63\xd7", err
}

// copyDatabase copies the database with its write-ahead log or rollback journal, which
// hold data the main file lacks. -shm is left out: it is only an index of the log, and
// SQLite rebuilds it. A copy counts only if nothing changed while it was made, since
// the app may be writing to the database.
func copyDatabase(ctx context.Context, rootDir, rel, dst string) error {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer root.Close()
	for try := 0; ; try++ {
		before, err := databaseState(root, rel)
		if err != nil {
			return err
		}
		if !before[0].regular {
			return &verdictError{fail("%s is not a file, so it cannot be the database.", show(rel))}
		}
		if before[0].size == 0 {
			return &verdictError{fail("The database %s is an empty file.", show(rel))}
		}
		if err := room(filepath.Dir(dst), before[0].size+before[1].size+before[2].size); err != nil {
			if errors.Is(err, disk.ErrFull) {
				return &verdictError{unproven("The database could not be checked, because a working copy of it does not fit on the disk: %v.", err)}
			}
			return err
		}
		var copyErr error
		for i, suffix := range sqliteFiles {
			_ = os.Remove(dst + suffix)
			if before[i].regular && copyErr == nil {
				copyErr = copyFile(ctx, root, rel+suffix, dst+suffix, before[i].size)
			}
		}
		after, err := databaseState(root, rel)
		if err != nil {
			return err
		}
		if before == after {
			return copyErr
		}
		if try+1 == copyTries {
			return &verdictError{unproven("The app kept writing to the database, so no steady copy could be checked.")}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(copyPause):
		}
	}
}

var room = disk.Room // a variable for tests

var sqliteFiles = [3]string{"", "-wal", "-journal"}

type fileState struct {
	regular bool
	size    int64
	changed int64
}

func databaseState(root *os.Root, rel string) (s [3]fileState, err error) {
	for i, suffix := range sqliteFiles {
		info, err := root.Lstat(rel + suffix)
		if err != nil {
			if i > 0 && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return s, err
		}
		s[i] = fileState{info.Mode().IsRegular(), info.Size(), info.ModTime().UnixNano()}
		if i > 0 && !s[i].regular {
			return s, fmt.Errorf("%s is not a file", suffix)
		}
	}
	return s, nil
}

// copyFile copies at most limit bytes: a file that grew meanwhile is copied again anyway.
func copyFile(ctx context.Context, root *os.Root, from, to string, limit int64) error {
	in, err := openIn(root, from)
	if err != nil {
		return err
	}
	defer in.Close()
	rd := io.LimitReader(in, limit)
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	for err == nil {
		if err = ctx.Err(); err == nil {
			_, err = io.CopyN(out, rd, 256<<20) // in steps, so that a stop is noticed
		}
	}
	if err == io.EOF {
		err = nil
	}
	return errors.Join(err, out.Close())
}

func sqliteCheck(ctx context.Context, env *model.Env, c model.Check) verdict {
	db, done, err := openSQLite(ctx, env, c.Path)
	if err != nil {
		return sqliteFailed(ctx, env, err)
	}
	defer done()

	var problems []string
	rules, kinds := 0, 0
	err = eachRow(ctx, db, "PRAGMA integrity_check(100)", false, func(v value) bool {
		// The live database has a row like this too: the app changed the rule afterwards.
		switch {
		case strings.HasPrefix(v.text, "CHECK constraint failed in "), strings.HasPrefix(v.text, "NULL value in "):
			rules++
		case strings.HasPrefix(v.text, "TEXT value in "), strings.HasPrefix(v.text, "NUMERIC value in "):
			kinds++
		default:
			problems = append(problems, v.text)
		}
		return true
	})
	if err != nil {
		return sqliteFailed(ctx, env, err)
	}
	if len(problems) == 0 && kinds > 0 {
		return unproven("Some values are of another kind than their column, which is damage or was done by the app. Run PRAGMA integrity_check on the live database: if it names them too, the backup is not at fault.")
	}
	if len(problems) == 0 && rules >= 100 {
		return unproven("SQLite's integrity check stopped at 100 rows that break a rule of their table, so damage could go unseen.")
	}
	if len(problems) > 0 && problems[0] != "ok" {
		n := plural(int64(len(problems)), "problem", "problems")
		if len(problems) >= 100 {
			n = "at least " + n
		}
		return fail("The database is damaged: SQLite's own integrity check found %s.", n)
	}
	var tables int64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&tables); err != nil {
		return sqliteFailed(ctx, env, err)
	}
	if tables == 0 {
		return fail("The database is intact but empty: it has no tables.")
	}
	if strings.TrimSpace(c.Query) == "" {
		if c.Min != nil || c.Newest > 0 {
			return unproven("The recipe sets a limit but gives no query to compare it with.")
		}
		return pass("The database is intact.")
	}
	var rows []value
	err = eachRow(ctx, db, c.Query, false, func(v value) bool {
		rows = append(rows, v)
		return len(rows) < 2
	})
	if err != nil {
		return sqliteFailed(ctx, env, err)
	}
	v := judge(c, env.Snapshot.Time, rows)
	if v.status == model.Pass {
		v.detail = "The database is intact. " + v.detail
	}
	return v
}

func sqliteFailed(ctx context.Context, env *model.Env, err error) verdict {
	var v *verdictError
	if errors.As(err, &v) {
		return v.verdict
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case sqliteCorrupt:
			return fail("The database is damaged: SQLite could not read all of it.")
		case sqliteNotADB:
			return fail("The file is not a readable SQLite database; it is damaged or encrypted.")
		}
	}
	return queryFailed(ctx, env, "", err)
}

// eachRow calls each for every row of a one-column query until it returns false. With
// sized, the query may have a second column.
func eachRow(ctx context.Context, db *sql.DB, query string, sized bool, each func(value) bool) error {
	query = trimQuery(query)
	one := query
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "PRAGMA") {
		// "+v" hides the column's declared type. Given a DATETIME column, the driver
		// would turn text into a time and lose whether it had a time zone.
		one = "WITH undisaster(v) AS (\n" + query + "\n) SELECT +v FROM undisaster"
	}
	rows, err := db.QueryContext(ctx, one)
	if sized && err != nil && strings.Contains(err.Error(), "values for 1 columns") {
		rows, err = db.QueryContext(ctx, "WITH undisaster(v, size) AS (\n"+query+"\n) SELECT +v, +size FROM undisaster")
	}
	if err != nil {
		if strings.Contains(err.Error(), "values for ") {
			return errColumns
		}
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		var raw, size any
		if err := rows.Scan([]any{&raw, &size}[:len(cols)]...); err != nil {
			return err
		}
		if !each(value{text: fieldText(raw), null: raw == nil, size: fieldText(size)}) {
			return nil
		}
	}
	return rows.Err()
}

func fieldText(raw any) string {
	switch x := raw.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}
