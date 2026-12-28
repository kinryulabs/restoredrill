// Package discover looks at the list of files in a backup and works out which apps are in
// it, for "undisaster init". It proposes; what it cannot know it marks as such.
package discover

import (
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kinryulabs/undisaster/internal/source"
)

// marks are the files and folders by which an app is known. Each is noted at the folder
// that would be the app's own.
type marks uint32

const (
	vaultDB marks = 1 << iota
	vaultKey
	cloudConfig  // config/config.php
	cloudProgram // occ, custom_apps
	cloudData    // .ocdata, .ncdata, appdata_*
	gitRepos     // git/repositories
	gitConfig    // gitea/conf/app.ini
	gitDB        // gitea/gitea.db
	paperOriginals
	paperRest // documents/thumbnails or documents/archive
	paperDB   // data/db.sqlite3
	immichDump
	immichMark // a .immich file in one of its folders
	rawPostgres
	rawMySQL
	hasData // folders of these names; which of them exist is only asked for a known app
	hasUpload
	hasLibrary
	hasProfile
)

var folderMarks = map[string]marks{"data": hasData, "upload": hasUpload, "library": hasLibrary, "profile": hasProfile}

// Bounds on what is remembered, however many files the backup holds.
const (
	maxMarked = 100_000
	maxGroups = 5_000
	maxStats  = 50_000
)

// Scan takes in the list of files of one snapshot.
type Scan struct {
	at       time.Time // of the snapshot
	absolute bool      // paths started with a slash, as they do in restic
	marked   map[string]marks
	dumps    map[string]*dump
	immich   map[string]source.Entry // newest of Immich's own dumps, by its folder
	configs  map[string]cloudSettings
	stats    map[string]*stat
	overflow bool
}

type stat struct {
	files, bytes int64
	newest       time.Time
	seen         bool // it is in the backup
}

// NewScan prepares for the files of a snapshot made at a time. roots are the folders
// that were backed up. absolute says that paths belong below /.
func NewScan(at time.Time, absolute bool, roots []string) *Scan {
	s := &Scan{at: at, absolute: absolute, marked: map[string]marks{}, dumps: map[string]*dump{},
		immich: map[string]source.Entry{}, configs: map[string]cloudSettings{}, stats: map[string]*stat{}}
	s.stats[""] = &stat{}
	for _, r := range roots[:min(len(roots), maxStats)] {
		s.stats[rel(r)] = &stat{}
	}
	return s
}

func rel(p string) string {
	if p = strings.Trim(path.Clean("/"+p), "/"); p == "." {
		return ""
	}
	return p
}

// parent is the folder p is in; "" is the top.
func parent(p string) string {
	if d := path.Dir(p); d != "." {
		return d
	}
	return ""
}

func (s *Scan) mark(dir string, m marks) {
	_, ok := s.marked[dir]
	if !ok && m&^(hasData|hasUpload|hasLibrary|hasProfile) == 0 && len(s.marked) >= maxMarked/2 {
		return // common names, which must not crowd out the telling ones
	}
	if !ok && len(s.marked) >= maxMarked {
		s.overflow = true
		return
	}
	s.marked[dir] |= m
}

// Add takes in one entry.
func (s *Scan) Add(e source.Entry) {
	dir, base := parent(e.Path), path.Base(e.Path)
	s.count(e, dir)
	up := path.Base(dir) // "." at the top
	switch e.Type {
	case "dir":
		switch {
		case folderMarks[base] != 0:
			s.mark(dir, folderMarks[base])
		case base == "custom_apps":
			s.mark(dir, cloudProgram)
		case strings.HasPrefix(base, "appdata_"):
			s.mark(dir, cloudData)
		case base == "repositories" && up == "git":
			s.mark(parent(dir), gitRepos)
		case base == "originals" && up == "documents":
			s.mark(parent(dir), paperOriginals)
		case (base == "thumbnails" || base == "archive") && up == "documents":
			s.mark(parent(dir), paperRest)
		}
	case "file":
		switch {
		case base == "db.sqlite3":
			s.mark(dir, vaultDB)
			if up == "data" {
				s.mark(parent(dir), paperDB)
			}
		case strings.HasPrefix(base, "rsa_key."):
			s.mark(dir, vaultKey)
		case base == "config.php" && up == "config":
			s.mark(parent(dir), cloudConfig)
		case base == "occ":
			s.mark(dir, cloudProgram)
		case base == ".ocdata" || base == ".ncdata":
			s.mark(dir, cloudData)
		case base == "app.ini" && up == "conf" && path.Base(parent(dir)) == "gitea":
			s.mark(parent(parent(dir)), gitConfig)
		case base == "gitea.db" && up == "gitea":
			s.mark(parent(dir), gitDB)
		case base == ".immich":
			s.mark(parent(dir), immichMark)
		case base == "pg_control" && up == "global":
			s.mark(parent(dir), rawPostgres)
		case base == "ibdata1":
			s.mark(dir, rawMySQL)
		case up == "backups" && immichName.MatchString(base):
			x := parent(dir)
			s.mark(x, immichDump)
			if old, ok := s.immich[x]; s.marked[x]&immichDump != 0 && (!ok || later(e, old)) {
				s.immich[x] = e
			}
		case dumpName.MatchString(base):
			s.addDump(e, dir, base)
		}
	}
}

