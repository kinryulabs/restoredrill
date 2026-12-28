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
	maxNames  = 300_000
	maxLinks  = 100_000
)

// Scan takes in the list of files of one snapshot.
type Scan struct {
	at          time.Time // of the snapshot
	absolute    bool      // paths started with a slash, as they do in restic
	marked      map[string]marks
	dumps       map[string]*dump
	immich      map[string]source.Entry // newest of Immich's own dumps, by its folder
	immichCount map[string]int
	configs     map[string]cloudSettings
	stats       map[string]*stat
	overflow    bool

	names      map[string][]string // of all files named like dumps, by folder
	remembered int
	namesLost  bool     // there were more
	links      []string // the first maxLinks symbolic links

	open []*folder // the folders that lead to the present entry, from the top
	kept int       // folders in stats that are there because of what is next to them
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
		immich: map[string]source.Entry{}, immichCount: map[string]int{}, configs: map[string]cloudSettings{}, stats: map[string]*stat{}, names: map[string][]string{}}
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
	if m&^(hasData|hasUpload|hasLibrary|hasProfile) != 0 {
		s.telling()
	}
}

// Add takes in one entry.
func (s *Scan) Add(e source.Entry) {
	dir, base := parent(e.Path), path.Base(e.Path)
	s.count(e, dir)
	up := path.Base(dir) // "." at the top
	switch e.Type {
	case "dir":
		if dumpName.MatchString(base) {
			s.remember(e.Path, "/")
		}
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
	case "symlink":
		if len(s.links) < maxLinks {
			s.links = append(s.links, e.Path)
		}
	case "file":
		if dumpName.MatchString(base) {
			s.remember(e.Path, "")
		}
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
			if s.marked[x]&immichDump != 0 {
				s.immichCount[x]++
			}
			if old, ok := s.immich[x]; s.marked[x]&immichDump != 0 && (!ok || later(e, old)) {
				s.immich[x] = e
			}
		case dumpName.MatchString(base):
			s.addDump(e, dir, base)
			s.telling()
		}
	}
}

var (
	immichName = regexp.MustCompile(`^immich-db-backup-\d.*\.sql(\.gz)?$`)
	dumpName   = regexp.MustCompile(`(?i)\.(sql|psql|dump|pgdump|archive)([-_.]?[\d][-_.\dTZ]*)?(\.(gz|bz2|xz|zst))?$`)
)

func later(a, b source.Entry) bool {
	return a.ModTime.After(b.ModTime) || a.ModTime.Equal(b.ModTime) && a.Path > b.Path
}

// count adds a file to every folder it is in. Deep folders are counted while there is room.
func (s *Scan) count(e source.Entry, dir string) {
	s.follow(e, dir)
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

// folder is one whose contents are still coming in. Once they are, its subfolders are
// forgotten again, unless there is something in it that may get a drill: then the others
// have to be named as left out.
type folder struct {
	path    string
	stat    stat
	below   []folder
	lost    bool // there were more below, with no stat
	telling bool
}

const maxBelow = 2_000

// follow keeps account of the folders on the way to e. A listing goes through one folder
// after the other.
func (s *Scan) follow(e source.Entry, dir string) {
	if len(s.open) == 0 {
		s.open = []*folder{{}}
	}
	for len(s.open) > 1 && !within(dir, []string{s.open[len(s.open)-1].path}) {
		s.leave()
	}
	switch top := s.open[len(s.open)-1]; e.Type {
	case "dir":
		s.open = append(s.open, &folder{path: e.Path})
	case "file":
		top.stat.add(e)
	}
}

// telling notes that the present folder holds something that may get a drill.
func (s *Scan) telling() { s.open[len(s.open)-1].telling = true }

func (s *Scan) leave() {
	f := s.open[len(s.open)-1]
	s.open = s.open[:len(s.open)-1]
	if f.telling {
		s.overflow = s.overflow || f.lost
		for _, b := range f.below {
			if s.stats[b.path] == nil && s.kept < maxStats {
				s.kept++
				st := b.stat
				st.seen = true
				s.stats[b.path] = &st
			}
		}
	}
	if len(s.open) == 0 {
		return
	}
	up := s.open[len(s.open)-1]
	up.telling = up.telling || f.telling
	up.stat.files += f.stat.files
	up.stat.bytes += f.stat.bytes
	if f.stat.newest.After(up.stat.newest) {
		up.stat.newest = f.stat.newest
	}
	switch {
	case f.stat.files == 0:
	case len(up.below) < maxBelow || f.telling:
		up.below = append(up.below, folder{path: f.path, stat: f.stat})
	case s.stats[f.path] == nil:
		up.lost = true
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
		return strings.Compare(a.key, b.key)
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
