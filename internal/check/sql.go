package check

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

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
//
// A container engine can lose the query, a part of the answer, or the end of either, and
// still report success or wait for ever. So the last row has to be a word made up for this
// call, and the client is told to quit rather than left to find the end of its input.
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
	errRowSize  = errors.New("a row is too long")
	errNoAnswer = errors.New("no complete answer")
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
	mark := rand.Text()
	stdin := []byte(l.Password + "\n" + trimQuery(query) + "\n;\nSELECT '" + mark + "';\n\\q\n")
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
	end, column := byte(0), columnSep
	if mysql {
		end, column = '\n', "\t"
	}
	return ask(ctx, env.Engine, id, argv, stdin, end, func(row string) (more bool, err error) {
		if row == mark {
			return false, nil
		}
		row, size, two := strings.Cut(row, column)
		if two && (!sized || strings.Contains(size, column)) {
			return false, errColumns
		}
		v := value{text: row, null: row == ""}
		if mysql {
			v = value{text: mysqlUnescape.Replace(row), null: row == "NULL"}
		}
		if v.size = size; mysql && size == "NULL" {
			v.size = ""
		}
		return each(v), nil
	})
}

const maxRow = 64 << 20

// ask runs a client and calls row for each row, until that wants no more. If the output
// ends before, or stays away for too long, the error is errNoAnswer: whatever arrived
// may be a part. The time that row takes does not count.
func ask(ctx context.Context, eng model.Engine, id string, argv []string, stdin []byte, end byte, row func(string) (bool, error)) error {
	limit := patience(ctx)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	from, to := io.Pipe()
	ended := make(chan error, 1)
	go func() {
		err := eng.ExecTo(ctx, id, argv, stdin, to)
		to.Close()
		ended <- err
	}()
	var silent atomic.Bool
	timer := time.AfterFunc(limit, func() { silent.Store(true); stop() })
	// An engine may never notice that the client has ended, so it is not waited for long.
	finish := func() error {
		timer.Stop()
		defer time.AfterFunc(5*time.Second, stop).Stop()
		_, _ = io.Copy(io.Discard, from)
		return <-ended
	}
	defer finish()

	in := bufio.NewReaderSize(from, 64<<10)
	for {
		timer.Reset(limit)
		var text []byte
		var err error
		for more := true; more; {
			var part []byte
			part, err = in.ReadSlice(end)
			text = append(text, part...)
			more = errors.Is(err, bufio.ErrBufferFull)
			if len(text) > maxRow {
				return errRowSize
			}
		}
		timer.Stop()
		if err != nil { // the client ended without the mark
			if err = <-ended; err == nil || silent.Load() {
				err = errNoAnswer
			}
			ended <- err // for finish
			return err
		}
		more, err := row(string(text[:len(text)-1]))
		if !more || err != nil {
			return err
		}
	}
}

// patience is how long a client may say nothing. There are up to three tries, and a slow
// query on a large database needs most of the time it can get.
func patience(ctx context.Context) time.Duration {
	if until, ok := ctx.Deadline(); ok {
		return time.Until(until) / 3
	}
	return 10 * time.Minute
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

// lostContact now and then happens to MariaDB's client on a busy machine.
var lostContact = regexp.MustCompile(`(?i)broken pipe|connection reset|lost connection|server closed|gone away|ERROR 20(06|13|26)`)

var queryProblems = []struct {
	match *regexp.Regexp
	say   string
}{
	// Specific wordings first: a table may well be called "password" or "connection".
	{regexp.MustCompile(`(?i)(relation|column|table|function) .*(does not|doesn't) exist|unknown column|unknown table|no such (table|column|function)`), "The query uses a table, column or function this database does not have. Check the query for typing errors, and that the app's version matches the recipe."},
	{regexp.MustCompile(`(?i)syntax`), "The query in the recipe is not valid for this database."},
	{regexp.MustCompile(`(?i)permission denied|command denied`), "The database user in the recipe is not allowed to run the query."},
	{regexp.MustCompile(`(?i)unknown database|database .* does not exist`), "The database named in the recipe does not exist, so the query could not be run."},
	{lostContact, "The connection to the database broke, so the query could not be run."},
	{regexp.MustCompile(`(?i)password|authentication|access denied|role .* does not exist`), "The database refused the login in the recipe, so the query could not be run."},
	{regexp.MustCompile(`(?i)connect`), "The database could not be reached, so the query could not be run."},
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
	case errors.Is(err, errRowSize):
		return unproven("The query returned a value larger than undisaster can read.")
	case errors.Is(err, errNotSetUp):
		return unproven("The recipe does not set up a database for %s, so the query could not be run.", show(service))
	case service != "" && stoppedService(ctx, env, service) != "":
		return unproven("%s stopped running, so the query could not be run.", show(service))
	}
	if errors.Is(err, errNoAnswer) {
		v := unproven("The database client gave no complete answer, although it was asked %d times. If the database is large, raise timeout in this drill; if not, the container engine is at fault.", tries)
		v.again = true
		return v
	}
	// Only a client that ran and failed has something to say about the query. sqlite has
	// no client, and its errors always come from the database.
	if code, ran := model.ExitCode(err); service != "" && !ran {
		if code == 126 || code == 127 {
			return unproven("The database client was not found in the container, so the query could not be run.")
		}
		return unproven("The database client could not be run in the container, so the query gave no answer.")
	}
	for _, p := range queryProblems {
		if p.match.MatchString(err.Error()) {
			v := unproven("%s", p.say)
			v.again = p.match == lostContact
			return v
		}
	}
	return unproven("The database reported an error, so the query gave no answer.")
}
