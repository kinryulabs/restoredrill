//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/kinryulabs/undisaster/internal/model"
)

// cluster is a live PostgreSQL server with a shop in it. Its administrator is not
// called postgres, as on many servers.
type cluster struct {
	*lab
	name string
}

func (l *lab) cluster(name, image string, args ...string) *cluster {
	l.Helper()
	c := &cluster{l, l.start(name, append([]string{"--volume=" + l.dir + ":" + l.dir, "--env=POSTGRES_USER=boss",
		"--env=POSTGRES_PASSWORD=" + fakePassword, image}, args...)...)}
	l.wait("postgres starts", func() error {
		_, err := l.try("", "podman", "exec", c.name, "pg_isready", "--host=127.0.0.1")
		return err
	})
	c.sql("boss", "CREATE DATABASE shop")
	c.sql("shop", `CREATE TABLE orders (id serial PRIMARY KEY, note text NOT NULL, created_at timestamptz NOT NULL DEFAULT now());
		CREATE INDEX ON orders (note);
		CREATE TABLE log (line text); -- without an index
		CREATE TABLE letters (id int PRIMARY KEY, body text);
		CREATE UNLOGGED TABLE scratch (id int);`)
	return c
}

func (c *cluster) fill() {
	c.Helper()
	c.sql("shop", `INSERT INTO orders (note) SELECT md5(i::text) FROM generate_series(1, 20000) i;
		INSERT INTO orders (note) SELECT chr(65 + i % 26) || ' b' || i FROM generate_series(1, 100) i;
		INSERT INTO orders (note) SELECT chr(97 + i % 26) || '-b' || i FROM generate_series(1, 100) i;
		INSERT INTO log SELECT md5(i::text) FROM generate_series(1, 5000) i;
		INSERT INTO letters SELECT 1, string_agg(md5(i::text), '') FROM generate_series(1, 5000) i;
		INSERT INTO scratch VALUES (1);`)
	c.sql("shop", "VACUUM ANALYZE")
}

func (c *cluster) sql(database, text string) string {
	c.Helper()
	return strings.TrimSpace(c.sh(text, "podman", "exec", "--interactive", c.name, "psql", "--quiet", "--no-align", "--tuples-only",
		"--set=ON_ERROR_STOP=1", "--username=boss", "--dbname="+database))
}

func (c *cluster) exec(script string) {
	c.Helper()
	c.sh("", "podman", "exec", c.name, "sh", "-ec", script)
}

// file says where a table or index lies in the data directory.
func (c *cluster) file(relation string) string {
	c.Helper()
	return c.sql("shop", "SELECT pg_relation_filepath("+relation+")")
}

func (c *cluster) base(folder, options string) {
	c.Helper()
	c.exec("pg_basebackup --username=boss --checkpoint=fast --pgdata=" + c.live + "/" + folder + " " + options)
}

func shopVars(image string, vars map[string]string) map[string]string {
	all := map[string]string{"data": "data", "image": image, "database": "shop", "query": "SELECT count(*) FROM orders", "min": "20200"}
	maps.Copy(all, vars)
	return all
}

