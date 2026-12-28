package discover

import (
	"path"
	"slices"
	"strings"
)

// forge proposes a drill for a Forgejo or a Gitea. Both keep their files in the same way;
// only the database proves which it is.
func (p *proposer) forge(x string) {
	c := p.configs[x]
	want := wanted{kind: "forge", apps: []string{"forgejo", "gitea"}, name: c.name}
	app, version := "", ""
	var dump choice
	engine := c.database
	switch engine {
	case "":
		if p.marked[x]&gitDB == 0 {
			if dump = p.pick(want, x); dump.head != nil {
				engine = dump.head.engine
			}
		}
	case "postgres", "mysql":
		want.engine = engine
		dump = p.pick(want, x)
	}
	onServer := engine == "postgres" || engine == "mysql"
	if onServer {
		if dump.head != nil {
			app, version = dump.head.app, dump.head.version
		}
		for i, o := range dump.dumps { // none was picked, but they may all be of the same app
			if o.head == nil || i > 0 && o.head.app != app {
				app = ""
				break
			}
			app = o.head.app
		}
	} else if db := p.sqlite[path.Join(x, "gitea/gitea.db")]; db != nil && (db.app == "forgejo" || db.app == "gitea") {
		app, version = db.app, db.version
	}
	proven, hint := app != "", "Nothing that was looked at says which"
	if !proven {
		app = "forgejo"
		title := strings.ToLower(c.title)
		inForgejo, inGitea := strings.Contains(title, "forgejo"), strings.Contains(title, "gitea")
		if inForgejo != inGitea {
			hint = "Only the name in its app.ini speaks for " + titles[app]
			if inGitea {
				app = "gitea"
				hint = "Only the name in its app.ini speaks for Gitea, and a Forgejo that was a Gitea once can still have it"
			}
		}
	}
	other := map[string]string{"forgejo": "gitea", "gitea": "forgejo"}[app]

	d := p.newDrill(app, app, x)
	if x == "" {
		d.Include = []string{"git", "gitea"}
	}
	isServer := map[string]string{"postgres": "PostgreSQL", "mysql": "MariaDB or MySQL"}[engine]
	switch {
	case onServer && app == "gitea":
		why := "Gitea with " + isServer + " has no recipe yet, so this only looks at the files."
		if !proven {
			why = checkThis + hint + ". " + why + " If it is Forgejo, use the recipe forgejo-" + engine + "."
		}
		p.onlyFiles(d, x, why)
		return
	case onServer:
		d.Recipe = "forgejo-" + engine
		if !proven {
			d.note("%s%s. If it is Gitea, use the recipe files: there is none yet for Gitea with %s.", checkThis, hint, isServer)
		}
	case engine == "" && p.marked[x]&gitDB == 0:
		p.onlyFiles(d, x, "Which database it uses could not be told, so this only looks at the files. There are the recipes forgejo-postgres and forgejo-mysql.")
		return
	case engine != "" && engine != "sqlite3":
		p.onlyFiles(d, x, "It uses "+Clean(engine)+" as its database, for which there is no recipe yet, so this only looks at the files.")
		return
	case c.file != "" && path.Clean(c.file) != "/data/gitea/gitea.db":
		p.onlyFiles(d, x, "Its SQLite database is "+Clean(c.file)+", by its app.ini, and the recipes need gitea/gitea.db, so this only looks at the files.")
		return
	default:
		if !proven {
			d.note("%s%s. If it is %s, use the recipe %s.", checkThis, hint, titles[other], other)
		}
		if engine == "" {
			d.note(checkThis + "app.ini could not be looked into. The database is taken to be gitea/gitea.db.")
		}
		if p.marked[x]&gitDB == 0 {
			d.note("Its database, %s, is not in the backup, so this drill will fail.", p.show(path.Join(x, "gitea/gitea.db")))
		}
	}
	d.set("data", at(x), "")
	if onServer {
		p.useDump(d, dump)
	}
	if version != "" {
		d.set("version", version, "from the database; change it when you upgrade the live server")
	} else {
		p.version(d, "version", liveVersion)
	}
	switch d.Recipe {
	case "forgejo-postgres":
		p.postgresVersion(d, dump.head)
	case "forgejo-mysql":
		p.mysqlImage(d, dump.head)
	}
	p.add(d)
}

func (p *proposer) paperless(x string) {
	d := p.newDrill("paperless", "paperless", x)
	if x == "" {
		d.Include = []string{"documents"}
	}
	dump := p.pickDump("paperless", x)
	data, note := p.paperlessData(x)
	if dump.picked && data != "" {
		d.note("%sthere is also an SQLite database, %s. If that is the one in use, take the recipe paperless-sqlite.", checkThis, p.show(path.Join(at(data), "db.sqlite3")))
	}
	if !dump.picked && data != "" {
		if len(dump.dumps) > 0 {
			d.note(checkThis + "there are also dumps with Paperless's tables. If it uses PostgreSQL, take the recipe paperless.")
		}
		d.Recipe = "paperless-sqlite"
		d.Include = append(d.Include, data)
		d.set("media", at(x), "")
		d.set("data", data, note)
		p.version(d, "version", liveVersion)
		p.add(d)
		return
	}
	if dump.head != nil && dump.head.engine == "mysql" {
		p.onlyFiles(d, x, "Its database is MariaDB or MySQL, for which there is no recipe yet, so this only looks at the documents.")
		return
	}
	d.set("media", at(x), "")
	p.useDump(d, dump)
	p.version(d, "version", liveVersion)
	p.postgresVersion(d, dump.head)
	p.add(d)
}

