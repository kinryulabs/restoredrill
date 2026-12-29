package discover

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/dated"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/source"
)

// FillIn stands for what cannot be told from a backup.
const FillIn = "FILL-IN"

// CheckThis starts the note at a value that needs a look.
const CheckThis = "CHECK: "

// A Drill is a proposal.
type Drill struct {
	Name    string // a wish; Write makes it valid and unique
	Title   string // what it is about, and where that is
	Recipe  string
	Include []string // paths without a slash in front; none for everything
	Vars    []Var
	Notes   []string

	dump   *dump
	folder string // to restore because of the dump; the rest of it is not looked at
}

type Var struct{ Name, Value, Note string }

func (d *Drill) set(name, value, note string) { d.Vars = append(d.Vars, Var{name, value, note}) }
func (d *Drill) note(format string, a ...any) { d.Notes = append(d.Notes, fmt.Sprintf(format, a...)) }

// Defaults holds the default of every var, by recipe.
type Defaults map[string]map[string]string

// Propose returns a drill for every app that was recognised, or for the folders in roots
// when there is none, and what else there is to say about the backup.
func (s *Scan) Propose(roots []string, defaults Defaults) (drills []Drill, notes []string) {
	for len(s.open) > 0 {
		s.leave()
	}
	s.untangle()
	p := &proposer{Scan: s, defaults: defaults, claims: s.claimed(), wasDump: map[string]bool{}, named: map[string]bool{}, kinds: map[string][]string{}}
	p.dropOtherBackups()
	for key := range p.dumps {
		p.wasDump[key] = true
	}
	p.dropOlder()
	p.dropRarer()
	p.findApps()
	for _, x := range p.kinds["vaultwarden"] {
		p.vaultwarden(x)
	}
	for _, x := range p.kinds["nextcloud"] {
		p.nextcloud(x)
	}
	for _, x := range p.kinds["immich"] {
		p.immichApp(x)
	}
	for _, x := range p.kinds["forge"] {
		p.forge(x)
	}
	for _, x := range p.kinds["paperless"] {
		p.paperless(x)
	}
	for _, x := range p.kinds["bookstack"] {
		p.bookstack(x)
	}
	for _, x := range p.kinds["wordpress"] {
		p.wordpress(x)
	}
	for _, x := range p.kinds["homeassistant"] {
		p.homeassistant(x)
	}
	for _, x := range p.kinds["jellyfin"] {
		p.jellyfin(x)
	}
	p.databases()
	p.splitSeries()
	p.numbered()
	if len(p.drills) == 0 {
		p.folders(roots)
	}
	p.amongFiles()
	p.leftOver()
	for i, d := range p.drills {
		if d.dump != nil {
			d.Include = append(d.Include, d.folder)
		}
		p.drills[i].Include = p.tidy(d.Include)
	}
	return p.drills, p.notes
}

// amongFiles names dumps among the files of Nextcloud's users: one may be all there is of
// some other app.
func (p *proposer) amongFiles() {
	var folders, found []string
	for x, m := range p.marked {
		if m&cloudData != 0 {
			folders = append(folders, x)
		}
	}
	for _, x := range p.kinds["nextcloud"] {
		folders = append(folders, path.Join(x, "data"))
	}
	slices.Sort(p.inside)
	for _, f := range p.inside {
		if !p.named[f] && within(f, folders) {
			found = append(found, p.show(f))
		}
	}
	if len(found) > 0 {
		p.say("Among the files of Nextcloud's users, and not looked into, as users can put anything there: %s. If one of them is the dump of an app of yours, have it written to a folder of its own.", p.few(found))
	}
}

type proposer struct {
	*Scan
	defaults Defaults
	claims   []string
	wasDump  map[string]bool
	kinds    map[string][]string // app to the folders it was found in
	drills   []Drill
	notes    []string
	covered  []string        // left out on purpose
	named    map[string]bool // dumps in p.inside that were spoken of
}

func (p *proposer) say(format string, a ...any) { p.notes = append(p.notes, fmt.Sprintf(format, a...)) }

// show writes a path the way the user knows it.
func (s *Scan) show(dir string) string {
	switch {
	case s.absolute:
		return "/" + dir
	case dir == "":
		return "the backup folder"
	}
	return dir
}

