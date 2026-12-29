package drill

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/check"
	"github.com/kinryulabs/undisaster/internal/dated"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

const dumpInContainer = "/tmp/undisaster.dump"

// Values reach these scripts as positional arguments, so they are never parsed as shell.
// Errors go to stdout, where Exec returns all of them and not just the tail. The last
// line is always the client's own exit status. Messages are forced into English,
// because they are read below.
const (
	report = `; code=$?; echo`
	done   = `
printf '\nexit=%s\n' "$code"`
	// Which databases hold tables, if the one meant to does not.
	pgElsewhere = `
case "$PGOPTIONS" in *timescaledb*) psql -X -q -U "$1" -d "$2" -c 'SELECT timescaledb_post_restore()';; esac >/dev/null 2>&1
tables() { psql -X -tAq -U "$1" -d "$2" -c "SELECT count(*) FROM pg_catalog.pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema')" 2>/dev/null; }
if [ "$(tables "$1" "$2")" = 0 ]; then
	psql -X -tAq -U "$1" -d "$2" -c "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate AND datname <> current_database()" 2>/dev/null |
	while read -r db; do case "$(tables "$1" "$db")" in 0|'') ;; *) echo "elsewhere=$db";; esac; done
fi`
	mysqlElsewhere = `
$c --user="$1" -N "$2" -e "SELECT DISTINCT CONCAT('elsewhere=', table_schema) FROM information_schema.tables WHERE table_schema NOT IN ('mysql','sys','information_schema','performance_schema') AND NOT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE())" 2>/dev/null
$c --user="$1" -N -e "SELECT CONCAT('server=', VERSION()); SELECT CONCAT('has=', schema_name) FROM information_schema.schemata" 2>/dev/null`
	// Only a superuser may choose the language of messages.
	postgresEnv = `export LC_ALL=C
[ "$(psql -X -tAq -U "$1" -d "$2" -c 'show is_superuser' 2>/dev/null)" != on ] || export PGOPTIONS='-c lc_messages=C'
# TimescaleDB refuses parts of its own dumps unless told that this is one.
case "$(psql -X -tAq -U "$1" -d "$2" -c 'show shared_preload_libraries' 2>/dev/null)" in *timescaledb*) export PGOPTIONS="$PGOPTIONS -c timescaledb.restoring=on";; esac
# This copy is deleted in a moment, so nothing in it has to survive a power cut.
psql -X -q -U "$1" -d "$2" >/dev/null 2>&1 <<'END' || true
ALTER SYSTEM SET fsync = off;
ALTER SYSTEM SET synchronous_commit = off;
ALTER SYSTEM SET full_page_writes = off;
-- The extension pgvecto.rs, in older images for Immich, does not survive this.
SELECT pg_reload_conf() WHERE current_setting('shared_preload_libraries') NOT LIKE '%vectors%';
END
# What a dump of whole databases expects on the server: folders of tablespaces, and languages.
if head -n 200 ` + dumpInContainer + ` | grep -aq 'database cluster dump\|^CREATE DATABASE'; then
	grep -a '^CREATE TABLESPACE ' ` + dumpInContainer + ` | sed -n "s/.* LOCATION '\(\/[^']*\)';\$/\1/p" | while read -r d; do
		[ -e "$d" ] || { mkdir -p "$d" && chown postgres "$d"; }
	done
	grep -a '^CREATE DATABASE ' ` + dumpInContainer + ` | grep -o "[A-Z_]* = '[a-z][a-z]*_[A-Z][A-Z]\.[Uu][Tt][Ff]-*8'" | cut -d "'" -f 2 | sort -u | while read -r l; do
		localedef --no-archive -i "${l%.*}" -f UTF-8 "$l"
	done
fi >/dev/null 2>&1
# Single columns, indexes and views can be sorted in the way of another language than their database.
languages=; ! command -v localedef >/dev/null || languages=$({ if head -c 5 ` + dumpInContainer + ` | grep -aq PGDMP; then pg_restore -s -f /dev/stdout ` + dumpInContainer + `; else cat ` + dumpInContainer + `; fi; } |
	grep -aoE "COLLATE (pg_catalog\.)?\"[a-z]{2,3}_[A-Z]{2}(\.[Uu][Tt][Ff]-?8)?\"|^CREATE COLLATION .*locale = '[a-z]{2,3}_[A-Z]{2}\.[Uu][Tt][Ff]-?8'" | sed "s/.$//; s/.*[\"']//" | sort -u | head -n 50) 2>/dev/null
if [ -n "$languages" ]; then
	for l in $languages; do case $l in *.*) ;; *) l=$l.utf8;; esac; localedef --no-archive -i "${l%.*}" -f UTF-8 "$l"; done
	# Databases that the dump makes are copies of the templates.
	psql -X -q -U "$1" -d "$2" -c "ALTER DATABASE template0 ALLOW_CONNECTIONS true"
	for db in "$2" template0 template1; do psql -X -q -U "$1" -d "$db" -c "SELECT pg_import_system_collations('pg_catalog')"; done
	psql -X -q -U "$1" -d "$2" -c "ALTER DATABASE template0 ALLOW_CONNECTIONS false"
fi >/dev/null 2>&1
printf 'server='; psql -X -tAq -U "$1" -d "$2" -c 'show server_version' 2>/dev/null; echo
`
	psqlLoad  = postgresEnv + `psql -X -q -U "$1" -d "$2" -f ` + dumpInContainer + ` 2>&1 >/dev/null` + report + pgElsewhere + done
	pgRestore = postgresEnv + `pg_restore -l ` + dumpInContainer + ` 2>/dev/null | grep -i 'dumped from database version\|archive created at'
pg_restore --no-owner --no-acl -U "$1" -d "$2" ` + dumpInContainer + ` 2>&1 >/dev/null` + report + pgElsewhere + done
	mysqlLoad = `read -r MYSQL_PWD; export MYSQL_PWD LC_ALL=C
c=mariadb; command -v $c >/dev/null 2>&1 || c=mysql
# Rows of many megabytes load on the live server, and have to here. Events, such
# as one that deletes old rows, must not run here. Functions and wide tables that the live
# server took have to be taken here too. The others save time: this copy is
# deleted in a moment, so nothing in it has to survive a power cut.
for q in 'SET GLOBAL max_allowed_packet=1073741824' 'SET GLOBAL innodb_flush_log_at_trx_commit=0' \
	'SET GLOBAL sync_binlog=0' 'SET GLOBAL event_scheduler=OFF' 'SET GLOBAL log_bin_trust_function_creators=1' \
	'SET GLOBAL innodb_strict_mode=OFF' 'SET GLOBAL restrict_fk_on_non_standard_key=OFF' 'ALTER INSTANCE DISABLE INNODB REDO_LOG'; do
	$c --user="$1" -e "$q" >/dev/null 2>&1
done
# Views, triggers and functions belong to a user of the live server. Some do not load, and
# others do not work, if there is no such user. Only names that need no care are taken.
q=$(printf '\140')
grep -aoE "DEFINER=$q[^$q\\\\]{1,80}$q@$q[^$q\\\\]{1,255}$q" ` + dumpInContainer + ` | cut -c 9- | grep -v "^$q\(mysql\|mariadb\)\." | sort -u | head -n 200 | while read -r u; do
	printf '%s\n' "CREATE USER IF NOT EXISTS $u;" "GRANT ALL PRIVILEGES ON *.* TO $u;"
done | $c --user="$1" --force >/dev/null 2>&1
# A dump of all databases brings the live server's users and passwords, and can make them
# count. A session from before that gives this drill its own login back.
trap '' PIPE # that session can end early, as when the login is wrong
if [ "$1" = root ] && mkfifo /tmp/undisaster.sql; then
	$c --user=root --force -n -N < /tmp/undisaster.sql >> /tmp/undisaster.out 2>/dev/null &
	helper=$!
	exec 3> /tmp/undisaster.sql
	# Sends a question to that session, and waits for its answer.
	ask() {
		: > /tmp/undisaster.out
		printf '%s\n' "$1" "SELECT 'answered';" >&3
		i=0; while ! grep -q answered /tmp/undisaster.out && kill -0 $helper 2>/dev/null && [ $i -lt 100 ]; do sleep 0.1; i=$((i + 1)); done
	}
	ask 'SELECT 1;'
fi
$c --max-allowed-packet=1G --user="$1" "$2" < ` + dumpInContainer + ` 2>&1 >/dev/null 3>&-; code=$?
if [ -p /tmp/undisaster.sql ]; then
	quoted() { printf %s "$1" | sed "s/[\\\\']/\\\\&/g"; }
	# Not dropped and made anew: MySQL 8 refuses that when the user has defined a view or
	# trigger. Each server knows some of these, and the last that works counts. The live
	# server can know the user at more hosts, and the closest one to the app is used.
	login() {
		user=$(quoted "$1") pw=$(quoted "$2")
		ask "SELECT CONCAT('at=', host) FROM mysql.user WHERE user = '$user';"
		for at in localhost % $(sed -n 's/^at=\([][A-Za-z0-9.:%_/-]*\)$/\1/p' /tmp/undisaster.out); do
			printf '%s\n' "CREATE USER IF NOT EXISTS '$user'@'$at' IDENTIFIED BY '$pw';" \
				"ALTER USER '$user'@'$at' IDENTIFIED WITH mysql_native_password BY '$pw';" \
				"ALTER USER '$user'@'$at' IDENTIFIED WITH caching_sha2_password BY '$pw';" \
				"ALTER USER '$user'@'$at' IDENTIFIED BY '$pw';" \
				"ALTER USER '$user'@'$at' REQUIRE NONE;" \
				"ALTER USER '$user'@'$at' WITH MAX_QUERIES_PER_HOUR 0 MAX_UPDATES_PER_HOUR 0 MAX_CONNECTIONS_PER_HOUR 0 MAX_USER_CONNECTIONS 0;" \
				"ALTER USER '$user'@'$at' PASSWORD EXPIRE NEVER;" \
				"ALTER USER '$user'@'$at' ACCOUNT UNLOCK;" \
				"GRANT ALL PRIVILEGES ON $3.* TO '$user'@'$at' WITH GRANT OPTION;"
		done >&3
	}
	{
		echo 'SET sql_log_bin = 0; FLUSH PRIVILEGES;' >&3
		login root "$MYSQL_PWD" '*'
		# The user that the image made for the app, if the recipe asks for one.
		app=${MARIADB_USER:-$MYSQL_USER} db=${MARIADB_DATABASE:-$MYSQL_DATABASE}
		[ -z "$app" ] || [ "$app" = root ] || [ -z "$db" ] || login "$app" "${MARIADB_PASSWORD:-$MYSQL_PASSWORD}" "$(printf '\140%s\140' "$db")"
	} 2>/dev/null
	exec 3>&-
	wait
	rm -f /tmp/undisaster.sql /tmp/undisaster.out
fi
echo` + mysqlElsewhere + done
)