// paperlessData finds the folder with the SQLite database of the Paperless in x: the one
// next to it, or the only one there is. The recipe cannot take one that lies in or around
// the other folder.
func (p *proposer) paperlessData(x string) (dir, note string) {
	apart := func(d string) bool {
		return d != "" && !within(d, []string{x}) && !within(x, []string{d}) && writable(d)
	}
	beside := path.Join(parent(x), "data")
	var others []string
	for name, db := range p.sqlite {
		d := parent(name)
		if path.Base(name) != "db.sqlite3" || !apart(d) || slices.ContainsFunc(p.kinds["paperless"], func(k string) bool { return k != x && d == path.Join(parent(k), "data") }) {
			continue
		}
		if d == beside && !isVault(p.marked[d]) && (!db.read || db.app == "paperless") {
			if db.app == "paperless" {
				return d, "its database holds Paperless's tables"
			}
			return d, checkThis + "taken because it is next to the documents; its database could not be looked into"
		}
		if db.app == "paperless" {
			others = append(others, d)
		}
	}
	if len(others) == 1 && len(p.kinds["paperless"]) == 1 {
		return others[0], "its database holds Paperless's tables"
	}
	return "", ""
}

func (p *proposer) bookstack(x string) {
	c, m := p.configs[x], p.marked[x]
	d := p.newDrill("bookstack", "bookstack", x)
	if m&(bookFiles|bookOpen|bookSecure) == 0 {
		d.note("There is neither www/files nor www/uploads in %s, so what people uploaded does not seem to be in this backup.", p.show(x))
	}
	dump := p.pick(wanted{kind: "bookstack", apps: []string{"bookstack"}, engine: "mysql", name: c.name}, x)
	d.set("data", at(x), "")
	p.useDump(d, dump)
	p.version(d, "version", liveVersion)
	p.mysqlImage(d, dump.head)
	const open, secure = "www/uploads/images", "www/images"
	switch isSecure := strings.HasPrefix(c.storage, "local_secure"); {
	case c.storage == "s3":
		d.note(checkThis + "by its .env, BookStack keeps images with a storage provider (s3). They are not in this backup, and the recipe will miss them.")
	case m&bookSecure != 0 && m&bookOpen != 0:
		if isSecure {
			d.set("images", secure, "from STORAGE_TYPE in its .env; there are some in "+open+" too")
		} else {
			d.set("images", open, checkThis+"there are images in "+secure+" too; that is the right one if STORAGE_TYPE is local_secure or local_secure_restricted")
		}
	case m&bookSecure != 0:
		d.set("images", secure, "where the images are")
	case isSecure && m&bookOpen == 0:
		d.set("images", secure, "from STORAGE_TYPE in its .env")
	}
	p.add(d)
}

func (p *proposer) wordpress(x string) {
	c := p.configs[x]
	d := p.newDrill("wordpress", "wordpress", x)
	dump := p.pick(wanted{kind: "wordpress", apps: []string{"wordpress"}, engine: "mysql", prefix: c.prefix, name: c.name}, x)
	d.set("html", at(x), "")
	p.useDump(d, dump)
	if c.version != "" {
		d.set("version", c.version, "from wp-includes/version.php; change it when you upgrade the live server")
	} else {
		p.version(d, "version", liveVersion)
	}
	p.mysqlImage(d, dump.head)
	var prefixes []string
	if dump.picked && dump.head != nil {
		prefixes = dump.head.prefixes
	}
	switch {
	case c.prefix != "":
		d.set("table_prefix", c.prefix, "from wp-config.php")
	case len(prefixes) == 1 && prefixes[0] != "":
		d.set("table_prefix", prefixes[0], "from the dump")
	case len(prefixes) > 1:
		d.set("table_prefix", FillIn, "the dump holds several sites; their prefixes are "+p.list(prefixes))
	default:
		p.version(d, "table_prefix", checkThis+"must be $table_prefix in wp-config.php, or WORDPRESS_TABLE_PREFIX")
	}
	p.add(d)
}

func (p *proposer) homeassistant(x string) {
	c, m := p.configs[x], p.marked[x]
	d := p.newDrill("homeassistant", "homeassistant", x)
	if m&haDB == 0 {
		p.onlyFiles(d, x, "home-assistant_v2.db, which holds the history, is not in the backup. If the recorder writes to MariaDB or PostgreSQL, there is no recipe for that yet, so this only looks at the files. "+
			"If not, the history is missing: back it up and use the recipe homeassistant.")
		return
	}
	for _, f := range []struct {
		m    marks
		name string
	}{{haConfig, "configuration.yaml"}, {haStore, ".storage"}} {
		if m&f.m == 0 {
			d.note("%s is not in the backup, so this drill will fail.", p.show(path.Join(x, f.name)))
		}
	}
	d.set("config", at(x), "")
	if c.version != "" {
		d.set("version", c.version, "from .HA_VERSION; change it when you upgrade the live server")
	} else {
		p.version(d, "version", liveVersion)
	}
	p.add(d)
}

// isHomeBackup tells whether x is the folder in which a Home Assistant that gets a drill
// of its own keeps its backups.
func (p *proposer) isHomeBackup(x string) bool {
	return path.Base(x) == "backups" && isHome(p.marked[parent(x)])
}