func (p *proposer) findApps() {
	dirs := make([]string, 0, len(p.marked))
	for x := range p.marked {
		dirs = append(dirs, x)
	}
	slices.Sort(dirs)
	raw := 0
	var lost, archives []string
	for _, x := range dirs {
		m := p.marked[x]
		if below(x, p.claims) {
			continue
		}
		kind := ""
		switch c := p.configs[x]; {
		case isVault(m):
			kind = "vaultwarden"
		case m&cloudConfig != 0 && (c.database != "" || !c.read && m&cloudProgram != 0):
			// Its ancestor ownCloud has the same files, but stayed at version 10.
			if v := major(c.version); v != 0 && v < 12 {
				continue
			}
			kind = "nextcloud"
		case m&(immichDump|immichMark) != 0:
			kind = "immich"
		case m&gitRepos != 0 && m&gitConfig != 0:
			kind = "forge"
		case m&paperOriginals != 0 && m&paperRest != 0:
			kind = "paperless"
		case isPress(m):
			kind = "wordpress"
		case m&bookOwn != 0 && m&(bookFiles|bookEnv) != 0, m&bookFiles != 0 && c.read:
			kind = "bookstack"
		case isHome(m):
			kind = "homeassistant"
		case isFilm(m):
			kind = "jellyfin"
		case m&pressContent != 0:
			lost = append(lost, p.show(x))
			continue
		case m&haArchive != 0 && !p.isHomeBackup(x):
			archives = append(archives, p.show(x))
			continue
		case m&(rawPostgres|rawMySQL) != 0:
			if raw++; raw <= 3 {
				name, tool, own := "PostgreSQL", "pg_dump", ""
				if m&rawMySQL != 0 {
					name, tool = "MySQL or MariaDB", "mysqldump or mariadb-dump"
				} else if p.defaults["postgres-data"] != nil {
					own = " If this one is from pg_basebackup, pgBackRest, WAL-G or a stopped server, test it with the recipe postgres-data, with data: " + at(x) + "."
				}
				p.say("%s holds a %s server's own files. Copied while it runs, they may be useless. Back up a dump made by %s as well; that can be tested.%s", p.show(x), name, tool, own)
			}
			continue
		default:
			continue
		}
		if !writable(x) {
			p.say("%s, found in %s, was left out: the folder's name holds characters that a config file cannot.", titles[kind], p.show(x))
			continue
		}
		p.kinds[kind] = append(p.kinds[kind], x)
	}
	if len(lost) > 0 {
		p.say("WordPress's wp-content is in %s, but no wp-config.php next to it. The recipe wordpress needs both, so there is no drill. Is that file in the backup?", p.few(lost))
	}
	if len(archives) > 0 {
		p.say("%s holds backups that Home Assistant made itself, as tar files. The recipe homeassistant needs the folder that holds configuration.yaml and .storage, so they are not tested. Back up that folder as well.", p.few(archives))
	}
	for kind, dirs := range p.kinds {
		p.kinds[kind] = p.newestCopies(kind, dirs)
	}
}

// newestCopies keeps one of several copies of an app that differ only by a date.
func (p *proposer) newestCopies(kind string, dirs []string) []string {
	last := map[string]string{}
	copies := map[string]int{}
	pattern := func(dir string) string {
		parts := strings.Split(dir, "/")
		for i, part := range parts {
			if u := undate(part); u.full {
				parts[i] = u.loose
			}
		}
		return strings.Join(parts, "/")
	}
	alike := map[string][]string{}
	for _, d := range dirs {
		alike[pattern(d)] = append(alike[pattern(d)], d)
	}
	for k, all := range alike {
		copies[k], last[k] = len(all), all[len(all)-1] // sorted, so that is the newest
		if times := dated.Times(all); times != nil {   // unless the day comes first
			newest := 0
			for i, t := range times {
				if !t.Before(times[newest]) {
					newest = i
				}
			}
			last[k] = all[newest]
		}
	}
	for _, k := range slices.Sorted(maps.Keys(copies)) {
		if n := copies[k]; n > 1 {
			p.say("CHECK: %s is there %d times, in folders with a date in their names. The drill looks at %s, and will not follow to newer ones. Better back up the app's own folder, or a copy whose name stays.", titles[kind], n, p.show(last[k]))
		}
	}
	return slices.DeleteFunc(dirs, func(d string) bool { return last[pattern(d)] != d })
}

var titles = map[string]string{"vaultwarden": "Vaultwarden", "nextcloud": "Nextcloud", "immich": "Immich", "forge": "Forgejo or Gitea", "forgejo": "Forgejo", "gitea": "Gitea",
	"paperless": "Paperless-ngx", "bookstack": "BookStack", "wordpress": "WordPress", "homeassistant": "Home Assistant", "jellyfin": "Jellyfin"}

func (p *proposer) newDrill(kind, recipe, x string) *Drill {
	return &Drill{Name: kind, Recipe: recipe, Title: titles[kind] + " in " + p.show(x), Include: []string{x}}
}

func (p *proposer) add(d *Drill) { p.drills = append(p.drills, *d) }

// at is a path as a recipe wants it.
func at(dir string) string { return cmp.Or(dir, ".") }

const liveVersion = CheckThis + "must be the version of your live server"

func (p *proposer) version(d *Drill, name, note string) {
	d.set(name, p.defaults[d.Recipe][name], note)
}

func (p *proposer) vaultwarden(x string) {
	d := p.newDrill("vaultwarden", "vaultwarden", x)
	if db := p.sqlite[path.Join(x, "db.sqlite3")]; db != nil {
		for _, o := range p.sorted() {
			if o.made().After(db.file.ModTime) && slices.ContainsFunc(o.held(), func(o held) bool { return o.h != nil && o.h.app == "vaultwarden" }) {
				d.note(CheckThis+"there is also a dump with Vaultwarden's tables, %s, and it is newer than db.sqlite3. If Vaultwarden has moved to that database server, db.sqlite3 is an old leftover and this drill proves nothing. "+
					"There is no recipe for that yet; the drill for the dump is the one to keep.", p.show(o.newest.Path))
				break
			}
		}
	}
	d.set("data", at(x), "")
	p.version(d, "version", liveVersion)
	p.add(d)
}