func (r *Runner) load(ctx context.Context, svc model.Service, id string, p plan, snapshot time.Time) error {
	const claim = "The database dump loads"
	l := svc.Load
	if err := r.Engine.CopyIn(ctx, id, p.file, dumpInContainer); err != nil {
		r.logf("--- %v ---", err)
		return unproven(claim, "Could not copy the dump into the container. Run with --verbose to see why.")
	}
	defer os.Remove(p.file)

	script, stdin := psqlLoad, []byte(nil)
	switch {
	case l.Engine == "mysql":
		script, stdin = mysqlLoad, []byte(l.Password+"\n")
	case p.custom:
		script = pgRestore
	}
	out, err := r.Engine.Exec(ctx, id, []string{"sh", "-c", script, "sh", l.User, l.Database}, stdin)
	if err != nil {
		r.logf("--- database client: %v ---", err)
		return unproven(claim, "The database client could not be run in %s. Run with --verbose to see why.", svc.Name)
	}
	err = judgeLoad(out, p.version, func(lines map[int]bool) (map[int]bool, error) { return dropLines(ctx, p.file, lines) })
	if err != nil {
		r.logf("--- database client ---\n%s\n---", out)
		return err
	}
	if m := archiveMade.FindStringSubmatch(out); m != nil {
		p.made, _ = time.Parse("2006-01-02 15:04:05", m[1])
	}
	if limit := l.Newest.D(); limit > 0 && !p.made.IsZero() {
		// The time has no zone, or one that cannot be trusted; none is further off than this.
		if age := snapshot.Sub(p.made) - 14*time.Hour; age > limit {
			return failed("The dump is recent", "The dump says that it was made on %s, long before the backup; the limit is %s. Its file date is newer, so an old dump may be copied again and again.",
				p.made.Format("2 Jan 2006"), human(limit))
		}
	}
	if limit := l.Newest.D(); limit > 0 && !p.named.IsZero() {
		if snapshot.Sub(dated.Latest(p.named)) > limit {
			return unproven("The dump is recent", "The newest dump has the date %s in its name, long before the backup; the limit is %s. Its file date is newer, so old dumps may be copied again and again. If the date means something else, name the dump without *.",
				p.named.Format("2 Jan 2006"), human(limit))
		}
	}
	if m := elsewhere.FindStringSubmatch(out); m != nil {
		return unproven("The dump fills the database that is asked", "The dump filled the database %q and left %q empty. If that is the one you mean, set database to it.", m[1], l.Database)
	}
	if p.unmarked {
		return unproven("The database dump is complete", "The dump loads, but does not say where it ends, so data may be missing from it without a trace. Leave --compact and --skip-comments out of the dump command. Only dumps made by pg_dump, mysqldump and mariadb-dump can be judged.")
	}
	return nil
}