var (
	immichName = regexp.MustCompile(`^immich-db-backup-.*\.sql(\.gz)?$`)
	dumpName   = regexp.MustCompile(`(?i)\.(sql|psql|dump|pgdump|archive)([-_.]?[\d][-_.\dTZ]*)?(\.(gz|bz2|xz|zst))?$`)
)

func later(a, b source.Entry) bool {
	return a.ModTime.After(b.ModTime) || a.ModTime.Equal(b.ModTime) && a.Path > b.Path
}

// count adds a file to every folder it is in. Deep folders are counted while there is room.
func (s *Scan) count(e source.Entry, dir string) {
	if e.Type != "file" {
		if e.Type == "dir" {
			s.stat(e.Path)
			if st := s.stats[e.Path]; st != nil {
				st.seen = true
			}
		}
		return
	}
	if st := s.stats[e.Path]; st != nil { // a file that was named to be backed up
		st.seen = true
		st.add(e)
	}
	for d := dir; ; d = parent(d) {
		if st := s.stats[d]; st != nil {
			st.add(e)
		}
		if d == "" {
			return
		}
	}
}

func (st *stat) add(e source.Entry) {
	st.files++
	st.bytes += e.Size
	if e.ModTime.After(st.newest) {
		st.newest = e.ModTime
	}
}

func (s *Scan) stat(dir string) {
	depth := strings.Count(dir, "/")
	if s.stats[dir] == nil && (depth < 2 && len(s.stats) < 2*maxStats || depth < 5 && len(s.stats) < maxStats) {
		s.stats[dir] = &stat{}
	}
}

// Files is how many files the snapshot holds, and Newest when the last of them changed.
func (s *Scan) Files() int64      { return s.stats[""].files }
func (s *Scan) Newest() time.Time { return s.stats[""].newest }

// writable tells whether p can stand in a config and still mean the same file.
func writable(p string) bool { return utf8.ValidString(p) && !strings.ContainsRune(p, utf8.RuneError) }

// A dump is one database dump, or a series of them that differ only by date.
type dump struct {
	pattern        string // of the whole path, with * for dates
	dirs, base     string // the same for the folder and for the name
	firstDir       string
	firstBase      string
	sameDir        bool
	sameBase       bool
	dated          bool // the name has a full date in it
	newest         source.Entry
	count          int
	head           *header // nil until it has been looked into
	used           bool
	wasLeft        bool // too large to look into
	datedDir       bool
	tightenPattern bool
}

// Files with these in their path come with a program, not from a backup job.
var programs = []string{"node_modules", "vendor", "site-packages", "dist-packages", "migrations", "migration", "testdata", "fixtures", ".git", "overlay2"}

func (s *Scan) addDump(e source.Entry, dir, base string) {
	parts := strings.Split(dir, "/")
	if strings.HasPrefix(dir, "usr/") || slices.ContainsFunc(parts, func(p string) bool { return slices.Contains(programs, p) }) {
		return
	}
	datedDir := false
	for i, p := range parts {
		var whole bool
		parts[i], _, whole = undate(p)
		datedDir = datedDir || whole
	}
	name, dated, _ := undate(base)
	dirs := strings.Join(parts, "/")
	key := dirs + "/" + name
	d := s.dumps[key]
	if d == nil {
		if len(s.dumps) >= maxGroups {
			s.overflow = true
			return
		}
		d = &dump{pattern: key, dirs: dirs, base: name, firstDir: dir, firstBase: base, sameDir: true, sameBase: true, dated: dated, datedDir: datedDir, newest: e}
		s.dumps[key] = d
	}
	d.count++
	d.sameDir = d.sameDir && dir == d.firstDir
	d.sameBase = d.sameBase && base == d.firstBase
	if later(e, d.newest) {
		d.newest = e
	}
}

var (
	date    = regexp.MustCompile(`(?:19|20)\d\d[-_.]?[01]\d[-_.]?[0-3]\d(?:[-_.T ]*[0-2]\d[-_.:h]?[0-5]\d(?:[-_.:m]?[0-5]\d)?(?:[-_.]?\d{3,9})?)?Z?|\b1[5-9]\d{8}\b`)
	weekday = regexp.MustCompile(`(?i)\b(?:mon|tue|wed|thu|fri|sat|sun|monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b`)
)