func (p *proposer) nextcloud(x string) {
	c := p.configs[x]
	d := p.newDrill("nextcloud", "nextcloud", x)
	if c.database != "" && c.database != "pgsql" && c.database != "mysql" {
		p.onlyFiles(d, x, "It uses "+c.database+" as its database, for which there is no recipe yet, so this only looks at the files.")
		return
	}
	data, note := p.cloudFolder(x)
	dump := p.pickDump("nextcloud", x)
	switch {
	case c.database == "mysql", c.database == "" && dump.head != nil && dump.head.engine == "mysql":
		d.Recipe = "nextcloud-mysql"
	case c.database == "" && dump.head == nil:
		d.note(CheckThis + "config.php could not be looked into. If the database is MariaDB or MySQL, use the recipe nextcloud-mysql.")
	}
	d.set("html", at(x), "")
	d.set("data", at(data), note)
	if data != FillIn {
		d.Include = append(d.Include, data)
	}
	p.useDump(d, dump)
	if v := strings.Split(c.version, "."); len(v) >= 3 && leadingNum.FindString(c.version) == c.version {
		d.set("version", strings.Join(v[:3], "."), "from config.php; change it when you upgrade the live server")
	} else {
		p.version(d, "version", liveVersion)
	}
	if d.Recipe == "nextcloud" {
		p.postgresVersion(d, dump.head)
	} else {
		p.mysqlImage(d, dump.head)
	}
	if prefix := cmp.Or(c.prefix, prefixOf(dump.head)); prefix != "" && prefix != "oc_" {
		d.set("table_prefix", prefix, "")
	}
	p.add(d)
}

func prefixOf(h *header) string {
	if h == nil {
		return ""
	}
	return h.prefix
}

// cloudFolder finds the users' files of the Nextcloud in x.
func (p *proposer) cloudFolder(x string) (dir, note string) {
	inside := path.Join(x, "data")
	if p.marked[inside]&cloudData != 0 {
		return inside, ""
	}
	var others []string
	for d, m := range p.marked {
		if m&cloudData != 0 && writable(d) && !slices.ContainsFunc(p.kinds["nextcloud"], func(k string) bool { return d == path.Join(k, "data") }) {
			others = append(others, d)
		}
	}
	slices.Sort(others)
	if configured := rel(p.configs[x].data); p.configs[x].data != "" && slices.Contains(others, configured) {
		return configured, ""
	}
	switch {
	case len(others) == 1 && len(p.kinds["nextcloud"]) == 1:
		return others[0], CheckThis + "the only folder that looks like it"
	case len(others) > 0:
		return FillIn, "the folder with the users' files; perhaps " + p.list(others)
	case p.marked[x]&hasData != 0:
		return inside, CheckThis + "it does not look like a folder with users' files; are those in the backup?"
	}
	return FillIn, "the folder with the users' files; none was found. Are they in the backup?"
}

func (p *proposer) onlyFiles(d *Drill, x, why string) {
	d.Recipe = "files"
	d.note("%s", why)
	d.set("path", at(x), "")
	p.fewest(d, x)
	p.add(d)
}

func (p *proposer) immichApp(x string) {
	d := p.newDrill("immich", "immich", x)
	d.Include = nil
	m := p.marked[x]
	p.covered = append(p.covered, path.Join(x, "thumbs"), path.Join(x, "encoded-video")) // Immich makes them again
	for _, f := range []struct {
		m    marks
		name string
	}{{hasLibrary, "library"}, {hasUpload, "upload"}, {hasProfile, "profile"}} {
		if m&f.m != 0 {
			d.Include = append(d.Include, path.Join(x, f.name))
		}
	}
	if m&(hasLibrary|hasUpload) == 0 {
		d.note("There is neither a library nor an upload folder in %s, so the photos do not seem to be in this backup.", p.show(x))
	}
	d.set("upload", at(x), "")
	version, from := "", ""
	if l := p.immich[x]; l != nil {
		own, named := l.newest()
		folder := path.Join(x, "backups")
		d.Include = append(d.Include, folder)
		ext := ".sql"
		if strings.HasSuffix(own.Path, ".gz") {
			ext += ".gz"
		}
		p.immichDump(d, x, folder, ext, own)
		p.old(d, &dump{newest: own, named: named})
		if v := immichVersion.FindStringSubmatch(own.Path); v != nil {
			version, from = v[1], "; the dump is from PostgreSQL "+v[2]
		}
	} else {
		p.useDump(d, p.pickDump("immich", x))
	}
	if version != "" {
		d.set("version", version, "from the name of the newest dump; change it when you upgrade the live server")
	} else {
		p.version(d, "version", liveVersion)
	}
	p.version(d, "postgres", CheckThis+"copy the tag of immich-app/postgres from your compose file"+from)
	p.add(d)
}

// immichDump sets the pattern for the dumps Immich makes itself.
func (p *proposer) immichDump(d *Drill, x, folder, ext string, newest source.Entry) {
	dir := globEscape.Replace(folder)
	w := p.firstClear([]place{{dir: dir, name: "immich-db-backup-*" + ext}, {dir: dir, name: "immich-db-backup-[0-9]*" + ext}},
		func(f string) bool { return parent(f) == folder && immichName.MatchString(path.Base(f)) }, newest.Path, p.immichCount[x], false)
	if w.clash != "" {
		d.set("dump", FillIn, clashNote(w))
		return
	}
	d.set("dump", w.path(), "the dumps Immich makes itself")
	d.note("%s", w.note)
}