var (
	archiveMade = regexp.MustCompile(`(?i)archive created at (\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)`)
	elsewhere   = regexp.MustCompile(`(?m)^elsewhere=(.+)$`)
	mysqlMade   = regexp.MustCompile(`(?m)^-- Dump completed on (\d{4}-\d\d-\d\d)`)
	psqlLine    = regexp.MustCompile(`^psql:[^:]*:(\d+): ERROR: +(?:.* does not exist(?:: .*| for access method ".*")?|cannot drop .* because other objects depend on it|cannot drop a template database)$`)
	// A dump made with --clean first drops what is not there yet in the drill's empty database.
	// In place of some views it puts one without rows, and makes the real one later.
	dropping = regexp.MustCompile(`^(?:DROP |SELECT pg_catalog\.lo_unlink\(|ALTER (?:TABLE|DOMAIN) .* DROP (?:CONSTRAINT|IDENTITY) |ALTER TABLE .* ALTER COLUMN .* DROP DEFAULT;|    NULL::.+ AS .+;\s*$)`)
)

// dropLines picks from the numbered lines of a dump those that only remove something.
func dropLines(ctx context.Context, file string, wanted map[int]bool) (map[int]bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	found := map[int]bool{}
	rd := bufio.NewReaderSize(ctxReader{ctx, f}, 1<<16)
	for n, left := 1, len(wanted); left > 0; n++ {
		line, err := rd.ReadSlice('\n')
		if wanted[n] {
			left--
			found[n] = dropping.Match(line)
		}
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = rd.ReadSlice('\n')
		}
		if err != nil {
			break
		}
	}
	return found, ctx.Err()
}

