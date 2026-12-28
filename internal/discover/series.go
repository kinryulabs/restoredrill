package discover

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/kinryulabs/undisaster/internal/source"
)

// A dump is one database dump, or a series of them that differ only by date.
type dump struct {
	key       string // see seriesKey
	firstDir  string
	firstBase string
	sameDir   bool
	sameBase  bool
	dated     bool // the name of one has a full date in it
	datedDir  bool // it is in a folder whose name is a date and nothing else
	newest    source.Entry
	count     int
	head      *header // nil until it has been looked into
	used      bool
	wasLeft   bool // too large to look into
}

// Files with these in their path come with a program, not from a backup job.
var programs = []string{"node_modules", "vendor", "site-packages", "dist-packages", "migrations", "migration", "testdata", "fixtures", ".git", "overlay2"}

func (s *Scan) addDump(e source.Entry, dir, base string) {
	parts := strings.Split(dir, "/")
	if strings.HasPrefix(dir, "usr/") || slices.ContainsFunc(parts, func(p string) bool { return slices.Contains(programs, p) }) {
		return
	}
	key := seriesKey(e.Path)
	d := s.dumps[key]
	if d == nil {
		if len(s.dumps) >= maxGroups {
			s.overflow = true
			return
		}
		d = &dump{key: key, firstDir: dir, firstBase: base, sameDir: true, sameBase: true, newest: e}
		s.dumps[key] = d
	}
	d.count++
	d.sameDir = d.sameDir && dir == d.firstDir
	d.sameBase = d.sameBase && base == d.firstBase
	d.dated = d.dated || undate(base).full
	d.datedDir = d.datedDir || slices.ContainsFunc(parts, func(p string) bool { return undate(p).whole() })
	if later(e, d.newest) {
		d.newest = e
	}
}

// remember keeps the path of a file that a pattern for dumps could find, whatever it is.
func (s *Scan) remember(p string) {
	if s.remembered >= maxNames {
		s.namesLost = true
		return
	}
	s.remembered++
	s.names[parent(p)] = append(s.names[parent(p)], path.Base(p))
}

var (
	date    = regexp.MustCompile(`(?:19|20)\d\d[-_.]?[01]\d[-_.]?[0-3]\d(?:[-_.T ]*[0-2]\d[-_.:h]?[0-5]\d(?:[-_.:m]?[0-5]\d)?(?:[-_.]?\d{3,9})?)?Z?|\b1[5-9]\d{8}\b`)
	weekday = regexp.MustCompile(`(?i)\b(?:mon|tue|wed|thu|fri|sat|sun|monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b`)
)

// undated is a name with its dates taken out, as a pattern.
type undated struct {
	loose string // * for a date
	tight string // [0-9] for each of its digits; for a day of the week, the letters it can have
	full  bool   // there was a date, and not only a day of the week
}

// whole tells whether the name was nothing but a date.
func (u undated) whole() bool { return u.full && u.loose == "*" }

func undate(name string) undated {
	// \b takes _ for a letter; most names of dumps do not.
	plain := strings.ReplaceAll(name, "_", "-")
	at := date.FindAllStringIndex(plain, -1)
	full := len(at) > 0
	if !full {
		at = weekday.FindAllStringIndex(plain, -1)
	}
	var loose, tight strings.Builder
	last := 0
	for _, m := range at {
		between := globEscape.Replace(name[last:m[0]])
		loose.WriteString(between + "*")
		tight.WriteString(between)
		if full {
			tight.WriteString(digit.ReplaceAllString(globEscape.Replace(name[m[0]:m[1]]), "[0-9]"))
		} else {
			tight.WriteString(anyDay(name[m[0]:m[1]]))
		}
		last = m[1]
	}
	rest := globEscape.Replace(name[last:])
	return undated{loose.String() + rest, tight.String() + rest, full}
}

var digit = regexp.MustCompile(`\d`)

// anyDay is a pattern for the days of the week, written as day is.
func anyDay(day string) string {
	pattern := "[mtwfs][aehoru][deintu]"
	if len(day) > 3 {
		pattern = "[mtwfs]*day"
	}
	switch {
	case day == strings.ToUpper(day):
		return strings.ToUpper(pattern)
	case day[:1] == strings.ToUpper(day[:1]):
		return "[MTWFS]" + strings.TrimPrefix(pattern, "[mtwfs]")
	}
	return pattern
}

var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// seriesKey is the same for all dumps that differ only by date.
func seriesKey(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = undate(part).loose
	}
	return strings.Join(parts, "/")
}

// place says where a dump is, as it goes into a config.
type place struct {
	dir, name string
	include   string // what to restore: the file itself, or a folder when tomorrow's dump will have another name
	note      string // which files a pattern finds
	clash     string // set when every pattern also finds this file, which is something else
}

func (w place) path() string { return path.Join(w.dir, w.name) }

// varies tells which part of the path will be another tomorrow.
func (d *dump) varies() (dir, name bool) { return !d.sameDir || d.datedDir, d.dated || !d.sameBase }