var immichVersion = regexp.MustCompile(`-(v\d+\.\d+\.\d+)-pg(\d+)[\d.]*\.sql(?:\.gz)?$`)

// pgMajor is the newest major version that the dump asks for: psql has to know what pg_dump wrote.
func pgMajor(h *header) int {
	if h == nil || h.engine != "postgres" {
		return 0
	}
	return max(major(h.server), major(h.tool))
}

// postgresTag is the major version, which stands for its latest release, or the default of
// a recipe's var if that is of the same one: it was tested.
func (p *proposer) postgresTag(h *header, recipe, name string) string {
	tag := p.defaults[recipe][name]
	tag = tag[strings.LastIndex(tag, ":")+1:]
	if major(tag) == pgMajor(h) {
		return tag
	}
	return strconv.Itoa(pgMajor(h))
}

func (p *proposer) postgresVersion(d *Drill, h *header) {
	if pgMajor(h) > 0 {
		d.set("postgres", p.postgresTag(h, d.Recipe, "postgres"), "from the dump; change it when you upgrade the live server")
		return
	}
	p.version(d, "postgres", CheckThis+"its first number must be that of your live server")
}

func (p *proposer) mysqlImage(d *Drill, h *header) {
	if h != nil && h.engine == "mysql" && h.server != "" {
		product := "mysql"
		if h.mariaDB {
			product = "mariadb"
		}
		d.set("image", "docker.io/library/"+product+":"+h.server, "from the dump; change it when you upgrade the live server")
		return
	}
	p.version(d, "image", CheckThis+"must be the product and version of your live server")
}

// choice is the dump picked for an app.
type choice struct {
	value, note, include string
	database             string // if the dump creates it by another name than the recipe's
	picked               bool   // though its value may still be left open
	more                 string // for a line of its own
	head                 *header
	dumps                []held // taken, or named as candidates
}

// held is a dump, or one of the databases in it.
type held struct {
	*dump
	h *header
}

func (d *dump) held() []held {
	if d.head == nil || len(d.head.parts) == 0 {
		return []held{{d, d.head}}
	}
	var out []held
	for _, h := range d.head.parts {
		out = append(out, held{d, h})
	}
	return out
}

// wanted says what is known of an app's dump.
type wanted struct {
	kind   string
	apps   []string // whose tables it may hold; also words in the names of dumps
	engine string   // "" when not known
	prefix string   // of WordPress's tables; "" when not known
	name   string   // of the database, from the app's settings
}

func (p *proposer) pickDump(app, x string) choice {
	return p.pick(wanted{kind: app, apps: []string{app}}, x)
}

// pick finds the dump of the app in x. It takes one only for a reason it can state.
func (p *proposer) pick(want wanted, x string) choice {
	var sure, maybe []held
	for _, d := range p.sorted() {
		if d.head != nil && want.engine != "" && d.head.engine != want.engine {
			continue
		}
		has := false
		for _, o := range d.held() {
			if o.h != nil && slices.Contains(want.apps, o.h.app) {
				has = true
				if want.prefix == "" || slices.Contains(o.h.prefixes, want.prefix) {
					sure = append(sure, o)
				}
			}
		}
		switch h := d.head; {
		case has:
		case (h == nil || h.cut && h.app == "") && slices.ContainsFunc(want.apps, func(a string) bool { return strings.Contains(strings.ToLower(d.newest.Path), a) }):
			maybe = append(maybe, held{d, h})
		}
	}
	alone := len(p.kinds[want.kind]) == 1
	into := want.kind // the database that the recipe loads the dump into, and looks at
	if into == "forge" {
		into = "forgejo"
	}
	take := func(d held, note string) choice {
		w := p.place(d.dump, false)
		out := choice{value: FillIn, include: w.include, picked: true, head: d.h, dumps: []held{d}}
		file := p.show(d.newest.Path)
		switch h := d.h; {
		case w.clash != "":
			out.note = clashNote(w)
			return out
		case h != nil && len(h.parts) > 0:
			out.note = "a dump of this app's database alone. " + file + " holds several, and is too long to be read to its end here"
			return out
		case d.head != nil && len(d.head.parts) > 0:
			note += "; one of the databases in it"
		}
		if h := d.h; h != nil && h.database != "" && h.database != into {
			out.database = h.database
		}
		out.value, out.note, out.more = w.path(), note, strings.TrimSpace(w.note+d.rarerNote())
		return out
	}
	if alone && len(sure) == 1 {
		return take(sure[0], "holds "+titles[sure[0].h.app]+"'s tables")
	}
	if want.name != "" && !slices.ContainsFunc(p.kinds[want.kind], func(k string) bool { return k != x && p.configs[k].name == want.name }) {
		var named []held
		for _, d := range sure {
			if d.h.name == want.name {
				named = append(named, d)
			}
		}
		if len(named) == 1 {
			return take(named[0], "holds "+titles[named[0].h.app]+"'s tables, from the database that its settings name")
		}
	}
	if home := parent(x); home != "" && len(sure) > 0 {
		var near []held
		for _, d := range sure {
			if within(d.newest.Path, []string{home}) {
				near = append(near, d)
			}
		}
		if len(near) == 1 {
			return take(near[0], CheckThis+"one of several with "+titles[near[0].h.app]+"'s tables, picked because it is in "+p.show(home))
		}
	}
	if alone && len(sure) == 0 && len(maybe) == 1 {
		return take(maybe[0], CheckThis+"picked by its name; it could not be looked into")
	}
	candidates := append(sure, maybe...)
	if len(candidates) == 0 {
		for _, d := range p.sorted() {
			if d.head == nil && !d.used {
				candidates = append(candidates, held{d, nil})
			}
		}
	}
	if len(candidates) == 0 {
		note := "the database dump; none was found. Without one, the files alone do not bring the app back"
		var inside []string
		slices.Sort(p.inside)
		for _, f := range p.inside {
			if slices.ContainsFunc(want.apps, func(a string) bool { return strings.Contains(strings.ToLower(path.Base(f)), a) }) || within(f, []string{x}) {
				inside = append(inside, f)
				p.named[f] = true
			}
		}
		if len(inside) > 0 {
			note = "the database dump. Among the app's files there is " + p.list(inside) + ", which was not looked into, as users can put anything there. Is that it?"
		}
		return choice{value: FillIn, note: note}
	}
	var names []string
	for _, d := range candidates {
		name := d.newest.Path
		if w := p.place(d.dump, false); w.clash == "" {
			name = w.path()
		}
		if d.head != nil && len(d.head.parts) > 0 {
			name += " (the database " + d.h.database + " in it)"
		}
		names = append(names, name)
	}
	return choice{value: FillIn, note: "the database dump; perhaps " + p.list(names) + ". Add it to include as well", dumps: sure}
}