var (
	errorLine = regexp.MustCompile(`(?:^|: )(?:error|ERROR|FATAL|PANIC|fatal):|^ERROR \d+`)
	// The client never got to load anything, or lost the server.
	noServer = regexp.MustCompile(`(?:FATAL|PANIC):|connection to server|server closed the connection|^ERROR (?:1044|1045|2002|2003|2005)\b|^ERROR 1049 \(\w+\):`)
	tooBig   = regexp.MustCompile(`^ERROR (?:1153|2006|2013|2020)\b`)
	tooNew   = regexp.MustCompile(`unsupported version \(.*\) in file header`)
	// The dump needs something that this server was not built with.
	noExtension = regexp.MustCompile(`(?:extension "([\w-]+)" is not available|could not open extension control file ".*/([\w-]+)\.control"|could not access file "(?:\$libdir/)?([\w./-]+)")`)
	// Something of an extension that the dump does not create, as with pg_dump --schema=public.
	lostExtension = regexp.MustCompile(`ERROR:\s+(?:operator class "(?:\w+\.)?((?:gin|gist)_\w+_ops|vector_\w+_ops)" does not exist|type "(?:\w+\.)?(citext|hstore|ltree|vector|geometry|geography)" does not exist)`)
	// A sort order of the operating system.
	noLocale = regexp.MustCompile(`could not create locale "([^"]+)"|collation "(?:pg_catalog\.([^"]+)|((?:C\.|[a-z]{2,3}_[A-Z]{2}[.@]?)[\w.@-]*))" for encoding "[^"]*" does not exist`)
	// The dump refers to a database that is not in it.
	elseWant = regexp.MustCompile(`^ERROR (?:1049 .*Unknown database '([^']+)'|1146 .*Table '([^'.]+)\..*' doesn't exist)`)
	// Encryption, whose key is not in a dump, and folders of the live server.
	noStorage = regexp.MustCompile(`^ERROR (?:3185\b|1005 .*errno: (?:140|168)\b)`)
	// A materialized view of another server's rows: they are not in a dump, and come back when it is refreshed.
	farServer   = regexp.MustCompile(`ERROR:\s+could not connect to server "[^"]*"$`)
	farFollow   = regexp.MustCompile(`^(?:DETAIL:|connection to server )|materialized view "[^"]*" has not been populated$`)
	otherServer = regexp.MustCompile(`unrecognized (?:configuration )?parameter "|unrecognized privilege type`)
	// An extension that works only if the server loaded it at its start. More errors follow.
	notLoaded = regexp.MustCompile(`(?:ERROR|FATAL):.*(?:shared_preload_libraries|must be preloaded|unrecognized configuration parameter "(?:cron|pgaudit|timescaledb|citus)\.)`)
	// The tables in which TimescaleDB keeps its own list of chunks differ between versions.
	otherTimescale = regexp.MustCompile(`ERROR:\s+(?:column "\w+" of relation "(?:chunk|hypertable|dimension|continuous_agg|compression|bgw)\w*"|relation "_timescaledb_(?:catalog|config)\.\w+") does not exist`)
	// The drill's own database ran out of something.
	noRoom     = regexp.MustCompile(`No space left on device|^ERROR (?:1021|1026|1041|1114)\b|Got error 28\b|errno:? 28\b|(?:ERROR|error):\s+(?:out of (?:shared )?memory|could not (?:resize shared memory|extend file))`)
	serverLine = regexp.MustCompile(`(?m)^server=(\d+)\S*`)
	dumpedFrom = regexp.MustCompile(`(?i)dumped from database version:? (\d+)\S*`)
	// Differences between the drill's database server and the real one, not lost data.
	// Roles are not recreated here; pg_dumpall drops and creates the database it runs in;
	// newer dumps name settings and psql commands that older servers do not know.
	harmless = regexp.MustCompile(`ERROR:\s+(?:` + strings.Join([]string{
		`role "[^"]*" (?:does not exist|already exists|cannot be dropped.*)`,
		`current user cannot be dropped`,
		`database "[^"]*" (?:does not exist|already exists)`,
		`cannot drop the currently open database`,
		// CREATE DATABASE fails then, but not what follows, if the image made it already.
		`tablespace "[^"]*" does not exist`,
		// pg_dump --schema=public creates what every new database has. Images can bring more,
		// such as those of PostGIS. What lies in a schema has errors of its own.
		`schema "[^"]*" already exists`,
		`permission denied to grant privileges as role "[^"]*"`,
		// Where the live server keeps its files, and how it sorts, when the image already
		// made the database.
		`invalid value for parameter "default_tablespace": "[^"]*"`,
		`invalid (?:LC_COLLATE |LC_CTYPE )?locale name:? "[^"]*"`,
		`unrecognized configuration parameter "(?:transaction_timeout|idle_in_transaction_session_timeout|default_table_access_method|row_security|xmloption)"`,
	}, "|") + `)$|error: invalid command \\(?:un)?restrict$`)
)