func TestPostgresData(t *testing.T) {
	l := newLab(t)
	image := recipeDefault(t, "postgres-data", "image")
	db := l.cluster("data", image)
	db.base("data", "")
	l.backup("no-rows")
	l.asRoot("rm -r data")
	db.fill()
	orders, index, log, letters := db.file("'orders'"), db.file("'orders_pkey'"), db.file("'log'"),
		db.file("(SELECT reltoastrelid FROM pg_class WHERE relname = 'letters')")
	db.sql("shop", "CREATE EXTENSION pg_trgm")
	db.sql("boss", "CREATE DATABASE archive TEMPLATE shop ALLOW_CONNECTIONS false")
	archive := "base/" + db.sql("boss", "SELECT oid FROM pg_database WHERE datname = 'archive'")
	db.base("data", "")

	l.backup("healthy")
	l.backup("wal-left-out", "--exclude=pg_wal/*")
	l.backup("folder-left-out", "--exclude=base")
	broken := func(tag, damage string) {
		l.Helper()
		l.asRoot("cp -a data good; cd data; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r data; mv good data")
	}
	// pg_basebackup leaves a list of its files. Other programs do not.
	unlisted := func(tag, damage string) { l.Helper(); broken(tag, "rm backup_manifest; "+damage) }
	broken("stale", "touch -d '30 days ago' global/pg_control")
	broken("table-lost", "rm "+orders)
	broken("extra-file", "touch notes.txt")
	broken("list-cut-off", "truncate -s 5000 backup_manifest")
	broken("label-lost", "rm backup_label")
	broken("control-damaged", "printf XX | dd of=global/pg_control bs=1 seek=100 conv=notrunc 2>/dev/null")
	broken("control-emptied", ": > global/pg_control")
	unlisted("unlisted", "true")
	unlisted("unlisted-table-lost", "rm "+orders)
	unlisted("unlisted-closed-database-table-lost", "rm "+archive+"/"+filepath.Base(orders))
	unlisted("unlisted-closed-database-lost", "rm -r "+archive)
	unlisted("unlisted-table-cut-off", "truncate -s 819200 "+orders)
	unlisted("unlisted-table-emptied", ": > "+orders)
	unlisted("unlisted-table-damaged", "head -c 8192 /dev/urandom | dd of="+orders+" bs=8192 seek=20 conv=notrunc 2>/dev/null")
	unlisted("unlisted-table-zeroed-inside", "dd if=/dev/zero of="+orders+" bs=8192 seek=20 count=3 conv=notrunc 2>/dev/null")
	unlisted("unlisted-index-lost", "rm "+index)
	unlisted("unlisted-index-cut-off", "truncate -s 81920 "+index)
	unlisted("unlisted-long-text-cut-off", "truncate -s 8192 "+letters)
	unlisted("unlisted-table-without-index-cut-off", "truncate -s 8192 "+log)
	unlisted("unlisted-wal-cut-off", "truncate -s 100 pg_wal/0*[0-9A-F]")
	unlisted("unlisted-empty-folders-lost", "rmdir pg_notify pg_twophase")
	unlisted("unlisted-system-table-lost", "rm global/1260")
	unlisted("unlisted-system-index-lost", "rm global/1232")
	unlisted("unlisted-version-damaged", "echo x7 > PG_VERSION")
	l.asRoot("rm -r data")

	// A backup that ran for a while, without the last piece of WAL.
	db.exec(`mkdir /tmp/wal; chown postgres /tmp/wal; cat > /tmp/backup.sql <<END
SELECT pg_backup_start('e2e', true);
SELECT pg_switch_wal();
\! cp -a "$PGDATA" ` + l.live + `/data
INSERT INTO orders (note) SELECT 'late' FROM generate_series(1, 100);
CREATE TABLE fresh AS SELECT i FROM generate_series(1, 5000) i;
SELECT pg_switch_wal();
\t \a
\o ` + l.live + `/label
SELECT labelfile FROM pg_backup_stop(false);
\o
\! cd ` + l.live + `/data && rm -r pg_wal/* postmaster.pid && mv ../label backup_label && cp "$PGDATA"/pg_wal/0*[0-9A-F] pg_wal/
END
		psql --username=boss --dbname=shop --file=/tmp/backup.sql >/dev/null`)
	l.backup("by-hand")
	broken("by-hand-table-lost", "rm "+orders)
	broken("last-wal-lost", `start=$(sed -n 's/^START WAL.*file \(.*\))/\1/p' backup_label); mv pg_wal/$start .; rm pg_wal/0*; mv $start pg_wal/`)
	l.asRoot("rm -r data")

	l.sh("", "podman", "pause", db.name)
	volume := strings.TrimSpace(l.sh("", "podman", "inspect", "--format={{range .Mounts}}{{if .Name}}{{.Source}}{{end}}{{end}}", db.name))
	l.asRoot(`cp -a "$1" data`, volume)
	l.sh("", "podman", "unpause", db.name)
	l.backup("copy-while-running")
	l.asRoot("mv data ../earlier")
	db.sql("shop", "INSERT INTO orders (note) SELECT 'next day' FROM generate_series(1, 3000)")
	db.sql("shop", "ALTER SYSTEM SET autovacuum = off")
	db.sql("shop", "SELECT pg_reload_conf()")
	earlierWAL := db.sql("shop", "SELECT pg_walfile_name(pg_switch_wal())")
	l.stop(db.name)
	l.asRoot(`cp -a "$1" data`, volume)
	l.backup("copy-while-stopped")
	// A second copy into the same folder that broke off.
	for _, folder := range []string{"pg_xact", "base"} {
		broken("copy-while-stopped-older-"+folder, "rm -r "+folder+"; cp -a ../../earlier/"+folder+" .")
	}
	// The files after the last one hold earlier WAL too, until they are used again.
	noWAL := `last=; for f in pg_wal/0*; do
		if [ -z "$last" ] && [ "$f" \> pg_wal/` + earlierWAL + ` ]; then last=$f; else rm "$f"; fi; done; `
	broken("copy-while-stopped-no-earlier-wal", noWAL)
	broken("copy-while-stopped-no-earlier-wal-older-pg_xact", noWAL+"rm -r pg_xact; cp -a ../../earlier/pg_xact .")
	broken("copy-while-stopped-table-zeroed-inside", "dd if=/dev/zero of="+orders+" bs=8192 seek=20 count=3 conv=notrunc 2>/dev/null")
	// As a crash leaves them, while a table grows.
	broken("copy-while-stopped-unused-pages", "truncate -s +40960 "+orders)
	l.asRoot("rm -r data")

	run := func(name, tag string, want model.Status, vars map[string]string, says ...string) {
		l.Helper()
		l.drill(drill{name: name, tag: tag, recipe: "postgres-data", want: want, vars: shopVars(image, vars), says: says})
	}
	const recovers, whole = "PostgreSQL recovers on it", "No table or index is damaged"
	run("healthy", "healthy", model.Pass, nil, "finds enough data")
	run("healthy-with-an-extra-file", "extra-file", model.Pass, nil)
	run("healthy-unlisted", "unlisted", model.Pass, nil)
	run("healthy-by-hand", "by-hand", model.Pass, map[string]string{"min": "20300"})
	run("healthy-copy-while-stopped", "copy-while-stopped", model.Pass, nil)
	run("healthy-unused-pages", "copy-while-stopped-unused-pages", model.Pass, nil)
	run("healthy-snapshot", "copy-while-running", model.Pass, map[string]string{"snapshot": "yes"})
	run("by-hand-table-lost", "by-hand-table-lost", model.Fail, map[string]string{"min": "1"}, whole, "public.orders has lost its file")
	run("wal-left-out", "wal-left-out", model.Fail, nil, recovers, "WAL it needs is missing")
	run("last-wal-lost", "last-wal-lost", model.Fail, nil, recovers, "WAL it needs is missing")
	run("folder-left-out", "folder-left-out", model.Fail, nil, recovers, "base/", "missing")
	run("missing", "healthy", model.Fail, map[string]string{"data": "gone"}, "does not contain")
	run("stale", "stale", model.Fail, nil, "written shortly before", "30 days")
	run("table-lost", "table-lost", model.Fail, nil, recovers, orders)
	run("list-cut-off", "list-cut-off", model.Fail, nil, recovers, "backup_manifest is damaged")
	run("label-lost", "label-lost", model.Fail, nil, recovers, "backup_label is missing")
	run("control-damaged", "control-damaged", model.Fail, nil, recovers, "pg_control is damaged")
	run("control-emptied", "control-emptied", model.Fail, nil, "pg_control", "holds only empty files")
	run("unlisted-table-lost", "unlisted-table-lost", model.Fail, nil, whole, "public.orders")
	run("unlisted-table-cut-off", "unlisted-table-cut-off", model.Fail, map[string]string{"min": "1"}, whole, "public.orders has lost rows")
	run("unlisted-table-emptied", "unlisted-table-emptied", model.Fail, nil, whole, "public.orders has lost rows")
	run("unlisted-table-damaged", "unlisted-table-damaged", model.Fail, nil, whole, "public.orders")
	run("unlisted-table-zeroed-inside", "unlisted-table-zeroed-inside", model.Fail, map[string]string{"min": "1"}, whole, "public.orders has lost rows")
	run("copy-while-stopped-older-pg_xact", "copy-while-stopped-older-pg_xact", model.Fail, nil, recovers, "pg_xact is older than the rest")
	run("copy-while-stopped-no-earlier-wal", "copy-while-stopped-no-earlier-wal", model.Pass, nil)
	l.drill(drill{name: "copy-while-stopped-no-earlier-wal-older-pg_xact", recipe: "postgres-data", want: model.Error, also: model.Fail,
		vars: shopVars(image, map[string]string{"min": "1"}), says: []string{whole, "pg_xact has no result for the last transaction"}})
	run("copy-while-stopped-older-base", "copy-while-stopped-older-base", model.Fail, nil, whole, "public.orders is older than the rest")
	run("copy-while-stopped-table-zeroed-inside", "copy-while-stopped-table-zeroed-inside", model.Fail, map[string]string{"min": "1"}, whole, "public.orders has lost rows")
	run("unlisted-closed-database-table-lost", "unlisted-closed-database-table-lost", model.Fail, nil, whole, "public.orders")
	run("unlisted-closed-database-lost", "unlisted-closed-database-lost", model.Fail, nil, whole, "archive cannot be opened")
	run("unlisted-index-lost", "unlisted-index-lost", model.Fail, nil, whole, "public.orders_pkey")
	run("unlisted-index-cut-off", "unlisted-index-cut-off", model.Fail, nil, whole, "public.orders_pkey")
	run("unlisted-long-text-cut-off", "unlisted-long-text-cut-off", model.Fail, nil, whole, "public.letters")
	run("unlisted-table-without-index-cut-off", "unlisted-table-without-index-cut-off", model.Fail, nil, whole, "public.log is shorter")
	run("unlisted-wal-cut-off", "unlisted-wal-cut-off", model.Fail, nil, recovers, "WAL it needs is missing or damaged")
	run("unlisted-empty-folders-lost", "unlisted-empty-folders-lost", model.Fail, nil, recovers, "pg_notify is missing")
	run("unlisted-system-table-lost", "unlisted-system-table-lost", model.Fail, nil, recovers)
	run("unlisted-system-index-lost", "unlisted-system-index-lost", model.Fail, nil, whole, "a system table of the database")
	run("unlisted-version-damaged", "unlisted-version-damaged", model.Fail, nil, recovers, "PG_VERSION is damaged")
	run("no-rows", "no-rows", model.Fail, nil, "Your query", "it returned 0")
	run("copy-while-running", "copy-while-running", model.Error, nil, "copy of a running server")
	run("another-major-version", "healthy", model.Error, map[string]string{"image": "docker.io/library/postgres:18.7"}, "from PostgreSQL 17")
	run("preload-that-is-not-there", "healthy", model.Error, map[string]string{"preload": "gone"}, "even without the backup")
	run("another-database", "healthy", model.Error, map[string]string{"database": "gone"}, "no database gone", "shop")
	run("query-for-another-app", "healthy", model.Error, map[string]string{"query": "SELECT count(*) FROM no_such_table"}, "query does not work")
	run("query-returns-text", "healthy", model.Error, map[string]string{"query": "SELECT 'secret'"}, "one whole number")
}