func clashNote(w place) string {
	if w.unclear != "" {
		return w.unclear
	}
	return "a name or pattern for the dumps like " + w.path() + ", but one that does not find " + w.clash + " as well. Best give each database a folder of its own"
}

func (p *proposer) useDump(d *Drill, c choice) {
	d.set("dump", c.value, c.note)
	if c.database != "" {
		d.set("database", c.database, "the dump creates it by this name")
	}
	for _, x := range c.dumps {
		if x.head == nil || len(x.head.parts) == 0 {
			x.used = true
		} else if c.value != FillIn {
			x.served = append(x.served, x.h.database)
		}
	}
	if c.picked {
		d.dump, d.folder = c.dumps[0].dump, c.include
		p.old(d, c.dumps[0].dump)
	}
	if c.more != "" {
		d.note("%s", c.more)
	}
}

func (p *proposer) list(paths []string) string {
	const most = 4
	var out []string
	for _, x := range paths[:min(len(paths), most)] {
		out = append(out, Clean(x))
	}
	text := strings.Join(out, " or ")
	if n := len(paths) - most; n > 0 {
		text += fmt.Sprintf(" or %d more", n)
	}
	return text
}

func (s *Scan) sorted() []*dump {
	out := make([]*dump, 0, len(s.dumps))
	for _, d := range s.dumps {
		if writable(d.newest.Path) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b *dump) int { return strings.Compare(a.key, b.key) })
	return out
}

var numberedOld = regexp.MustCompile(`^(.*\D)\.(\d{1,3})(?:\.(?:gz|bz2|xz|zst))?$`)

// dropOlder leaves only the first of shop.sql, shop.sql.1, shop.sql.2.gz, as logrotate
// calls them.
func (p *proposer) dropOlder() {
	type member struct {
		*dump
		number int
	}
	groups := map[string][]member{}
	for _, d := range p.sorted() {
		if d.count > 1 {
			continue
		}
		if m := numberedOld.FindStringSubmatch(d.newest.Path); m != nil {
			groups[m[1]] = append(groups[m[1]], member{d, num(m[2])})
		} else {
			groups[d.newest.Path] = append(groups[d.newest.Path], member{d, 0})
		}
	}
	for _, all := range groups {
		slices.SortFunc(all, func(a, b member) int { return a.number - b.number })
		first := all[0]
		last := first
		for _, d := range all[1:] {
			same, unclear := sameDatabase(first.dump, d.dump)
			if (same || unclear) && !d.newest.ModTime.After(last.newest.ModTime) {
				first.older++
				delete(p.dumps, d.key)
				last = d
			}
		}
	}
}

// dropRarer leaves only the most frequent of a database's dumps that are kept for longer
// by the week or month: the others are older than dump_age on most days.
func (p *proposer) dropRarer() {
	families := map[string][]*dump{}
	for _, d := range p.sorted() {
		if key, rank := d.family(); rank >= 0 {
			families[key] = append(families[key], d)
		}
	}
	for _, all := range families {
		rank := func(d *dump) int { _, r := d.family(); return r }
		slices.SortStableFunc(all, func(a, b *dump) int { return rank(a) - rank(b) })
		var kept []*dump
		for _, d := range all {
			// On the day of the weekly one there may be no daily one. Weeks without mean that
			// they have stopped, which is for the drills to tell.
			i := slices.IndexFunc(kept, func(k *dump) bool {
				if rank(k) >= rank(d) || d.made().Sub(k.made()) >= 8*24*time.Hour {
					return false
				}
				same, unclear := sameDatabase(k, d)
				if unclear && d.perhaps == "" {
					d.perhaps = k.newest.Path
				}
				return same
			})
			if i < 0 {
				kept = append(kept, d)
				continue
			}
			kept[i].rarer = append(kept[i].rarer, rotations[rank(d)])
			delete(p.dumps, d.key)
		}
	}
}