// judgeLoad reads a load script's output. Row contents can appear in it, so nothing of
// it goes into the result. drops tells which lines of the dump only remove something.
func judgeLoad(out, dumpVersion string, drops func(map[int]bool) (map[int]bool, error)) error {
	const claim = "The database dump loads"
	out = strings.TrimRight(out, "\n")
	cut := strings.LastIndex(out, "exit=")
	if cut < 0 {
		return unproven(claim, "The database client was interrupted.")
	}
	code, err := strconv.Atoi(out[cut+len("exit="):])
	if err != nil {
		return unproven(claim, "The database client was interrupted.")
	}
	var bad, ignored, foreign int
	extension, locale, database, lost := "", "", "", ""
	timescale, storage, far := false, false, false
	missing := map[int]bool{} // lines of the dump that name something that is not there
	for _, line := range strings.Split(out[:cut], "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "LINE "): // psql repeats what it could not read, which can be any text
		case notLoaded.MatchString(line):
			return unproven(claim, "The dump needs an extension that the database has to load when it starts (shared_preload_libraries), and the image in this drill does not do that. Set the image to one that does by itself.")
		case farServer.MatchString(line):
			far = true
			ignored++
		case far && farFollow.MatchString(line):
			if errorLine.MatchString(line) {
				ignored++
			}
		case noServer.MatchString(line):
			return unproven(claim, "The database client could not work with the database server. Check the database and user in the recipe; run with --verbose to see the message.")
		case tooNew.MatchString(line):
			return unproven(claim, "The dump was made by a newer database version than the image in this drill. Set the image to the version of the live server.")
		case tooBig.MatchString(line):
			return unproven(claim, "The dump holds a row larger than this database accepts, or the database stopped while loading it. Run with --verbose to see the message.")
		case errorLine.MatchString(line) && noRoom.MatchString(line):
			return unproven(claim, "The database in this drill ran out of memory or disk space while loading the dump. Run with --verbose to see the message.")
		case harmless.MatchString(line):
			ignored++
		case errorLine.MatchString(line):
			bad++
			if m := noExtension.FindStringSubmatch(line); m != nil && extension == "" {
				extension = m[1] + m[2] + m[3]
			}
			if m := lostExtension.FindStringSubmatch(line); m != nil && lost == "" {
				lost = m[1] + m[2]
			}
			if otherServer.MatchString(line) {
				foreign++
			}
			if m := noLocale.FindStringSubmatch(line); m != nil && locale == "" {
				locale = m[1] + m[2] + m[3]
			}
			if m := elseWant.FindStringSubmatch(line); m != nil && !strings.Contains(out[:cut], "\nhas="+m[1]+m[2]+"\n") {
				database = m[1] + m[2]
			}
			storage = storage || noStorage.MatchString(line)
			timescale = timescale || otherTimescale.MatchString(line)
			if m := psqlLine.FindStringSubmatch(line); m != nil {
				n, _ := strconv.Atoi(m[1])
				missing[n] = true
			}
		}
	}
	if len(missing) > 0 && drops != nil {
		dropped, err := drops(missing)
		if err != nil {
			return err
		}
		for _, yes := range dropped {
			if yes {
				bad--
			}
		}
	}
	switch {
	case code == 126 || code == 127:
		return unproven(claim, "The image has no working client for this kind of dump.")
	case code > 128:
		return unproven(claim, "The database client was killed while loading, perhaps for lack of memory.")
	case extension != "":
		return unproven(claim, "The dump needs the database extension %s, which the image in this drill does not have. Set the image to the one the live server uses.", strconv.Quote(extension))
	case locale != "":
		return unproven(claim, "The dump sorts by the rules of the language %s, which the image in this drill does not know. Set the image to one that does, such as the one the live server uses.", strconv.Quote(locale))
	case database != "":
		return unproven(claim, "The dump needs the database %s, which is not in it. Make one dump of both, with --databases.", strconv.Quote(database))
	case storage:
		return unproven(claim, "The dump has tables that the live server encrypts, or keeps in a folder of their own, and the image in this drill is not set up for that. Run with --verbose to see the message.")
	case bad > 0 && timescale:
		return unproven(claim, "The dump comes from another version of TimescaleDB than the one in the image. Set the image to that version. If the live server runs this image already, its databases were never updated: run ALTER EXTENSION timescaledb UPDATE in them.")
	case bad > 0 && strings.HasPrefix(dumpVersion, "M") && strings.Fields(dumpVersion)[0] != productOf(out):
		return unproven(claim, "The dump was made by %s, the image in this drill is another product, and the dump did not load without errors. Set the image to the one the live server uses.", dumpVersion)
	case bad > 0 && newer(dumpVersion, out):
		return unproven(claim, "The dump comes from a newer database version than the image in this drill%s, and it did not load without errors. Set the image to the version of the live server.", inBrackets(dumpVersion))
	case bad > 0 && strings.HasPrefix(dumpVersion, "M") && otherMinor(dumpVersion, out) && !strings.Contains(out, "ERROR 1064"): // which is no SQL, so damage
		return unproven(claim, "The dump comes from %s, the image in this drill is newer, and it did not load without errors. Set the image to the version of the live server.", dumpVersion)
	case bad > 0 && bad == foreign:
		return unproven(claim, "The dump uses settings that the database in this drill does not know. Set the image to exactly the one the live server uses.")
	case lost != "":
		return failed(claim, "The dump uses %s, which belongs to a database extension, and does not create that extension, so it does not load on a new server. pg_dump leaves extensions out if it is told --schema or --table: leave those out.", strconv.Quote(lost))
	case bad == 1:
		return failed(claim, "The database reported an error while loading the dump, so data may be missing. Run with --verbose to see it.")
	case bad > 1:
		return failed(claim, "The database reported %d errors while loading the dump, so data may be missing. Run with --verbose to see them.", bad)
	// pg_restore exits with 1 after errors it carried on from, and those were all harmless.
	case code == 0, code == 1 && ignored > 0 && strings.Contains(out, "errors ignored on restore"):
		return nil
	}
	return unproven(claim, "The database client stopped with status %d, perhaps because the dump is damaged. Run with --verbose to see why.", code)
}

func inBrackets(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

func productOf(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "server=") {
			if strings.Contains(line, "MariaDB") {
				return mariaDB
			}
			return mySQL
		}
	}
	return ""
}