// Recovery gives a lost or shortened file its length back where the WAL writes to it, and
// leaves empty pages in between. It also makes files and pages that came after the copy.
func TestPostgresDataHoles(t *testing.T) {
	testPostgresDataHoles(t, recipeDefault(t, "postgres-data", "image"))
}

func TestPostgresDataHoles14(t *testing.T) {
	testPostgresDataHoles(t, "docker.io/library/postgres:14.25")
}

func testPostgresDataHoles(t *testing.T, image string) {
	l := newLab(t)
	db := l.cluster("data", image)
	db.fill()
	db.sql("shop", `CREATE TABLE customers (id int PRIMARY KEY, name text);
		INSERT INTO customers SELECT i, 'name ' || i FROM generate_series(1, 5000) i;
		CREATE TABLE lines (line text);
		INSERT INTO lines SELECT md5(i::text) FROM generate_series(1, 5000) i;
		-- An index with borders beyond the end of the table.
		CREATE TABLE kinds (id int, kind int);
		CREATE INDEX ON kinds (kind);
		INSERT INTO kinds SELECT i, 1 FROM generate_series(1, 200000) i;
		DELETE FROM kinds WHERE id > 1000;`)
	db.sql("shop", "VACUUM kinds")
	db.sql("shop", "CHECKPOINT")
	volume := strings.TrimSpace(l.sh("", "podman", "inspect", "--format={{range .Mounts}}{{if .Name}}{{.Source}}{{end}}{{end}}", db.name))
	copied := func(folder string) {
		l.Helper()
		l.sh("", "podman", "pause", db.name)
		l.asRoot(`cp -a "$1" "$2"; rm -f "$2/postmaster.pid"`, volume, folder)
		l.sh("", "podman", "unpause", db.name)
	}
	customers, lines := db.file("'customers'"), db.file("'lines'")
	copied("data")
	db.sql("shop", "UPDATE customers SET name = 'new' WHERE id = 5000; INSERT INTO lines SELECT 'new' FROM generate_series(1, 300)")
	copied("later")
	// What a program copied at first, with the WAL of the whole time.
	l.asRoot("for d in pg_wal global/pg_control; do rm -r data/$d; mv later/$d data/$d; done; rm -r later")
	l.backup("healthy")
	broken := func(tag, damage string) {
		l.Helper()
		l.asRoot("cp -a data good; cd data; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r data; mv good data")
	}
	broken("table-lost", "rm "+customers)
	broken("table-cut-off", "truncate -s 16384 "+customers)
	broken("table-zeroed-inside", "dd if=/dev/zero of="+customers+" bs=8192 seek=3 count=2 conv=notrunc 2>/dev/null")
	broken("table-without-index-lost", "rm "+lines)
	broken("table-without-index-cut-off", "truncate -s 16384 "+lines)
	// Much is new since the copy.
	db.sql("shop", `CREATE TABLE fresh (id int PRIMARY KEY, name text); INSERT INTO fresh SELECT i, 'name ' || i FROM generate_series(1, 20000) i;
		CREATE TABLE fresh_lines (line text); INSERT INTO fresh_lines SELECT md5(i::text) FROM generate_series(1, 20000) i;
		INSERT INTO customers SELECT i, 'name ' || i FROM generate_series(5001, 20000) i`)
	db.exec(`for n in 1 2 3 4; do psql -qU boss shop -c "INSERT INTO lines SELECT md5(i::text) FROM generate_series(1, 20000) i" & done; wait`)
	db.sql("shop", "VACUUM FULL orders")
	copied("later")
	l.asRoot("for d in pg_wal global/pg_control; do rm -r data/$d; mv later/$d data/$d; done; rm -r later")
	l.backup("healthy-much-new")

	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "postgres-data", want: want, says: says, vars: shopVars(image, map[string]string{"snapshot": "yes"})})
	}
	run("healthy", model.Pass)
	run("healthy-much-new", model.Pass)
	run("table-lost", model.Fail, "No table or index is damaged", "public.customers has lost its file")
	run("table-cut-off", model.Fail, "No table or index is damaged", "public.customers has lost rows")
	run("table-zeroed-inside", model.Fail, "No table or index is damaged", "public.customers has lost rows")
	run("table-without-index-lost", model.Fail, "No table or index is damaged", "public.lines has lost its file")
	run("table-without-index-cut-off", model.Error, "public.lines has empty pages in it")
}