// sameDatabase tells whether two dumps, whose paths differ only by date and a word like
// daily, are of one database: they hold the same tables, but for one or a tenth of them, as
// an app gets new ones. unclear says that one could not be read.
func sameDatabase(a, b *dump) (same, unclear bool) {
	if a.head != nil && b.head != nil && (a.head.engine != b.head.engine || a.head.name != "" && b.head.name != "" && a.head.name != b.head.name) {
		return false, false
	}
	x, y := a.holds(), b.holds()
	if len(x) == 0 || len(y) == 0 {
		return false, true
	}
	in := map[string]bool{}
	for _, t := range x {
		in[t] = true
	}
	both := 0
	for _, t := range y {
		if in[t] {
			both++
		}
	}
	return both > 0 && len(x)+len(y)-2*both <= max(1, max(len(x), len(y))/10), false
}

// holds lists the tables or collections in a dump, if any were seen.
func (d *dump) holds() []string {
	if d.head == nil {
		return nil
	}
	return append(slices.Clone(d.head.tables), d.head.collections...)
}

func (d *dump) rarerNote() string {
	which := ""
	if d.older > 0 {
		which = " Older ones with a number at the end get no drill."
	}
	if len(d.rarer) == 0 {
		return which
	}
	which += " The " + strings.Join(slices.Compact(d.rarer), " and ") + " ones of the same database get no drill."
	return which
}