const mariaDB, mySQL = "MariaDB", "MySQL"

var (
	serverMinor = regexp.MustCompile(`(?m)^server=(\d+)\.(\d+)`)
	mysqlServer = regexp.MustCompile(`(?m)^-- Server version\s+(?:5\.5\.5-)?(\d+\.\d+)(.*)`)
)

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// otherMinor reports whether a dump of MySQL or MariaDB names another version than the server.
func otherMinor(dumpVersion, out string) bool {
	_, dump, ok := strings.Cut(dumpVersion, " ")
	m := serverMinor.FindStringSubmatch(out)
	return ok && m != nil && dump != m[1]+"."+m[2]
}

// newer reports whether the dump comes from a later major version than the server's.
func newer(dumpVersion, out string) bool {
	if _, dump, ok := strings.Cut(dumpVersion, " "); ok { // MySQL and MariaDB
		m := serverMinor.FindStringSubmatch(out)
		a := strings.Split(dump, ".")
		return m != nil && len(a) == 2 && cmp.Or(cmp.Compare(atoi(a[0]), atoi(m[1])), cmp.Compare(atoi(a[1]), atoi(m[2]))) > 0
	}
	if dumpVersion == "" { // a custom archive says it through pg_restore
		if m := dumpedFrom.FindStringSubmatch(out); m != nil {
			dumpVersion = m[1]
		}
	}
	m := serverLine.FindStringSubmatch(out)
	if m == nil {
		return false
	}
	server, err1 := strconv.Atoi(m[1])
	dump, err2 := strconv.Atoi(dumpVersion)
	return err1 == nil && err2 == nil && dump > server
}

// findDump unpacks the dump at pattern in the restored tree to dst.
func findDump(ctx context.Context, root, pattern, dst string) (d dump, err error) {
	path, named, err := check.ResolveDated(root, pattern)
	if err != nil {
		return dump{}, failed("The database dump is there", "The backup does not contain the database dump %s.%s", pattern, check.Nearby(root, pattern))
	}
	free, err := disk.Free(filepath.Dir(dst))
	if err != nil {
		return dump{}, err
	}
	d, err = unpack(ctx, path, dst, free-disk.Margin)
	d.named = named
	return d, err
}

// ctxReader stops a long copy when the drill is stopped.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// dump is what has been found out about a dump file.
type dump struct {
	custom  bool      // pg_dump's own archive format
	version string    // major version of the PostgreSQL server it was made from, if it says so
	made    time.Time // when, if it says so
	named   time.Time // the date in its name
	// unmarked: it has none of the known headers, so nothing tells whether its end is there.
	unmarked bool
}

func (d dump) known() bool { return d.custom || d.version != "" }