// Some servers write down every CREATE and DROP. Until version 17 that cannot be turned off
// by a setting. This one also has WAL files of another size than usual.
func TestPostgresDataEventTrigger(t *testing.T) {
	l := newLab(t)
	const image = "docker.io/library/postgres:16.16"
	db := l.cluster("data", image, "sh", "-ec", "export POSTGRES_INITDB_ARGS=--wal-segsize=4; exec docker-entrypoint.sh postgres")
	db.fill()
	db.sql("shop", `CREATE TABLE changes (what text);
		CREATE FUNCTION note_change() RETURNS event_trigger LANGUAGE plpgsql AS $$BEGIN INSERT INTO changes VALUES (tg_tag); END$$;
		CREATE EVENT TRIGGER "Note it" ON ddl_command_end EXECUTE FUNCTION note_change();
		CREATE EVENT TRIGGER always ON ddl_command_start EXECUTE FUNCTION note_change();
		ALTER EVENT TRIGGER always ENABLE ALWAYS;
		CREATE TABLE words (w text);
		INSERT INTO words SELECT 'word' || lpad(i::text, 6, '0') FROM generate_series(1, 20000) i;
		CREATE INDEX words_w ON words (w);`)
	words := db.file("'words_w'")
	db.base("data", "")
	l.stop(db.name)
	l.backup("healthy")
	// Without checksums only the order of the words tells.
	l.asRoot(`rm data/backup_manifest; at=$(grep -abo word005000 "$1" | head -n 1 | cut -d: -f1); printf x | dd of="$1" bs=1 seek="$at" conv=notrunc 2>/dev/null`, "data/"+words)
	l.backup("index-damaged")
	l.drill(drill{name: "healthy", recipe: "postgres-data", want: model.Pass, vars: shopVars(image, nil)})
	l.drill(drill{name: "index-damaged", tag: "index-damaged", recipe: "postgres-data", want: model.Fail, vars: shopVars(image, nil), says: []string{"public.words_w"}})
}