// splitSeries warns when several series look like one whose names were not understood:
// the same tables, and dumps made one after the other rather than in the same night.
func (p *proposer) splitSeries() {
	alike := map[string][]*dump{}
	for _, d := range p.sorted() {
		if d.head != nil && len(d.head.tables)+len(d.head.collections) > 0 {
			key := d.head.engine + "\n" + strings.Join(d.head.tables, "\n") + "\n" + strings.Join(d.head.collections, "\n")
			alike[key] = append(alike[key], d)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(alike)) {
		all := alike[key]
		slices.SortStableFunc(all, func(a, b *dump) int { return b.made().Compare(a.made()) })
		var chain []string
		for i, d := range all {
			gap := func(j int) bool {
				if j < 0 || j >= len(all) {
					return false
				}
				g := all[j].made().Sub(d.made()).Abs()
				return g >= 12*time.Hour && g <= 35*24*time.Hour
			}
			if gap(i-1) || gap(i+1) {
				chain = append(chain, p.show(d.newest.Path))
			}
		}
		if len(chain) > 1 {
			p.say(CheckThis+"these dumps hold the same tables and were made one after the other: %s. If they are one series, keep one drill for it, and in its dump write * for the part of the name that changes.", p.few(chain))
		}
	}
}

var backupName = regexp.MustCompile(`(?i)\.backup[-_.\dTZ]*(?:\.(?:gz|bz2|xz|zst))?$`)

// dropOtherBackups takes files called .backup only for dumps if they are: pgAdmin calls
// them so, and many other programs what they write.
func (p *proposer) dropOtherBackups() {
	var large []string
	for _, d := range p.sorted() {
		if !backupName.MatchString(d.newest.Path) || d.head != nil && d.head.engine != "" {
			continue
		}
		if d.head == nil && d.wasLeft {
			large = append(large, p.show(d.newest.Path))
		}
		delete(p.dumps, d.key)
	}
	if len(large) > 0 {
		p.say("Too large to look into here, so there is no drill: %s. If pg_dump or pgAdmin made it, use the recipe postgres.", p.few(large))
	}
}

// numbered names dumps whose names differ by a number that may be the hour or day.
func (p *proposer) numbered() {
	for _, all := range p.slotLike {
		var names []string
		for _, d := range all {
			if p.dumps[d.key] == d {
				names = append(names, p.show(d.newest.Path))
			}
		}
		if len(names) > 2 {
			p.say(CheckThis+"these names differ only by a number: %s. If it is the hour or day, and the files are overwritten in turn, keep one drill for them, and in its dump write * for the number.", p.few(names))
		}
	}
}

// databases proposes a drill for every dump that belongs to no app with a recipe.
func (p *proposer) databases() {
	const most = 50
	var strange []string
	unseen, made := 0, 0
	for _, d := range p.sorted() {
		if d.used {
			continue
		}
		if d.head != nil && d.head.engine == "" {
			strange = append(strange, p.show(d.newest.Path))
			continue
		}
		if d.head == nil && !d.wasLeft && d.newest.Size > 0 {
			unseen++
			continue
		}
		for _, h := range p.each(d) {
			if made++; made <= most {
				p.database(d, h)
			}
		}
	}
	if n := len(strange); n > 0 {
		p.say("Not used, because not made by pg_dump, mysqldump, mariadb-dump or mongodump --archive: %s.", p.few(strange))
	}
	if unseen > 0 {
		p.say("%s more files named like dumps were not looked into.", number(int64(unseen)))
	}
	if made > most {
		p.say("%s more dumps got no drill.", number(int64(made-most)))
	}
}

func (p *proposer) few(items []string) string { return p.atMost(5, items) }

func (p *proposer) atMost(most int, items []string) string {
	text := strings.Join(items[:min(len(items), most)], ", ")
	if n := len(items) - most; n > 0 {
		text += " and " + number(int64(n)) + " more"
	}
	return text
}

var nameHints = []struct {
	engine string
	re     *regexp.Regexp
}{
	{"mongodb", regexp.MustCompile(`(?i)mongo|\.archive`)},
	{"mysql", regexp.MustCompile(`(?i)mysql|maria`)},
	{"postgres", regexp.MustCompile(`(?i)postgres|pgsql|\.pgdump|\bpg[-_]?`)},
}

// each lists the databases in a dump that get a drill each. One that holds no tables
// would only fail.
func (p *proposer) each(d *dump) []*header {
	if d.head == nil || len(d.head.parts) == 0 {
		return []*header{cmp.Or(d.head, &header{})}
	}
	var names, empty []string
	var out []*header
	for _, h := range d.head.parts {
		names = append(names, h.database)
		if len(h.tables) == 0 {
			empty = append(empty, h.database)
		} else if !slices.Contains(d.served, h.database) {
			out = append(out, h)
		}
	}
	text := p.show(d.newest.Path) + " holds " + plural(len(names), "database") + ": " + p.atMost(50, names) + "."
	if len(empty) > 0 {
		text += " No tables were seen in " + p.atMost(50, empty) + "."
	}
	if d.head.cut {
		text += " " + CheckThis + "it is too long to be read to its end here, so there may be more."
	}
	p.say("%s", text)
	if len(empty) == len(names) {
		return []*header{d.head}
	}
	return out
}

// database proposes a drill for a dump, or for h, which is one of the databases in it.
func (p *proposer) database(d *dump, h *header) {
	engine, sure := h.engine, true
	if engine == "" {
		sure = false
		engine = "postgres"
		for _, hint := range nameHints {
			if hint.re.MatchString(d.newest.Path) {
				engine = hint.engine
				break
			}
		}
	}
	w := p.place(d, engine == "mongodb")
	include := w.include
	out := &Drill{Recipe: engine, Name: cmp.Or(d.title(), engine), Title: "database dump " + p.show(w.path()), dump: d, folder: include}
	if h != d.head && h.database != "" {
		out.Name, out.Title = h.database, "database "+h.database+" in the dump "+p.show(w.path())
	}
	switch {
	case d.newest.Size == 0:
		out.note("The newest one, %s, is empty.", p.show(d.newest.Path))
	case !sure:
		out.note(CheckThis+"it is too large to look into here, or compressed in a way that is not known here. The recipe %s is a guess; the others are postgres, mysql and mongodb.", engine)
	case h.app != "":
		out.note("It holds %s's tables.", titles[h.app])
	}
	p.old(out, d)
	if note := strings.TrimSpace(w.note + d.rarerNote()); note != "" {
		out.note("%s", note)
	}
	if d.perhaps != "" {
		out.note(CheckThis+"it may be a weekly, monthly or similar copy of %s, but what they hold could not be compared. If it is, delete this drill.", p.show(d.perhaps))
	}
	if st := p.stats[include]; include != path.Join(d.firstDir, d.firstBase) && st != nil && st.bytes > 10<<30 {
		out.note("Every drill restores all of %s, %s, because the dump's name changes. Keeping fewer old ones there makes it faster.", p.show(include), disk.Text(st.bytes))
	}
	switch engine {
	case "mongodb":
		p.mongo(out, h, w)
		if ext := path.Ext(d.newest.Path); ext == ".zst" || ext == ".xz" || ext == ".bz2" {
			out.note(CheckThis+"this recipe opens archives packed with gzip, but not %s files, so this drill will end in an error. mongodump --gzip packs them itself.", ext)
		}
	default:
		p.sql(out, h, w)
	}
	p.add(out)
}

func (p *proposer) sql(d *Drill, h *header, w place) {
	if w.clash != "" {
		d.set("dump", FillIn, clashNote(w))
	} else {
		d.set("dump", w.path(), "")
	}
	switch {
	case d.Recipe == "mysql":
		p.mysqlImage(d, h)
	case pgMajor(h) > 0:
		d.set("image", "docker.io/library/postgres:"+p.postgresTag(h, "postgres", "image"), "from the dump; one with the extensions you use, if any")
	default:
		p.version(d, "image", CheckThis+"its major version must be that of your live server")
	}
	switch {
	case h != d.dump.head && h.database != "":
		d.set("database", h.database, "one of those that the dump creates")
	case h.cluster:
		d.set("database", FillIn, "made by pg_dumpall; the database to look into")
	case len(h.parts) > 0 || h.system && h.database == "":
		d.set("database", FillIn, "the database to look into; no tables of one were seen, apart from the server's own")
	case h.database != "":
		d.set("database", h.database, "the dump creates it itself")
	}
	d.set("query", FillIn, "SQL that counts something you would miss, such as SELECT count(*) FROM orders")
	if len(h.tables) > 0 {
		d.note("Tables in it: %s.", p.few(h.tables))
	}
}

func (p *proposer) mongo(d *Drill, h *header, w place) {
	switch {
	case w.clash != "":
		d.set("folder", FillIn, "the folder the dumps are in")
		d.set("dump", FillIn, clashNote(w))
	case w.note == "": // a plain name, which the recipe takes for a pattern all the same
		d.set("folder", at(w.dir), "")
		d.set("dump", globEscape.Replace(w.name), "")
	default:
		d.set("folder", at(w.dir), "")
		d.set("dump", w.name, "")
	}
	databases := map[string]bool{}
	first := ""
	for _, c := range h.collections {
		first, _, _ = strings.Cut(c, ".")
		databases[first] = true
	}
	if len(databases) == 1 {
		d.set("database", first, "the only one in the dump")
	} else {
		d.set("database", FillIn, "the database to look into")
	}
	d.set("collection", FillIn, "a collection you would miss, such as orders")
	if h.server != "" {
		d.set("version", h.server, "from the dump; change it when you upgrade the live server")
	} else {
		p.version(d, "version", CheckThis+"its first number must be that of your live server")
	}
	if len(h.collections) > 0 {
		d.note("Collections in it: %s.", p.few(h.collections))
	}
}

var dumpWords = regexp.MustCompile(`(?i)^(?:db|dumps?|backups?|data|database|sql|all|full|daily|latest|postgres|mysql|mariadb|mongo|mongodb|pg|srv|opt|home|mnt|root|var|lib|www|docker|volumes)$`)

// title names a drill after the dump, or after a folder when the name says nothing.
func (d *dump) title() string {
	base := d.undate(d.firstBase).loose
	base = strings.ReplaceAll(dumpName.ReplaceAllString(strings.ReplaceAll(base, "*", ""), ""), "*", "")
	for _, ext := range []string{".gz", ".bz2", ".xz", ".zst", ".sql", ".dump", ".archive", ".psql", ".pgdump"} {
		base = strings.TrimSuffix(base, ext)
	}
	parts := strings.Split(d.firstDir, "/")
	slices.Reverse(parts)
	for _, p := range append([]string{base}, parts...) {
		if slug(p) != "" && !undate(p).full && !dumpWords.MatchString(slug(p)) {
			return p
		}
	}
	return ""
}

// Folders of a whole machine that hold nothing of the user's.
var systemFolders = []string{"bin", "boot", "dev", "lib", "lib32", "lib64", "libx32", "lost+found", "media", "mnt", "proc", "run", "sbin", "sys", "tmp", "usr", "var"}

// folders is what to do when nothing was recognised.
func (p *proposer) folders(roots []string) {
	const most = 8
	var dirs []string
	for _, r := range roots {
		if r = rel(r); !slices.Contains(dirs, r) {
			dirs = append(dirs, r)
		}
	}
	// A backup made with a relative path holds other paths than its snapshot names.
	found := slices.DeleteFunc(slices.Clone(dirs), func(d string) bool { return d != "" && !p.stats[d].seen })
	if len(found) == 0 {
		found = []string{p.onlyBranch()}
	}
	children := p.children()
	if p.absolute && slices.Contains(found, "") {
		found = slices.DeleteFunc(slices.Clone(children[""]), func(d string) bool { return slices.Contains(systemFolders, d) || p.stats[d].files == 0 })
		if len(found) == 0 {
			found = []string{""}
		}
	}
	found = slices.DeleteFunc(found, func(d string) bool {
		if !writable(d) {
			p.say("%s was left out: its name holds characters that a config file cannot.", p.show(d))
		}
		return !writable(d)
	})
	slices.SortStableFunc(found, func(a, b string) int { return cmp.Compare(p.stats[b].bytes, p.stats[a].bytes) })
	if len(found) > most {
		p.say("%d more folders got no drill.", len(found)-most)
		found = found[:most]
	}
	for _, f := range found {
		d := &Drill{Name: cmp.Or(path.Base("/"+f), "files"), Title: "the files in " + p.show(f), Recipe: "files", Include: []string{f}}
		if f == "" {
			d.Name = "files"
		}
		d.set("path", at(f), "")
		p.fewest(d, f)
		d.note("This only proves that enough files restore undamaged. If they change often, set newest, such as 14d, to notice when recent ones are missing.")
		if p.stats[f] != nil && p.stats[f].tars > 0 {
			more := ""
			if !p.absolute {
				more = " To test what is in them, use a source of type archive."
			}
			d.note("There are tar files in it, which this drill does not open.%s", more)
		}
		p.add(d)
	}
}

// fewest asks for half the files that are there now.
func (p *proposer) fewest(d *Drill, dir string) {
	st := p.stats[dir]
	if st == nil {
		return
	}
	if st.files == 0 {
		d.note("There is not a single file in it. Was the disk mounted when the backup ran?")
	}
	d.set("min_files", strconv.FormatInt(max(st.files/2, 1), 10), "half of what is there now")
}

func (s *Scan) children() map[string][]string {
	out := map[string][]string{}
	for d := range s.stats {
		if d != "" {
			out[parent(d)] = append(out[parent(d)], d)
		}
	}
	for _, c := range out {
		slices.Sort(c)
	}
	return out
}

// onlyBranch goes down from the top as long as there is only one way.
func (s *Scan) onlyBranch() string {
	children := s.children()
	at := ""
	for {
		next := slices.DeleteFunc(slices.Clone(children[at]), func(d string) bool { return !s.stats[d].seen })
		if len(next) != 1 || s.stats[next[0]].files != s.stats[at].files {
			return at
		}
		at = next[0]
	}
}

// tidy drops what is included twice. Everything is the same as no list at all.
func (p *proposer) tidy(include []string) []string {
	include = slices.Clone(include)
	slices.Sort(include)
	include = slices.Compact(include)
	if slices.Contains(include, "") {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(include), func(i string) bool { return below(i, include) })
}

func number(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