// settled reports whether a file ends with a comment, a whole statement or a command for
// psql, such as its own \unrestrict. Some people
// put a COMMIT or a GRANT after the dump.
func settled(tail []byte) bool {
	tail = bytes.TrimSpace(tail)
	last := bytes.TrimSpace(tail[bytes.LastIndexByte(tail, '\n')+1:])
	return bytes.HasPrefix(last, []byte("--")) || bytes.HasPrefix(last, []byte(`\`)) || bytes.HasSuffix(last, []byte(";"))
}

// unpack writes the dump, decompressed, to dst. It rejects empty and cut-off dumps,
// which a database client would load without complaint.
func unpack(ctx context.Context, src, dst string, limit int64) (d dump, err error) {
	const claim = "The database dump is complete"
	if _, err := os.Stat(filepath.Join(src, "toc.dat")); err == nil {
		return dump{}, unproven(claim, "The dump %s is a folder, as pg_dump --format=directory makes it, which undisaster cannot load. Make it with --format=custom instead.", filepath.Base(src))
	}
	in, err := check.OpenFile(src)
	if err != nil {
		return dump{}, unproven(claim, "The dump %s could not be opened as a file.", filepath.Base(src))
	}
	defer in.Close()
	br := bufio.NewReaderSize(ctxReader{ctx, in}, 1<<16)
	head, _ := br.Peek(8)
	var rd io.Reader = br
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		if rd, err = gzip.NewReader(br); err != nil {
			return dump{}, failed(claim, "The dump %s is not a readable gzip file.", filepath.Base(src))
		}
	case bytes.HasPrefix(head, []byte("BZh")):
		rd = bzip2.NewReader(br)
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}), bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z'}):
		tool := "xz"
		if head[0] == 0x28 {
			tool = "zstd"
		}
		if _, err := exec.LookPath(tool); err != nil {
			return dump{}, unproven(claim, "The dump is compressed with %s, which is not installed here.", tool)
		}
		p := startUnpacker(ctx, tool, br)
		defer p.Close()
		rd = p
	}
	// The run folder is private; the container's user must be able to read the copy.
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return dump{}, err
	}
	defer out.Close()
	ends, marks, nul := &headTail{}, &markLines{}, &nulSeeker{}
	n, err := io.Copy(io.MultiWriter(out, ends, marks, nul), io.LimitReader(rd, max(limit, 0)+1))
	if ctx.Err() != nil {
		return dump{}, ctx.Err()
	}
	var pe *os.PathError // reading or writing here failed, not the decompression
	if errors.As(err, &pe) {
		return dump{}, unproven(claim, "The dump could not be unpacked: %v", pe.Err)
	}
	if errors.Is(err, errKilled) {
		return dump{}, unproven(claim, "The program that decompresses the dump was stopped, perhaps for lack of memory.")
	}
	if err != nil {
		return dump{}, failed(claim, "The dump %s is damaged or cut off: %v", filepath.Base(src), err)
	}
	if n > limit {
		return dump{}, unproven(claim, "The unpacked dump does not fit on the disk.")
	}
	if len(bytes.TrimSpace(ends.head)) == 0 {
		return dump{}, failed(claim, "The dump %s is empty.", filepath.Base(src))
	}
	if len(bytes.Trim(ends.head, "\x00")) == 0 {
		return dump{}, failed(claim, "The dump %s starts with nothing but zeros, as after a power cut.", filepath.Base(src))
	}
	// pg_restore loads a cut-off tar archive without a word, so it could not be trusted.
	if len(ends.head) >= 262 && string(ends.head[257:262]) == "ustar" {
		return dump{}, unproven(claim, "The dump is a tar archive, in which missing data cannot be noticed. Make it with pg_dump --format=custom instead.")
	}
	if bytes.HasPrefix(ends.head, []byte("PGDMP")) {
		return dump{custom: true}, out.Close() // pg_restore notices a cut-off archive by itself
	}
	if what := packed(ends.head); what != "" {
		return dump{}, unproven(claim, "The dump %s is %s, which undisaster cannot open. Use a dump as plain SQL, or one packed with gzip, bzip2, xz or zstd.", filepath.Base(src), what)
	}
	if bytes.HasPrefix(ends.head, []byte("\xff\xfe")) || bytes.HasPrefix(ends.head, []byte("\xfe\xff")) {
		return dump{}, unproven(claim, "The dump %s is text in UTF-16, as PowerShell's > writes it, and databases cannot load that. Let the dump program write the file itself, with --file or --result-file.", filepath.Base(src))
	}
	// psql cuts a line at a zero and may go on without a word. Dumps write zeros in rows
	// in another way.
	d.unmarked = true
	marks.end()
	if marks.isPostgres(ends.head) {
		marks.mysql = [2]int{}
	} else {
		marks.cluster, marks.database = [2]int{}, [2]int{}
	}
	for _, mark := range []string{pgCluster, pgDatabase, "-- MySQL dump ", "-- MariaDB dump "} {
		if bytes.Contains(ends.head, []byte(mark)) {
			d.unmarked = false
		}
	}
	switch {
	case d.unmarked && nul.found:
		return dump{}, unproven(claim, "The dump %s holds bytes that are zero, so it is damaged or no plain SQL.", filepath.Base(src))
	case d.unmarked: // nothing to judge it by
	case marks.ended() && marks.open():
		return dump{}, failed(claim, "The file %s holds several dumps, and one of them stops before its end, so data is missing from it.", filepath.Base(src))
	case !marks.ended() || !settled(ends.tail):
		return dump{}, failed(claim, "The dump %s stops before its end, so data is missing from it.", filepath.Base(src))
	case nul.found:
		return dump{}, failed(claim, "The dump %s holds zeros where text should be, as after a power cut or on a failing disk, so data is missing from it.", filepath.Base(src))
	}
	if bytes.Contains(ends.head, []byte("-- MySQL dump")) || bytes.Contains(ends.head, []byte("-- MariaDB dump")) {
		d.version = mySQL
		if bytes.Contains(ends.head, []byte("MariaDB")) {
			d.version = mariaDB
		}
		if m := mysqlServer.FindSubmatch(ends.head); m != nil {
			d.version = mySQL + " " + string(m[1]) // the client can be of the other product
			if bytes.Contains(m[2], []byte("MariaDB")) {
				d.version = mariaDB + " " + string(m[1])
			}
		}
	}
	if m := mysqlMade.FindSubmatch(ends.tail); m != nil {
		if d.made, err = time.Parse("2006-01-02", string(m[1])); err == nil {
			d.made = d.made.Add(24*time.Hour - time.Second) // some time that day
		}
	}
	if m := dumpedFrom.FindSubmatch(ends.head); m != nil {
		d.version = string(m[1])
	}
	return d, out.Close()
}

// unpacker reads what a program makes of its input. A failure of the program shows up
// as an error at the end.
type unpacker struct {
	cmd    *exec.Cmd
	out    io.ReadCloser
	cancel context.CancelFunc
	end    error // io.EOF, or what went wrong, once the program has ended
}

var errKilled = errors.New("killed")

func startUnpacker(ctx context.Context, tool string, in io.Reader) *unpacker {
	ctx, cancel := context.WithCancel(ctx)
	args := []string{"--decompress", "--stdout", "--quiet"}
	if tool == "zstd" {
		args = append(args, "--long=31") // or it refuses what was made with that
	}
	u := &unpacker{cmd: exec.CommandContext(ctx, tool, args...), cancel: cancel}
	u.cmd.Stdin = in
	u.cmd.WaitDelay = 5 * time.Second
	var err error
	if u.out, err = u.cmd.StdoutPipe(); err == nil {
		err = u.cmd.Start()
	}
	if err != nil {
		u.end = errors.New(tool + " cannot be started")
	}
	return u
}

// Read waits for the program only after all of its output has been read. The other way
// round, a disk that is slow for a moment would make a good dump look cut off.
func (u *unpacker) Read(p []byte) (int, error) {
	if u.end != nil {
		return 0, u.end
	}
	n, err := u.out.Read(p)
	if err != nil {
		u.end = io.EOF
		if err := errors.Join(notEOF(err), u.cmd.Wait()); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
			u.end = errors.New(filepath.Base(u.cmd.Path) + " cannot decompress it")
			if u.cmd.ProcessState != nil && !u.cmd.ProcessState.Exited() {
				u.end = errKilled
			}
		}
		return n, u.end
	}
	return n, nil
}

func notEOF(err error) error {
	if err == io.EOF {
		return nil
	}
	return err
}

func (u *unpacker) Close() error {
	u.cancel()
	if u.end == nil {
		u.end = os.ErrClosed
		u.out.Close()
		_ = u.cmd.Wait()
	}
	return nil
}

// packed names a format that is no plain SQL by how it starts.
func packed(head []byte) string {
	for _, f := range [][2]string{
		{"PK\x03\x04", "a zip file"}, {"7z\xbc\xaf\x27\x1c", "a 7z file"}, {"\x04\x22\x4d\x18", "packed with lz4"}, {"\x89LZO", "packed with lzop"},
		{"-----BEGIN PGP", "encrypted with gpg"}, {"\x85", "encrypted with gpg"}, {"\x8c", "encrypted with gpg"}, {"\x84", "encrypted with gpg"},
		{"age-encryption.org/", "encrypted with age"}, {"-----BEGIN AGE", "encrypted with age"}, {"Salted__", "encrypted with openssl"},
	} {
		if bytes.HasPrefix(head, []byte(f[0])) {
			return f[1]
		}
	}
	return ""
}

const (
	pgCluster  = "-- PostgreSQL database cluster dump"
	pgDatabase = "-- PostgreSQL database dump"
)

// nulSeeker looks for a byte that is zero.
type nulSeeker struct{ found bool }

func (s *nulSeeker) Write(p []byte) (int, error) {
	s.found = s.found || bytes.IndexByte(p, 0) >= 0
	return len(p), nil
}

// markLines counts where dumps begin and end in a file, which can hold several. One that
// broke off has no end, and may have stopped in the middle of a line, with the first line
// of the next dump right behind it.
type markLines struct {
	head, tail               []byte // of the current line
	framed, glued            bool   // the line before was "--", or ended with it
	cluster, database, mysql [2]int // how many began, and ended
}

func (m *markLines) Write(p []byte) (int, error) {
	const longest = 64
	for rest := p; len(rest) > 0; {
		part, more, whole := bytes.Cut(rest, []byte("\n"))
		if room := longest - len(m.head); room > 0 {
			m.head = append(m.head, part[:min(len(part), room)]...)
		}
		keepEnd(&m.tail, part, 4*longest)
		if whole {
			m.end()
		}
		rest = more
	}
	return len(p), nil
}

// The program's version follows, and in a row or a comment a quote or more text would.
var mysqlHead = regexp.MustCompile(`-- (?:MySQL|MariaDB) dump \d+\.\d+[^'"\\]*$`)

// end looks at the current line, which is over.
func (m *markLines) end() {
	head, tail := bytes.TrimRight(m.head, "\r"), bytes.TrimRight(m.tail, "\r")
	switch line := string(head); {
	case bytes.Contains(tail, []byte("-- M")) && mysqlHead.Match(tail):
		m.mysql[0]++
	case strings.HasPrefix(line, "-- Dump completed"):
		m.mysql[1]++
	case m.glued && line == pgCluster:
		m.cluster[0]++
	case m.glued && line == pgDatabase:
		m.database[0]++
	case !m.framed: // the same words can also stand in a row
	case line == pgDatabase+" complete":
		m.database[1]++
	case line == pgCluster+" complete":
		m.cluster[1]++
	}
	m.framed, m.glued = string(head) == "--", bytes.HasSuffix(tail, []byte("--"))
	m.head, m.tail = m.head[:0], m.tail[:0]
}

// isPostgres tells which program made the dump that starts with head. Rows of one can hold
// lines of the other.
func (m *markLines) isPostgres(head []byte) bool {
	pg, my := bytes.Index(head, []byte("-- PostgreSQL database ")), mysqlStart.FindIndex(head)
	return pg >= 0 && (my == nil || pg < my[0])
}

var mysqlStart = regexp.MustCompile(`-- (?:MySQL|MariaDB) dump `)

// open tells whether a dump began and did not end, and ended whether any did.
func (m *markLines) open() bool {
	return m.cluster[0] > m.cluster[1] || m.database[0] > m.database[1] || m.mysql[0] > m.mysql[1]
}

func (m *markLines) ended() bool { return m.cluster[1]+m.database[1]+m.mysql[1] > 0 }

// keepEnd appends p to end and keeps the last size bytes.
func keepEnd(end *[]byte, p []byte, size int) {
	if len(p) >= size {
		*end = append((*end)[:0], p[len(p)-size:]...)
		return
	}
	*end = append(*end, p...)
	if len(*end) > size {
		*end = append((*end)[:0], (*end)[len(*end)-size:]...)
	}
}

// headTail keeps the first and last 4 KB written to it.
type headTail struct{ head, tail []byte }

func (h *headTail) Write(p []byte) (int, error) {
	const size = 4096
	if room := size - len(h.head); room > 0 {
		h.head = append(h.head, p[:min(room, len(p))]...)
	}
	keepEnd(&h.tail, p, size)
	return len(p), nil
}
