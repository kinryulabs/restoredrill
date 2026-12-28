package discover

import (
	"cmp"
	"context"
	"database/sql"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/kinryulabs/undisaster/internal/disk"
)

const (
	maxMedia = 200_000 // files of a kind that Jellyfin plays, of which the names are kept
	maxItems = 20_000  // what is read from its database
)

var mediaName = regexp.MustCompile(`(?i)\.(?:mkv|mp4|m4v|avi|mov|ts|m2ts|webm|mpe?g|wmv|flv|iso|mp3|flac|m4a|m4b|ogg|opus|wav|wma|aac|epub|pdf|cbz|cbr)$`)

// library is one of Jellyfin's folders with films or music, as it sees them itself.
type library struct {
	path  string
	items []string // files in it, without the path
}

func jellyfinLibraries(ctx context.Context, db *sql.DB) (out []library, all bool) {
	list := func(query string) (paths []string) {
		rows, err := db.QueryContext(ctx, query, maxItems)
		if err != nil {
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if rows.Scan(&p) != nil {
				return nil
			}
			paths = append(paths, p)
		}
		if rows.Err() != nil {
			return nil
		}
		return paths
	}
	folders := list(`SELECT Path FROM BaseItems WHERE Type = 'MediaBrowser.Controller.Entities.Folder' AND typeof(Path) = 'text'
		AND Path LIKE '/_%' AND length(Path) < 1000 ORDER BY length(Path) LIMIT ?`)
	for _, f := range folders { // the shortest first, so what is in a library comes after it
		f = path.Clean(f)
		if !slices.ContainsFunc(out, func(l library) bool { return within(f, []string{l.path}) }) && len(out) < 100 {
			out = append(out, library{path: f})
		}
	}
	items := list(`SELECT Path FROM BaseItems WHERE NOT IsFolder AND NOT IsVirtualItem AND MediaType IN ('Video', 'Audio', 'Book')
		AND typeof(Path) = 'text' AND length(Path) < 4000 ORDER BY Id LIMIT ?`)
	all = true
	for _, i := range items {
		n := slices.IndexFunc(out, func(l library) bool { return strings.HasPrefix(i, l.path+"/") })
		if n < 0 {
			all = false
			continue
		}
		out[n].items = append(out[n].items, i[len(out[n].path)+1:])
	}
	return slices.DeleteFunc(out, func(l library) bool { return len(l.items) == 0 }), all
}

// inBackup finds the folder that a library is in the backup: the only one with nine of ten
// of its files. Fewer than two files prove nothing, as many a film has the same name.
func (s *Scan) inBackup(l library) string {
	if s.mediaLost || len(l.items) < 2 {
		return ""
	}
	hits := map[string]int{}
	for _, i := range l.items {
		for _, dir := range s.media[path.Base(i)] {
			if root, ok := strings.CutSuffix("/"+dir+"/"+path.Base(i), "/"+i); ok && root != "" {
				hits[root[1:]]++
			}
		}
	}
	best := ""
	for root, n := range hits {
		if n*10 < len(l.items)*9 {
			continue
		}
		if best != "" {
			return "" // a copy
		}
		best = root
	}
	return best
}

// jellyfinMedia finds the one folder to compare with the database, and what Jellyfin calls
// it: a library, or what holds all of them in both places. each lists the libraries, as
// that folder can hold other things too.
func (s *Scan) jellyfinMedia(libraries []library) (dir, seen string, each []string) {
	for i, l := range libraries {
		at := s.inBackup(l)
		if at == "" {
			return "", "", nil
		}
		each = append(each, at)
		if i == 0 {
			dir, seen = at, l.path
			continue
		}
		for !within(l.path, []string{seen}) {
			if path.Base(dir) != path.Base(seen) || parent(dir) == "" || path.Dir(seen) == "/" {
				return "", "", nil
			}
			dir, seen = parent(dir), path.Dir(seen)
		}
		if at != dir+strings.TrimPrefix(l.path, seen) {
			return "", "", nil
		}
	}
	return dir, seen, each
}

func (p *proposer) jellyfin(x string) {
	m := p.marked[x]
	d := p.newDrill("jellyfin", "jellyfin", x)
	db := cmp.Or(p.sqlite[path.Join(x, "data/jellyfin.db")], &database{})
	switch {
	case m&filmConfig == 0 && p.marked[parent(x)]&filmOther != 0:
		p.onlyFiles(d, x, "This is a Jellyfin with its files in another layout than in its official image, which the recipe jellyfin needs, so this only looks at the files.")
		return
	case m&filmOld != 0 && db.app != "jellyfin":
		p.onlyFiles(d, x, "This looks like a Jellyfin older than 10.11, which the recipe jellyfin does not know, so this only looks at the files.")
		return
	}
	for _, f := range []struct {
		m    marks
		name string
	}{{filmConfig, "config/system.xml"}, {filmDB, "data/jellyfin.db"}} {
		if m&f.m == 0 {
			d.note("%s is not in the backup, so this drill will fail.", p.show(path.Join(x, f.name)))
		}
	}
	d.set("config", at(x), "")
	p.version(d, "version", liveVersion)
	dir, seen, each := "", "", []string(nil)
	if db.allMedia {
		dir, seen, each = p.jellyfinMedia(db.libraries)
	}
	if dir == "" || !writable(dir) || !writable(seen) || within(dir, []string{x}) || within(x, []string{dir}) {
		d.note("The films and music themselves are not looked at: it could not be proven which folder of the backup holds them, apart from Jellyfin's own. If there is one, set media to it, and media_path to what Jellyfin calls it.")
	} else {
		d.set("media", dir, "nearly all files that its database names are in there")
		d.set("media_path", seen, "from its database")
		d.Include = append(d.Include, each...)
		var names []string
		var size int64
		for _, e := range each {
			names = append(names, p.show(e))
			if st := p.stats[e]; st != nil {
				size += st.bytes
			}
		}
		d.note("Every drill restores all of %s, %s. If that is too much, delete media and media_path, and that folder under include: then only Jellyfin itself is tested.", p.few(names), disk.Text(size))
	}
	p.add(d)
}