// The newest major version checks every page itself. The server also has a tablespace and
// a language that the image lacks.
func TestPostgresDataChecksums(t *testing.T) {
	l := newLab(t)
	const image = "docker.io/library/postgres:18.7"
	db := l.cluster("data", image)
	db.fill()
	db.exec("localedef -i de_DE -f UTF-8 de_DE.UTF-8; localedef -i de_DE -f ISO-8859-1 de_DE.ISO-8859-1; mkdir /ts; chown postgres /ts")
	l.sh("", "podman", "restart", "--time=60", db.name)
	l.wait("postgres starts again", func() error {
		_, err := l.try("", "podman", "exec", db.name, "pg_isready", "--host=127.0.0.1")
		return err
	})
	db.sql("boss", "CREATE DATABASE german LOCALE 'de_DE.UTF-8' TEMPLATE template0")
	db.sql("boss", "CREATE DATABASE old LOCALE 'de_DE.ISO-8859-1' ENCODING 'LATIN1' TEMPLATE template0")
	db.sql("old", "CREATE TABLE names AS SELECT chr(65 + i % 26) || chr(228 + i % 25) || i AS name FROM generate_series(1, 5000) i; CREATE INDEX ON names (name)")
	db.sql("boss", "CREATE TABLESPACE other LOCATION '/ts'")
	db.sql("shop", "CREATE TABLE elsewhere TABLESPACE other AS SELECT 1 AS id")
	orders := db.file("'orders'")
	db.base("data", "--tablespace-mapping=/ts="+l.live+"/other")
	l.stop(db.name)
	l.backup("tablespace-elsewhere")
	l.asRoot(`for t in data/pg_tblspc/*; do rm "$t"; mv other "$t"; done; rm data/backup_manifest`)
	l.backup("healthy")
	l.asRoot("printf X | dd of=data/" + orders + " bs=1 seek=50000 conv=notrunc 2>/dev/null")
	l.backup("one-byte-damaged")
	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "postgres-data", want: want, vars: shopVars(image, nil), says: says})
	}
	run("healthy", model.Pass)
	run("one-byte-damaged", model.Fail, "No table or index is damaged", orders+" is damaged")
	run("tablespace-elsewhere", model.Error, "is a link to a folder elsewhere")
}