// places lists the ways to write where a dump is, the most readable first.
func (d *dump) places() []place {
	dirVaries, nameVaries := d.varies()
	if !dirVaries && !nameVaries {
		return []place{{dir: d.firstDir, name: d.firstBase, include: path.Join(d.firstDir, d.firstBase)}}
	}
	// Next to a pattern everything is read as one.
	build := func(form func(undated) string) place {
		at := parent(d.newest.Path)
		w := place{dir: globEscape.Replace(at), name: globEscape.Replace(path.Base(d.newest.Path)), include: at}
		if nameVaries {
			w.name = form(undate(path.Base(d.newest.Path)))
		}
		if dirVaries {
			parts := strings.Split(at, "/")
			var fixed []string
			varies := false
			for i, p := range parts {
				parts[i] = form(undate(p))
				if varies = varies || parts[i] != globEscape.Replace(p); !varies {
					fixed = append(fixed, p)
				}
			}
			w.dir, w.include = strings.Join(parts, "/"), strings.Join(fixed, "/")
		}
		return w
	}
	loose, tight := build(func(u undated) string { return u.loose }), build(func(u undated) string { return u.tight })
	if strings.HasSuffix(loose.name, "*") { // it would find files that are not even dumps
		return []place{tight}
	}
	return []place{loose, tight}
}

// place picks a way to write where a dump is that finds no file outside its own series,
// which could be newer and hide that this one has stopped. across is for recipes that
// look the name up with find, where * also stands for slashes.
func (s *Scan) place(d *dump, across bool) place {
	all := d.places()
	dir, name := d.varies()
	if !dir && !name {
		return all[0]
	}
	if across && dir {
		// That recipe picks the newest folder first, whether the dump is in it or not.
		all = all[len(all)-1:]
	}
	own := func(p string) bool { return seriesKey(p) == d.key }
	return s.firstClear(all, own, d.newest.Path, d.count, across)
}

func (s *Scan) firstClear(all []place, own func(string) bool, newest string, count int, across bool) place {
	clash := ""
	for _, w := range all {
		found := s.stranger(w, own, across)
		if found == "" && !finds(strings.Split(w.path(), "/"), newest) {
			found = "nothing, not even " + s.show(newest) // cannot be, but would make a useless drill
		}
		if found != "" {
			if clash == "" {
				clash = found
			}
			continue
		}
		files := "1 file"
		if count != 1 {
			files = number(int64(count)) + " files"
		}
		w.note = "The newest file that fits the pattern of the dump is used. Now it fits " + files + ", the last of them " + s.show(newest) + "."
		if strings.Contains(w.path(), "*") {
			w.note += " Keep other databases' dumps from getting a name that fits."
		}
		if clash != "" {
			w.note += " It is this strict because " + clash + " is something else."
		}
		return w
	}
	w := all[0]
	w.clash = clash
	return w
}

// stranger returns a file that w finds and that is not one of its own.
func (s *Scan) stranger(w place, own func(string) bool, across bool) string {
	if s.namesLost {
		return "one of the many files that were not compared"
	}
	parts := strings.Split(w.path(), "/")
	dirs := parts[:len(parts)-1]
	var anywhere *regexp.Regexp
	if across && strings.Contains(w.name, "*") {
		anywhere = acrossSlashes(w.name)
	}
	found := ""
	take := func(p string) {
		if !own(p) && (found == "" || p < found) {
			found = p
		}
	}
	for dir, names := range s.names {
		at := split(dir)
		direct := len(at) == len(dirs) && findsAll(dirs, at)
		if direct {
			for _, n := range names {
				if findsPart(parts[len(parts)-1], n) {
					take(path.Join(dir, n))
				}
			}
		}
		if anywhere != nil && len(at) >= len(dirs) && findsAll(dirs, at[:len(dirs)]) {
			for _, n := range names {
				if anywhere.MatchString(path.Join(strings.Join(at[len(dirs):], "/"), n)) {
					take(path.Join(dir, n))
				}
			}
		}
	}
	// A link can lead anywhere. One to a file counts as that name; one to a folder, as all
	// that is asked for in it.
	for _, l := range s.links {
		at := strings.Split(l, "/")
		if len(at) <= len(parts) && findsAll(parts[:len(at)], at) {
			take(l)
		}
	}
	if found == "" {
		return ""
	}
	return s.show(found)
}

func split(dir string) []string {
	if dir == "" {
		return nil
	}
	return strings.Split(dir, "/")
}

func finds(pattern []string, p string) bool {
	at := strings.Split(p, "/")
	return len(at) == len(pattern) && findsAll(pattern, at)
}

func findsAll(pattern, at []string) bool {
	for i, p := range pattern {
		if !findsPart(p, at[i]) {
			return false
		}
	}
	return true
}

// findsPart follows check.Resolve: a name as it is, or as a pattern, for which hidden
// files have to be asked for. Resolve prefers the first; here either counts.
func findsPart(pattern, name string) bool {
	if pattern == name {
		return true
	}
	if strings.HasPrefix(name, ".") && !strings.HasPrefix(pattern, ".") {
		return false
	}
	ok, _ := path.Match(pattern, name)
	return ok
}

// acrossSlashes turns a pattern into what find -path makes of it.
func acrossSlashes(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\' && i+1 < len(pattern):
			i++
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		case c == '*':
			b.WriteString(".*")
		case c == '[': // only the plain sets that undate writes
			end := i + strings.IndexByte(pattern[i:], ']')
			b.WriteString(pattern[i : end+1])
			i = end
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	b.WriteString(`$`)
	return regexp.MustCompile(b.String())
}