// undate puts * for the dates in a name and escapes the rest. full says that there was a
// date rather than only a day of the week, and whole that the name was nothing else.
func undate(name string) (pattern string, full, whole bool) {
	// \b takes _ for a letter; most names of dumps do not.
	plain := strings.ReplaceAll(name, "_", "-")
	at := date.FindAllStringIndex(plain, -1)
	full = len(at) > 0
	if !full {
		at = weekday.FindAllStringIndex(plain, -1)
	}
	var b strings.Builder
	last := 0
	for _, m := range at {
		b.WriteString(globEscape.Replace(name[last:m[0]]))
		b.WriteString("*")
		last = m[1]
	}
	b.WriteString(globEscape.Replace(name[last:]))
	return b.String(), full, full && b.String() == "*"
}

var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// where returns the dump's folder and name as they go into a config, and what to restore
// to have it: the file itself, or a folder when tomorrow's dump will have another name.
func (d *dump) where() (dir, name, include string) {
	dir, name = d.firstDir, d.firstBase
	if !d.sameDir || d.datedDir {
		dir = d.dirs
	}
	if d.dated || !d.sameBase {
		name = d.base
		if d.tightenPattern {
			name = strings.Replace(name, "*", "[0-9]*", 1)
		}
	}
	if dir != d.firstDir { // a pattern, so the rest has to be one too
		if name == d.firstBase {
			name = globEscape.Replace(name)
		}
		var fixed []string
		first := strings.Split(d.firstDir, "/")
		for i, p := range strings.Split(d.dirs, "/") {
			if p != globEscape.Replace(first[i]) {
				break
			}
			fixed = append(fixed, first[i])
		}
		return dir, name, strings.Join(fixed, "/")
	}
	if name != d.firstBase {
		// dir is a plain path, but next to a pattern it is read as one.
		return globEscape.Replace(dir), name, d.firstDir
	}
	return dir, name, path.Join(d.firstDir, d.firstBase)
}

// claimed lists the folders in which an app keeps what its users gave it, or its own
// program. Dumps and apps in there are not separate ones.
func (s *Scan) claimed() []string {
	var out []string
	for x, m := range s.marked {
		add := func(names ...string) {
			for _, n := range names {
				out = append(out, path.Join(x, n))
			}
		}
		if m&cloudData != 0 && x != "" {
			out = append(out, x)
		}
		if m&cloudConfig != 0 && m&cloudProgram != 0 {
			add("apps", "custom_apps", "3rdparty", "core", "lib", "data")
		}
		if m&gitRepos != 0 {
			add("git", "gitea")
		}
		if m&(immichDump|immichMark) != 0 {
			add("upload", "library", "profile", "thumbs", "encoded-video", "backups")
		}
		if m&paperOriginals != 0 {
			add("documents")
		}
		if isVault(m) {
			add("attachments", "sends", "icon_cache")
		}
	}
	slices.Sort(out)
	return out
}

func isVault(m marks) bool { return m&vaultDB != 0 && m&vaultKey != 0 }

// within tells whether p is one of dirs or in one of them.
func within(p string, dirs []string) bool {
	return slices.ContainsFunc(dirs, func(d string) bool { return d == "" || p == d || strings.HasPrefix(p, d+"/") })
}

func below(p string, dirs []string) bool {
	return slices.ContainsFunc(dirs, func(d string) bool { return p != d && within(p, []string{d}) })
}

// Peek lists the files whose contents would tell more: the settings of what may be a
// Nextcloud, and the newest dump of each kind. none is larger than each, and all together
// not than total.
func (s *Scan) Peek(each, total int64) []source.Entry {
	if each == 0 {
		each, total = math.MaxInt64, math.MaxInt64
	}
	claimed := s.claimed()
	var out []source.Entry
	for x, m := range s.marked {
		if m&cloudConfig != 0 && !below(x, claimed) && writable(x) && len(out) < 50 {
			out = append(out, source.Entry{Path: path.Join(x, "config/config.php"), Type: "file"})
		}
	}
	var dumps []*dump
	for key, d := range s.dumps {
		if within(d.newest.Path, claimed) {
			delete(s.dumps, key)
		} else if d.newest.Size > 0 && writable(d.newest.Path) {
			dumps = append(dumps, d)
		}
	}
	slices.SortFunc(dumps, func(a, b *dump) int {
		if a.newest.Size != b.newest.Size {
			return int(min(max(b.newest.Size-a.newest.Size, -1), 1))
		}
		return strings.Compare(a.pattern, b.pattern)
	})
	const most = 100
	n := 0
	for _, d := range dumps {
		if d.newest.Size > each || d.newest.Size > total || n >= most {
			d.wasLeft = d.newest.Size > each || d.newest.Size > total
			continue
		}
		n++
		total -= d.newest.Size
		out = append(out, d.newest)
	}
	slices.SortFunc(out, func(a, b source.Entry) int { return strings.Compare(a.Path, b.Path) })
	return out
}