// Alpine sorts text differently, so its indexes look damaged to Debian.
func TestPostgresDataAlpine(t *testing.T) {
	l := newLab(t)
	image := recipeDefault(t, "postgres-data", "image")
	db := l.cluster("data", image+"-alpine")
	db.fill()
	db.base("data", "")
	l.stop(db.name)
	l.backup("alpine")
	l.drill(drill{name: "healthy", tag: "alpine", recipe: "postgres-data", want: model.Pass, vars: shopVars(image+"-alpine", nil)})
	l.drill(drill{name: "another-c-library", tag: "alpine", recipe: "postgres-data", want: model.Error, vars: shopVars(image, nil),
		says: []string{"another version of the C library"}})
}

// docSource reads the example for a program from docs/sources.md, so that what is
// written there is what is tested.
func docSource(t *testing.T, program string) map[string]any {
	t.Helper()
	data, err := os.ReadFile("../docs/sources.md")
	if err != nil {
		t.Fatal(err)
	}
	_, text, found := strings.Cut(string(data), "**"+program+"**")
	_, text, open := strings.Cut(text, "```yaml\n")
	text, _, closed := strings.Cut(text, "```")
	var example struct{ Source map[string]any }
	if err := yaml.Unmarshal([]byte(text), &example); err != nil || !found || !open || !closed || example.Source == nil {
		t.Fatalf("no example for %s: %v", program, err)
	}
	return example.Source
}

