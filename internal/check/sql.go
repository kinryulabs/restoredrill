package check

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/kinryulabs/undisaster/internal/model"
)

// The clients read two things from stdin: the password on the first line, which the
// shell takes, and then the query. Neither shows up in a process list. The shell's
// read takes one byte at a time from a pipe, so it leaves the query alone.
//
// Output has to survive any file name, so the format is fixed here:
//   - psql ends each row with a NUL byte, which PostgreSQL text cannot contain, and puts
//     0x1f between columns. NULL is printed as an empty string.
//   - mysql --batch ends each row with a newline, puts a tab between columns, and
//     writes newline, tab, NUL and backslash inside values as \n \t \0 \\. NULL is
//     printed as the word NULL.
const (
	psqlScript = `IFS= read -r p
if [ -n "$p" ]; then PGPASSWORD=$p; export PGPASSWORD; fi
PGCLIENTENCODING=UTF8; export PGCLIENTENCODING
exec psql -X -q -w -A -t -0 -F "$3" -v ON_ERROR_STOP=1 -U "$1" -d "$2" -f -`
	mysqlScript = `IFS= read -r p
if [ -n "$p" ]; then MYSQL_PWD=$p; export MYSQL_PWD; fi
c=mariadb; command -v $c >/dev/null 2>&1 || c=mysql
exec $c --batch --skip-column-names --default-character-set=utf8mb4 --user="$1" ${2:+"--database=$2"}`

	columnSep = "\x1f"
)

var (
	errColumns  = errors.New("more than one column")
	errTooLong  = errors.New("password contains a line break")
	errBadSize  = errors.New("the second column is not a size")
	errNotSetUp = errors.New("no database set up")
)

// queryService runs query in the service's own database client and calls each once per
// row. It stops early when each returns false. A second column is an error unless sized.
func queryService(ctx context.Context, env *model.Env, service, query string, sized bool, each func(value) bool) error {
	svc, id := env.Services[service], env.Containers[service]
	if id == "" || svc.Load == nil || env.Engine == nil {
		return errNotSetUp
	}
	l := svc.Load
	if strings.ContainsAny(l.Password, "\r\n\x00") {
		return errTooLong
	}
	stdin := []byte(l.Password + "\n" + trimQuery(query) + "\n;\n")
	user, db := l.User, l.Database
	var argv []string
	mysql := false
	switch l.Engine {
	case "postgres":
		if user == "" {
			user = "postgres"
		}
		if db == "" {
			db = user
		}
		argv = []string{"sh", "-c", psqlScript, "sh", user, db, columnSep}
	case "mysql":
		mysql = true
		if user == "" {
			user = "root"
		}
		argv = []string{"sh", "-c", mysqlScript, "sh", user, db}
	default:
		return errNotSetUp
	}
	out, err := env.Engine.Exec(ctx, id, argv, stdin)
	if err != nil {
		return err
	}
	end, column := "\x00", columnSep
	if mysql {
		end, column = "\n", "\t"
	}
	for out != "" {
		var row string
		row, out, _ = strings.Cut(out, end)
		row, size, two := strings.Cut(row, column)
		if two && (!sized || strings.Contains(size, column)) {
			return errColumns
		}
		v := value{text: row, null: row == ""}
		if mysql {
			v = value{text: mysqlUnescape.Replace(row), null: row == "NULL"}
		}
		if v.size = size; mysql && size == "NULL" {
			v.size = ""
		}
		if !each(v) {
			return nil
		}
	}
	return nil
}

var mysqlUnescape = strings.NewReplacer(`\\`, `\`, `\n`, "\n", `\t`, "\t", `\0`, "\x00")

// trimQuery drops the final semicolon: mysql rejects the empty statement a second one
// makes, and a query inside brackets may not have any.
func trimQuery(q string) string { return strings.TrimRight(q, "; \t\r\n") }

func sqlCheck(ctx context.Context, env *model.Env, c model.Check) verdict {
	if strings.TrimSpace(c.Query) == "" {
		return unproven("The recipe does not give a query to run.")
	}
	var rows []value
	err := queryService(ctx, env, c.Service, c.Query, false, func(v value) bool {
		rows = append(rows, v)
		return len(rows) < 2
	})
	if err != nil {
		return queryFailed(ctx, env, c.Service, err)
	}
	return judge(c, env.Snapshot.Time, rows)
}

var queryProblems = []struct {
	match *regexp.Regexp
	say   string
}{
	// Specific wordings first: a table may well be called "password" or "connection".
	{regexp.MustCompile(`(?i)(relation|column|table|function) .*(does not|doesn't) exist|unknown column|unknown table|no such (table|column|function)`), "The query uses a table, column or function this database does not have. Check the query for typing errors, and that the app's version matches the recipe."},
	{regexp.MustCompile(`(?i)syntax`), "The query in the recipe is not valid for this database."},
	{regexp.MustCompile(`(?i)permission denied|command denied`), "The database user in the recipe is not allowed to run the query."},
	{regexp.MustCompile(`(?i)unknown database|database .* does not exist`), "The database named in the recipe does not exist, so the query could not be run."},
	{regexp.MustCompile(`(?i)password|authentication|access denied|role .* does not exist`), "The database refused the login in the recipe, so the query could not be run."},
	{regexp.MustCompile(`(?i)connect|server closed|gone away`), "The database could not be reached, so the query could not be run."},
}

// queryFailed words an error without quoting it: database errors can repeat row
// contents. A missing table is an Error too. It may mean lost data, but as often the
// app's schema has moved on from the recipe, so the claim itself was not tested.
func queryFailed(ctx context.Context, env *model.Env, service string, err error) verdict {
	switch {
	case errors.Is(err, errColumns):
		return unproven("The query returned more than one column, and the check needs exactly one.")
	case errors.Is(err, errBadSize):
		return unproven("The second column of the query must be a file size in bytes.")
	case errors.Is(err, errTooLong):
		return unproven("The database password in the recipe contains a line break, which is not supported.")
	case errors.Is(err, errNotSetUp):
		return unproven("The recipe does not set up a database for %s, so the query could not be run.", show(service))
	case service != "" && stoppedService(ctx, env, service) != "":
		return unproven("%s stopped running, so the query could not be run.", show(service))
	}
	// Only a client that ran and failed has something to say about the query. sqlite has
	// no client, and its errors always come from the database.
	if code, ran := model.ExitCode(err); service != "" && !ran {
		switch {
		case strings.Contains(err.Error(), "output is larger than"):
			return unproven("The query returned more data than undisaster can read at once.")
		case code == 126 || code == 127:
			return unproven("The database client was not found in the container, so the query could not be run.")
		}
		return unproven("The database client could not be run in the container, so the query gave no answer.")
	}
	for _, p := range queryProblems {
		if p.match.MatchString(err.Error()) {
			return unproven("%s", p.say)
		}
	}
	return unproven("The database reported an error, so the query gave no answer.")
}
