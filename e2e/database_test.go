//go:build e2e

package e2e

import (
	"maps"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Both databases get a shop with 20,000 orders. All dumps go into one snapshot, and
// each drill picks one of them.
type dumps struct {
	*lab
	recipe string
	image  string
	recent string // SQL condition: ordered in the last week
}

func (l *dumps) run(name string, want model.Status, file string, vars map[string]string, says ...string) {
	all := map[string]string{"image": l.image, "dump": "dumps/" + file, "database": "shop",
		"query": "SELECT count(*) FROM orders", "min": "20000"}
	maps.Copy(all, vars)
	l.drill(drill{name: name, tag: "dumps", recipe: l.recipe, want: want, vars: all, says: says})
}

// breakAndBackUp makes the broken dumps that need no database. Cut at the end of a
// line, a dump leaves nothing half-written for the database to trip over.
func (l *dumps) breakAndBackUp() {
	l.Helper()
	l.asRoot(`cd dumps
		head -c $(($(wc -c < good.sql) / 2)) good.sql > cut.sql
		head -n $(($(wc -l < good.sql) - 8)) good.sql > cut-at-line.sql
		gzip --keep good.sql
		head -c $(($(wc -c < good.sql.gz) / 2)) good.sql.gz > cut.sql.gz
		: > empty-file.sql
		echo 'dump: connection refused' > error-text.sql
		cp good.sql old.sql
		touch -d '30 days ago' old.sql
		mkdir dated
		cp good.sql dated/shop-1.sql
		touch -d '1 day ago' dated/shop-1.sql
		: > dated/shop-2.sql`)
	l.backup("dumps")
}

func (l *dumps) commonDrills() {
	week := map[string]string{"query": "SELECT count(*) FROM orders WHERE " + l.recent, "min": "1"}
	l.run("healthy", model.Pass, "good.sql", nil, "returned 20,000")
	l.run("healthy-gzip", model.Pass, "good.sql.gz", nil, "returned 20,000")
	l.run("healthy-recent-rows", model.Pass, "good.sql", week, "returned 20,000")
	l.run("missing", model.Fail, "gone.sql", nil, "does not contain")
	l.run("cut-off", model.Fail, "cut.sql", nil, "stops before its end")
	l.run("cut-off-at-line-end", model.Fail, "cut-at-line.sql", nil, "stops before its end")
	l.run("cut-off-gzip", model.Fail, "cut.sql.gz", nil, "damaged or cut off")
	l.run("empty-file", model.Fail, "empty-file.sql", nil, "is empty")
	l.run("newest-of-several-is-empty", model.Fail, "dated/shop-*.sql", nil, "shop-2.sql", "is empty")
	l.run("error-text-instead-of-dump", model.Fail, "error-text.sql", nil, "loads")
	l.run("empty-database", model.Fail, "empty-database.sql", nil, "has tables in it", "returned 0")
	l.run("tables-without-rows", model.Fail, "no-rows.sql", nil, "Your query", "returned 0; at least 20,000")
	l.run("dump-job-stopped", model.Fail, "old.sql", nil, "shortly before the backup", "30 days")
	l.run("old-rows-in-a-new-dump", model.Fail, "old-rows.sql", week, "Your query", "returned 0")
	// The dump switches to its own database, shop, so the one that is asked stays empty.
	l.run("loads-into-another-database", model.Error, "creates-shop.sql", map[string]string{"database": "app"}, `filled the database "shop"`)
	l.run("query-for-another-app", model.Error, "good.sql", map[string]string{"query": "SELECT count(*) FROM no_such_table"}, "does not have")
	l.drill(drill{name: "unreachable-repository", recipe: l.recipe, want: model.Error, repo: l.dir + "/not-mounted",
		says: []string{"no restic repository"}, vars: map[string]string{"dump": "x", "query": "SELECT 1"}})
}

func TestPostgres(t *testing.T) {
	l := &dumps{lab: newLab(t), recipe: "postgres", image: recipeDefault(t, "postgres", "image"),
		recent: "created_at > now() - interval '7 days'"}
	db := l.start("postgres", "--env=POSTGRES_PASSWORD="+fakePassword, l.image)
	l.wait("postgres starts", func() error {
		_, err := l.try("", "podman", "exec", db, "pg_isready", "--host=127.0.0.1")
		return err
	})
	sql := func(database, text string) {
		l.Helper()
		l.sh(text, "podman", "exec", "--interactive", db, "psql", "--quiet", "--set=ON_ERROR_STOP=1", "--username=postgres", "--dbname="+database)
	}
	dump := func(file, command string) {
		l.Helper()
		l.sh("", "sh", "-ec", `podman exec "$1" sh -ec "$2" > "$3"`, "sh", db, command, "dumps/"+file)
	}
	l.sh("", "mkdir", "dumps")
	// The drill's server will not have this owner.
	sql("postgres", "CREATE ROLE shopkeeper LOGIN")
	sql("postgres", "CREATE DATABASE shop OWNER shopkeeper")
	sql("postgres", "CREATE DATABASE nothing")
	sql("shop", `SET ROLE shopkeeper;
		CREATE TABLE orders (id serial PRIMARY KEY, note text NOT NULL, created_at timestamptz NOT NULL DEFAULT now());`)
	dump("no-rows.sql", "pg_dump -U postgres shop")
	sql("shop", "INSERT INTO orders (note) SELECT md5(i::text) FROM generate_series(1, 20000) i")
	dump("good.sql", "pg_dump -U postgres shop")
	dump("good.custom", "pg_dump -U postgres -Fc shop")
	dump("good.tar", "pg_dump -U postgres -Ft shop")
	dump("creates-shop.sql", "pg_dump -U postgres --create shop")
	// For such a view, pg_dump --clean first makes one without rows, of types that are gone.
	sql("shop", `CREATE SCHEMA office; CREATE TYPE office.state AS ENUM ('open'); CREATE TABLE office.visits (id int PRIMARY KEY, name text, state office.state);
		CREATE VIEW office.per_visit AS SELECT v.id, v.name, count(o.id), v.state FROM office.visits v LEFT JOIN orders o ON o.id = v.id GROUP BY v.id;
		CREATE FUNCTION same(text, text) RETURNS boolean LANGUAGE sql AS 'SELECT $1 = $2'; CREATE OPERATOR === (LEFTARG = text, RIGHTARG = text, FUNCTION = same)`)
	dump("clean.sql", "pg_dump -U postgres --clean shop")
	// The drill's server does not have this language, by which only one column is sorted.
	l.sh("", "podman", "exec", db, "sh", "-ec", "for l in de_DE fr_FR it_IT; do localedef --no-archive -i $l -f UTF-8 $l.utf8; done")
	sql("postgres", "CREATE DATABASE german")
	sql("german", `SELECT pg_import_system_collations('pg_catalog'); CREATE TABLE a (b text COLLATE "de_DE.utf8"); INSERT INTO a VALUES ('Straße');
		CREATE INDEX ON a (b COLLATE "fr_FR"); CREATE VIEW sorted AS SELECT b FROM a ORDER BY b COLLATE "it_IT.utf8"`)
	dump("german.sql", "pg_dump -U postgres --create german")
	dump("german.custom", "pg_dump -U postgres -Fc german")
	sql("postgres", "DROP DATABASE german")
	dump("clean-if-exists.sql", "pg_dump -U postgres --clean --if-exists shop")
	dump("all.sql", "pg_dumpall -U postgres")
	// The drill's server has neither this folder nor this language.
	l.sh("", "podman", "exec", db, "sh", "-ec", "mkdir /fast; chown postgres /fast; localedef --no-archive -i en_GB -f UTF-8 en_GB.UTF-8")
	sql("postgres", "CREATE TABLESPACE fast LOCATION '/fast'")
	sql("postgres", "CREATE DATABASE abroad TEMPLATE template0 LOCALE 'en_GB.UTF-8' TABLESPACE fast")
	sql("abroad", "CREATE TABLE a (b int); INSERT INTO a VALUES (1)")
	dump("all-abroad.sql", "pg_dumpall -U postgres")
	dump("creates-abroad.sql", "pg_dump -U postgres --create abroad")
	dump("empty-database.sql", "pg_dump -U postgres nothing")
	sql("shop", "UPDATE orders SET created_at = now() - interval '60 days'")
	dump("old-rows.sql", "pg_dump -U postgres shop")
	l.stop(db)
	// connects-elsewhere.sql loads the shop, then goes on to a database that is not there.
	l.asRoot(`cd dumps
		head -c $(($(wc -c < good.custom) - 1000)) good.custom > cut.custom
		head -n $(($(wc -l < all.sql) - 5)) all.sql > cut-all.sql
		{ grep -v '^.unrestrict' good.sql; echo '\connect no_such_database'; echo 'CREATE TABLE lost (id int);'
		  echo '--'; echo '-- PostgreSQL database dump complete'; } > connects-elsewhere.sql`)
	l.breakAndBackUp()

	l.commonDrills()
	l.run("healthy-custom-format", model.Pass, "good.custom", nil, "returned 20,000")
	l.run("healthy-clean", model.Pass, "clean.sql", nil, "returned 20,000")
	l.run("healthy-clean-if-exists", model.Pass, "clean-if-exists.sql", nil, "returned 20,000")
	german := map[string]string{"database": "german", "query": "SELECT count(*) FROM a", "min": "1"}
	l.run("healthy-language-of-a-column", model.Pass, "german.sql", german, "returned 1")
	l.run("healthy-language-of-a-column-custom", model.Pass, "german.custom", german, "returned 1")
	l.run("healthy-pg_dumpall", model.Pass, "all.sql", nil, "returned 20,000")
	l.run("healthy-created-in-a-tablespace", model.Pass, "creates-abroad.sql", map[string]string{"database": "abroad", "query": "SELECT count(*) FROM a", "min": "1"}, "returned 1")
	l.run("healthy-tablespace-and-language", model.Pass, "all-abroad.sql", nil, "returned 20,000")
	l.run("cut-off-custom-format", model.Fail, "cut.custom", nil, "loads")
	l.run("cut-off-pg_dumpall", model.Fail, "cut-all.sql", nil, "stops before its end")
	l.run("wrong-database-name-inside", model.Fail, "connects-elsewhere.sql", nil, "loads")
	l.run("tar-format-is-not-supported", model.Error, "good.tar", nil, "tar")
}

func TestMySQL(t *testing.T) { testMySQL(t, recipeDefault(t, "mysql", "image")) }

func TestMariaDB(t *testing.T) { testMySQL(t, "docker.io/library/mariadb:11.8.10") }

func testMySQL(t *testing.T, image string) {
	l := &dumps{lab: newLab(t), recipe: "mysql", image: image, recent: "created_at > now() - INTERVAL 7 DAY"}
	db := l.start("mysql", "--env=MYSQL_ROOT_PASSWORD="+fakePassword, image)
	const prepare = `export MYSQL_PWD=` + fakePassword + `
		c=mariadb d=mariadb-dump; command -v $c >/dev/null || { c=mysql d=mysqldump; }
		`
	try := func(text string) error {
		_, err := l.try(text, "podman", "exec", "--interactive", db, "sh", "-ec", prepare+`$c --host=127.0.0.1 --user=root`)
		return err
	}
	l.wait("mysql starts", func() error { return try("SELECT 1") })
	dump := func(file, args string) {
		l.Helper()
		l.sh("", "sh", "-ec", `podman exec "$1" sh -ec "$2" > "$3"`, "sh", db, prepare+"$d --user=root "+args, "dumps/"+file)
	}
	l.sh("", "mkdir", "dumps")
	l.must(try(`CREATE DATABASE nothing; CREATE DATABASE shop; USE shop;
		CREATE TABLE orders (id int AUTO_INCREMENT PRIMARY KEY, note varchar(64) NOT NULL, created_at timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP);
		CREATE TABLE digits (d int); INSERT INTO digits VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9);`))
	dump("no-rows.sql", "shop")
	l.must(try("USE shop; SET GLOBAL event_scheduler = OFF; CREATE EVENT tidy ON SCHEDULE EVERY 1 SECOND DO DELETE FROM orders LIMIT 100"))
	l.must(try(`USE shop; INSERT INTO orders (note) SELECT md5(rand()) FROM digits a, digits b, digits c, digits d, digits e WHERE e.d < 2;`))
	l.must(try("SET GLOBAL log_bin_trust_function_creators = 1; USE shop; CREATE FUNCTION many() RETURNS int RETURN (SELECT count(*) FROM orders)"))
	dump("good.sql", "--routines --triggers --events shop")
	dump("creates-shop.sql", "--databases shop")
	// A view of a view does not load without the user who made it, and the drill's server has no such user.
	l.must(try("CREATE USER clerk; GRANT ALL ON shop.* TO clerk; USE shop; CREATE DEFINER=clerk VIEW notes AS SELECT note FROM orders; CREATE DEFINER=clerk VIEW amount AS SELECT count(*) AS n FROM notes"))
	dump("views.sql", "shop")
	l.must(try("USE shop; DROP VIEW amount, notes; DROP USER clerk"))
	// MySQL 8 protects an account that has defined something.
	l.must(try("USE shop; CREATE DEFINER=root@localhost TRIGGER stamp BEFORE INSERT ON orders FOR EACH ROW SET NEW.note = trim(NEW.note)"))
	dump("all.sql", "--all-databases --events")
	dump("all-with-users.sql", "--all-databases --flush-privileges")
	l.must(try("CREATE USER keeper IDENTIFIED BY '" + fakePassword + "'; GRANT ALL PRIVILEGES ON *.* TO keeper WITH GRANT OPTION; ALTER USER root@localhost ACCOUNT LOCK; ALTER USER root@'%' ACCOUNT LOCK"))
	dump("root-locked.sql", `--user=keeper --all-databases; $c --user=keeper -e "ALTER USER root@localhost ACCOUNT UNLOCK; ALTER USER root@'%' ACCOUNT UNLOCK"`)
	dump("empty-database.sql", "nothing")
	l.must(try("UPDATE shop.orders SET created_at = now() - INTERVAL 60 DAY"))
	dump("old-rows.sql", "shop")
	l.stop(db)
	l.asRoot(`cd dumps
		{ cat good.sql; echo 'USE no_such_database;'; echo 'CREATE TABLE lost (id int);'
		  echo '-- Dump completed'; } > connects-elsewhere.sql`)
	l.breakAndBackUp()

	l.commonDrills()
	l.run("healthy-creates-its-own-database", model.Pass, "creates-shop.sql", nil, "returned 20,000")
	l.run("healthy-views-of-another-user", model.Pass, "views.sql", map[string]string{"query": "SELECT n FROM amount"}, "returned 20,000")
	l.run("healthy-all-databases", model.Pass, "all.sql", nil, "returned 20,000")
	l.run("healthy-root-is-locked", model.Pass, "root-locked.sql", nil, "returned 20,000")
	l.run("healthy-all-databases-and-users", model.Pass, "all-with-users.sql", nil, "returned 20,000")
	l.run("wrong-database-name-inside", model.Error, "connects-elsewhere.sql", nil, "needs the database \"no_such_database\"")
}

// Images for extensions make some of what is in the dump themselves, or load it in a way
// of their own.
func TestPostgresExtensions(t *testing.T) {
	for _, tc := range []struct{ name, image, tables string }{
		{"postgis", "docker.io/postgis/postgis:17-3.5", `CREATE TABLE orders (id int, place geometry(Point, 4326));
			INSERT INTO orders SELECT i, ST_SetSRID(ST_MakePoint(i % 180, i % 90), 4326) FROM generate_series(1, 5000) i;`},
		{"timescaledb", "docker.io/timescale/timescaledb:2.32.3-pg17", `CREATE EXTENSION IF NOT EXISTS timescaledb;
			CREATE TABLE orders (at timestamptz NOT NULL, kind int, price float); SELECT create_hypertable('orders', 'at');
			INSERT INTO orders SELECT now() - i * interval '5 min', i % 5, i FROM generate_series(1, 5000) i;
			CREATE MATERIALIZED VIEW daily WITH (timescaledb.continuous) AS SELECT time_bucket('1 day', at) AS day, kind, avg(price) FROM orders GROUP BY 1, 2;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			db := l.start(tc.name, "--env=POSTGRES_PASSWORD="+fakePassword, "--env=POSTGRES_DB=shop", tc.image)
			l.wait("postgres starts", func() error {
				_, err := l.try("", "podman", "exec", db, "pg_isready", "--host=127.0.0.1")
				return err
			})
			l.sh(tc.tables, "podman", "exec", "--interactive", db, "psql", "--quiet", "--username=postgres", "--dbname=shop")
			l.sh("", "mkdir", "dumps")
			for file, command := range map[string]string{"plain": "pg_dump -U postgres shop", "custom": "pg_dump -U postgres -Fc shop", "all": "pg_dumpall -U postgres",
				"clean": "pg_dump -U postgres --clean shop", "all-clean": "pg_dumpall -U postgres --clean --if-exists"} {
				l.sh("", "sh", "-ec", `podman exec "$1" sh -ec "$2" > "$3"`, "sh", db, command, "dumps/"+file)
			}
			l.asRoot(`cd dumps; t=$(printf '\t'); grep -v "^4999$t\|${t}4999\$" plain > row-lost; head -n $(($(wc -l < plain) / 2)) plain > cut`)
			l.backup("dumps")
			run := func(name, file string, want model.Status, says ...string) {
				l.drill(drill{name: name, tag: "dumps", recipe: "postgres", want: want, says: says, vars: map[string]string{
					"image": tc.image, "dump": "dumps/" + file, "database": "shop", "query": "SELECT count(*) FROM orders", "min": "5000"}})
			}
			run("healthy", "plain", model.Pass, "returned 5,000")
			run("healthy-custom", "custom", model.Pass, "returned 5,000")
			run("healthy-pg_dumpall", "all", model.Pass, "returned 5,000")
			run("healthy-clean", "clean", model.Pass, "returned 5,000")
			run("healthy-pg_dumpall-clean", "all-clean", model.Pass, "returned 5,000")
			run("one-row-lost", "row-lost", model.Fail, "returned 4,999")
			run("cut-off", "cut", model.Fail, "stops before its end")
		})
	}
}