// archiving runs the example for a program against its real repository. The program and
// jq run in the live server's container.
func (c *cluster) archiving(program, stopRepo string, backUp func(), damage map[string]string, vars map[string]string) {
	c.Helper()
	bin := filepath.Join(c.dir, "bin")
	c.must(os.Mkdir(bin, 0o755))
	for _, tool := range []string{"pgbackrest", "wal-g", "jq"} {
		// pgBackRest runs as an ordinary user, and as on a host that only has the repository.
		c.must(os.WriteFile(filepath.Join(bin, tool), []byte(`#!/bin/sh
case $PWD in `+c.dir+`/*) ;; *) cd /;; esac # the container has only that folder
user=root
if [ "`+tool+`" = pgbackrest ]; then
	user=drill
	[ "$PWD" = / ] || podman exec `+c.name+` chown -R drill "$PWD"
	d=$PWD
	while [ "$d" != / ] && [ "$d" != "`+c.dir+`" ]; do d=$(dirname "$d"); chmod a+x "$d"; done
fi
podman exec --interactive --user=$user --workdir="$PWD" --env=PGBACKREST_CONFIG=/etc/pgbackrest-drill.conf --env=WALG_FILE_PREFIX=/repo/walg --env=WALG_DOWNLOAD_FILE_RETRIES=0 --env=WALG_DOWNLOAD_CONCURRENCY=1 `+c.name+" "+tool+` "$@"
code=$?
case $* in *data*|*archive-get*|*wal-fetch*) podman exec `+c.name+` chown -R 0:0 "$PWD";; esac
exit $code
`), 0o755))
	}
	c.must(os.WriteFile(filepath.Join(c.dir, "env"), []byte("PATH="+bin+":"+os.Getenv("PATH")+"\n"), 0o600))
	source := docSource(c.T, program)
	source["env_file"] = filepath.Join(c.dir, "env")
	image := recipeDefault(c.T, "postgres-data", "image")
	run := func(name string, want model.Status, more map[string]string, says ...string) {
		c.Helper()
		all := shopVars(image, vars)
		maps.Copy(all, more)
		c.drill(drill{name: name, recipe: "postgres-data", want: want, source: source, vars: all, says: says})
	}
	run("no-backup-yet", model.Fail, nil, "found no backup")
	c.fill()
	c.sql("boss", "CREATE TABLESPACE other LOCATION '/ts'")
	c.sql("shop", "CREATE TABLE elsewhere TABLESPACE other AS SELECT 1 AS id")
	backUp()
	run("healthy", model.Pass, nil)
	// These rows are only in the archived WAL, spread over several segments.
	for range 3 {
		c.sql("shop", "INSERT INTO orders (note) SELECT 'late' FROM generate_series(1, 100)")
		segment := c.sql("shop", "SELECT pg_walfile_name(pg_switch_wal())")
		c.wait("WAL is archived", func() error {
			_, err := c.try("", "podman", "exec", c.name, "sh", "-ec", `[ "$(psql -U boss -Atc "SELECT last_archived_wal >= '`+segment+`' FROM pg_stat_archiver")" = t ]`)
			return err
		})
	}
	run("healthy-with-later-rows", model.Pass, map[string]string{"min": "20500"})
	run("later-rows-expected", model.Fail, map[string]string{"min": "20501"}, "it returned 20500")
	c.sql("boss", "ALTER SYSTEM SET archive_command = 'false'")
	c.sql("boss", "SELECT pg_reload_conf()")
	c.exec("cp -a /repo /good")
	restore := "rm -r /repo; cp -a /good /repo"
	c.exec(damage["wal"])
	run("wal-lost", model.Fail, nil, "WAL it needs is missing")
	c.exec(restore)
	c.exec(damage["file"])
	run("repository-damaged", model.Error, nil, "command did not work")
	c.exec(restore)
	c.exec(stopRepo)
	run("repository-gone", model.Error, nil, "did not work")
}

