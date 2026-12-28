package discover

import (
	"context"
	"database/sql"
	"io"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/kinryulabs/undisaster/internal/source"
)

// settings is what is of use in an app's own files. The rest of them, passwords included,
// is never kept.
type settings struct {
	read     bool
	database string // its kind, as the app calls it
	name     string // of the database
	file     string // of an SQLite database, as the app sees it
	version  string
	prefix   string // of the tables
	data     string // Nextcloud's folder with the users' files
	title    string // what the owner calls the app
	storage  string // where BookStack keeps images
}

var (
	phpSetting   = regexp.MustCompile(`(?m)^\s*['"](dbtype|version|dbtableprefix|datadirectory)['"]\s*=>\s*['"]([^'"\\\n]{0,300})['"]`)
	pressName    = regexp.MustCompile(`(?m)^[ \t]*define\(\s*['"]DB_NAME['"]\s*,[ \t]*(?:['"]([^'"\\\n]{1,64})['"]\s*\))?`)
	pressPrefix  = regexp.MustCompile(`(?m)^[ \t]*\$table_prefix\s*=[ \t]*(?:['"]([^'"\\\n]{1,64})['"]\s*;)?`)
	pressVersion = regexp.MustCompile(`(?m)^\$wp_version\s*=\s*['"](\d+\.\d+(?:\.\d+)?)['"];`)
	homeVersion  = regexp.MustCompile(`^20\d\d\.\d{1,2}\.\d{1,3}(?:b\d{1,3})?$`)
	tablePrefix  = regexp.MustCompile(`^\w{0,64}$`)
)

// lookSettings tells whether name was an app's settings, and not a dump.
func (s *Scan) lookSettings(name string, r io.Reader) bool {
	dir := parent(name)
	x := dir
	switch path.Base(name) {
	case "config.php", ".env":
		x = parent(dir)
	case "app.ini":
		x = parent(parent(dir))
	case "version.php":
		x = parent(dir)
	case "wp-config.php", ".HA_VERSION":
	default:
		return false
	}
	b, _ := io.ReadAll(io.LimitReader(r, headSize))
	text := string(b)
	c := s.configs[x]
	switch path.Base(name) {
	case "config.php":
		c.read = true
		for _, m := range phpSetting.FindAllStringSubmatch(text, -1) {
			switch m[1] {
			case "dbtype":
				c.database = m[2]
			case "version":
				c.version = m[2]
			case "dbtableprefix":
				c.prefix = m[2]
			case "datadirectory":
				c.data = m[2]
			}
		}
	case "app.ini":
		c.read = true
		c.appINI(text)
	case ".env":
		c.bookEnv(text)
	case "wp-config.php":
		c.read = true
		c.name, c.prefix = only(pressName, text), only(pressPrefix, text)
		if !tablePrefix.MatchString(c.prefix) {
			c.prefix = ""
		}
	case "version.php":
		if c.version = only(pressVersion, text); strings.Count(c.version, ".") == 1 {
			c.version += ".0" // as its image is called
		}
	case ".HA_VERSION":
		if v := strings.TrimSpace(text); homeVersion.MatchString(v) {
			c.version = v
		}
	}
	s.configs[x] = c
	return true
}

// only is what re finds, if that is the same everywhere. Something else, such as a call
// that asks the environment, leaves the group empty.
func only(re *regexp.Regexp, text string) string {
	found := ""
	for i, m := range re.FindAllStringSubmatch(text, -1) {
		if i > 0 && m[1] != found {
			return ""
		}
		found = m[1]
	}
	return found
}

// appINI reads Gitea's and Forgejo's app.ini.
func (c *settings) appINI(text string) {
	section := ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = strings.Trim(line, "[] \t")
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		value = strings.Trim(strings.TrimSpace(value), "\"`")
		switch section + "." + strings.TrimSpace(key) {
		case ".APP_NAME":
			c.title = value
		case "database.DB_TYPE":
			c.database = strings.ToLower(value)
		case "database.NAME":
			c.name = value
		case "database.PATH":
			c.file = value
		}
	}
}

// bookEnv reads BookStack's .env. Variables of the container win over it, so what it says
// proves little.
func (c *settings) bookEnv(text string) {
	c.read = strings.Contains(text, "BookStack") // other apps have a www/.env too
	images := ""
	for line := range strings.Lines(text) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		value, _, _ = strings.Cut(value, " #")
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch key {
		case "STORAGE_TYPE":
			c.storage = value
		case "STORAGE_IMAGE_TYPE":
			images = value
		case "DB_DATABASE":
			c.name = value
		}
	}
	if images != "" {
		c.storage = images
	}
}

// database is a file that may be an app's SQLite database.
type database struct {
	file    source.Entry
	read    bool   // there were tables to see
	app     string // whose they are
	version string // of the app

	libraries []library // Jellyfin's
	allMedia  bool      // and there is nothing outside them
}

// IsSQLite tells for a file that Peek named whether LookSQLite wants it.
func (s *Scan) IsSQLite(name string) bool { return s.sqlite[name] != nil }

// LookSQLite opens the database, which is at file on this machine, for the names of its
// tables. It writes nothing: immutable also keeps SQLite from its log of recent changes,
// so of a new database there may be nothing to see.
func (s *Scan) LookSQLite(ctx context.Context, name, file string) {
	d := s.sqlite[name]
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro&immutable=1"}).String())
	if d == nil || err != nil {
		return
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // so the setting holds for every query
	if _, err := db.ExecContext(ctx, "PRAGMA trusted_schema=OFF"); err != nil {
		return
	}
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' LIMIT 1000")
	if err != nil {
		return
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) != nil {
			return
		}
		tables = append(tables, t)
	}
	if rows.Err() != nil { // damaged, and what is missing would prove the wrong thing
		return
	}
	d.read = len(tables) > 0
	if slices.Contains(tables, "BaseItems") && slices.Contains(tables, "UserData") {
		d.app = "jellyfin"
		d.libraries, d.allMedia = jellyfinLibraries(ctx, db)
		return
	}
	h := header{tables: tables}
	h.recognise()
	if d.app = h.app; d.app == "forgejo" {
		var v string
		if db.QueryRowContext(ctx, "SELECT substr(version, 1, 100) FROM forgejo_sem_ver WHERE typeof(version) = 'text'").Scan(&v) == nil {
			if n, _, ok := strings.Cut(v, "+"); ok && leadingNum.FindString(n) == n && strings.Count(n, ".") == 2 {
				d.version = n
			}
		}
	}
}