func TestPgBackRest(t *testing.T) {
	l := newLab(t)
	l.must(os.WriteFile(filepath.Join(l.dir, "pgbackrest.conf"), []byte(`[global]
repo1-path=/repo/br
start-fast=y
[main]
pg1-path=/var/lib/postgresql/data
pg1-user=boss
`), 0o644))
	db := l.cluster("pgbackrest", recipeDefault(t, "postgres-data", "image"), "sh", "-ec", `
		apt-get update -qq; apt-get install -qq --no-install-recommends pgbackrest jq
		mkdir -p /repo/br /ts; chown -R postgres /repo /ts; cp `+l.dir+`/pgbackrest.conf /etc/
		sed '/pg1-path/i pg1-host=live-db.example' /etc/pgbackrest.conf > /etc/pgbackrest-drill.conf
		useradd --groups=postgres drill
		exec docker-entrypoint.sh postgres -c archive_mode=on -c archive_timeout=3600 -c archive_command='pgbackrest --stanza=main archive-push %p'`)
	const br = "gosu postgres pgbackrest --stanza=main "
	db.exec("pgbackrest version; " + br + "stanza-create")
	db.archiving("pgBackRest", "rm -r /repo/br", func() {
		db.exec(br + "--type=full backup")
		db.sql("shop", "UPDATE letters SET id = 2")
		db.exec(br + "--type=incr backup")
	}, map[string]string{
		"wal":  `f=$(ls /repo/br/backup/main | grep I$); w=$(` + br + `info --output=json | jq -r '.[0].backup[-1].archive.stop'); rm /repo/br/archive/main/*/*/$w-*`,
		"file": `f=$(find /repo/br/backup/main/*F/pg_data/base -type f -size +50k | head -n 1); truncate -s 20000 "$f"`,
	}, nil)
}

func TestWALG(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("the pinned WAL-G is for amd64")
	}
	l := newLab(t)
	const (
		url = "https://github.com/wal-g/wal-g/releases/download/v3.0.10/wal-g-pg-24.04-amd64"
		sum = "481204eec9ca4418be345eea39da8dc6ff9cbcb16c7c259294b50477dc62f377"
	)
	res, err := http.Get(url)
	l.must(err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	l.must(err)
	if got := sha256.Sum256(data); hex.EncodeToString(got[:]) != sum {
		t.Fatalf("%s: %s, and not what was expected", url, res.Status)
	}
	l.must(os.WriteFile(filepath.Join(l.dir, "wal-g"), data, 0o755))
	db := l.cluster("walg", recipeDefault(t, "postgres-data", "image"), "sh", "-ec", `
		apt-get update -qq; apt-get install -qq --no-install-recommends ca-certificates jq
		mkdir -p /repo/walg /ts; chown -R postgres /repo /ts; cp `+l.dir+`/wal-g /usr/local/bin/
		export WALG_FILE_PREFIX=/repo/walg
		exec docker-entrypoint.sh postgres -c archive_mode=on -c archive_timeout=3600 -c archive_command='wal-g wal-push %p'`)
	db.archiving("WAL-G", "rm -r /repo/walg", func() {
		// The drill, which is root here, has made a folder by asking for backups.
		db.exec("chown -R postgres /repo; export WALG_FILE_PREFIX=/repo/walg PGHOST=/var/run/postgresql PGUSER=boss PGDATABASE=boss; gosu postgres wal-g backup-push /var/lib/postgresql/data")
	}, map[string]string{
		"wal":  `w=$(WALG_FILE_PREFIX=/repo/walg wal-g backup-list --json | jq -r '.[-1].wal_file_name'); rm /repo/walg/wal_005/$w.*`,
		"file": `f=$(find /repo/walg/basebackups_005 -name 'part_*' | head -n 1); truncate -s 100000 "$f"`,
	}, map[string]string{"data_age": ""})
}
