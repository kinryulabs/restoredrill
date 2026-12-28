package discover

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/source"
)

// amount is how much there is of something.
type amount struct{ files, bytes int64 }

func (a *amount) add(b amount) { a.files += b.files; a.bytes += b.bytes }

func (a amount) String() string { return files(a.files) + ", " + disk.Text(a.bytes) }

// loose is what lies directly in a folder: series by their pattern, and what there was no
// room to name. Dumps are not among them.
type loose struct {
	series map[string]*amount
	name   map[string]string // of one file in each
	more   amount
	raw    []source.Entry // not yet put into series, which takes time
}

const (
	maxRaw    = 1_000
	maxSeries = 300
	maxLoose  = 20_000 // folders for which it is kept
)

// Checksums say nothing of their own.
var checksum = regexp.MustCompile(`(?i)\.(?:md5|sha1|sha256|sha512)(?:sums?)?$|^(?:md5|sha1|sha256|sha512)sums?(?:\.txt)?$`)

func (l *loose) add(e source.Entry, telling bool) {
	if len(l.raw) >= maxRaw {
		if !telling {
			l.more.add(amount{1, e.Size}) // it can still turn out to be of interest
			return
		}
		l.sort()
	}
	l.raw = append(l.raw, e)
}

func (l *loose) sort() {
	if l.series == nil {
		l.series, l.name = map[string]*amount{}, map[string]string{}
	}
	for _, e := range l.raw {
		base := path.Base(e.Path)
		if checksum.MatchString(base) {
			continue
		}
		key := undate(base).loose
		if l.series[key] == nil {
			if len(l.series) >= maxSeries {
				l.more.add(amount{1, e.Size})
				continue
			}
			l.series[key], l.name[key] = &amount{}, base
		}
		l.series[key].add(amount{1, e.Size})
	}
	l.raw = nil
}

type leftItem struct {
	text string
	amount
}

// largest writes the items, the largest first.
func (p *proposer) largest(most int, items []leftItem) string {
	slices.SortStableFunc(items, func(a, b leftItem) int { return cmp.Compare(b.bytes, a.bytes) })
	var text []string
	for _, i := range items {
		text = append(text, i.text+" ("+i.String()+")")
	}
	return p.atMost(most, text)
}

// leftOver names the largest folders that no drill looks at, and the files next to dumps.
// A folder that is only restored because tomorrow's dump has another name is not looked at
// as a whole.
func (p *proposer) leftOver() {
	covered := slices.Clone(p.covered)
	series := map[string]bool{} // of dumps that are used
	for _, d := range p.drills {
		covered = append(covered, d.Include...)
		if d.dump != nil {
			series[d.dump.key] = true
			covered = append(covered, d.dump.newest.Path)
		}
	}
	if slices.Contains(covered, "") {
		return
	}
	known := map[string]bool{} // the folders on the way to something covered
	note := func(dir string) {
		for ; !known[dir]; dir = parent(dir) {
			known[dir] = true
		}
	}
	for _, c := range covered {
		note(parent(c))
	}
	besideDumps := map[string]bool{}
	for dir, names := range p.names {
		for _, n := range names {
			if !strings.HasSuffix(n, "/") && series[p.key(path.Join(dir, n))] {
				note(dir)
				besideDumps[dir] = true
				break
			}
		}
	}

	children := p.children()
	var rest, beside []leftItem
	folders := map[string]*amount{} // next to dumps, by series
	single := map[string]*amount{}
	sum := func(to map[string]*amount, key string, a amount) {
		if to[key] == nil {
			to[key] = &amount{}
		}
		to[key].add(a)
	}
	inDumps := func(dir string) bool {
		for d := dir; d != ""; d = parent(d) {
			if besideDumps[parent(d)] {
				return true
			}
		}
		return false
	}
	var walk func(string)
	walk = func(dir string) {
		st := p.stats[dir]
		if st.files == 0 || within(dir, covered) {
			return
		}
		if !known[dir] {
			if a := (amount{st.files, st.bytes}); inDumps(dir) {
				sum(folders, seriesKey(dir), a)
			} else {
				rest = append(rest, leftItem{p.show(dir), a})
			}
			return
		}
		for _, c := range children[dir] {
			walk(c)
		}
		l := p.loose[dir]
		if l == nil {
			return
		}
		l.sort()
		if besideDumps[dir] {
			for _, key := range slices.Sorted(maps.Keys(l.series)) {
				if p.wasDump[p.key(path.Join(dir, l.name[key]))] { // a .backup
					continue
				}
				sum(single, path.Join(seriesKey(dir), key), *l.series[key])
			}
			if l.more.files > 0 {
				beside = append(beside, leftItem{"others in " + p.show(dir), l.more})
			}
			return
		}
		all := l.more
		for _, a := range l.series {
			all.add(*a)
		}
		if all.files > 0 {
			rest = append(rest, leftItem{"files directly in " + p.show(dir), all})
		}
	}
	walk("")
	for _, key := range slices.Sorted(maps.Keys(single)) {
		beside = append(beside, leftItem{p.show(unescape.Replace(key)), *single[key]})
	}
	for _, key := range slices.Sorted(maps.Keys(folders)) {
		beside = append(beside, leftItem{"the folder " + p.show(unescape.Replace(key)), *folders[key]})
	}
	if len(beside) > 0 {
		p.say("Next to dumps, but in no drill: %s. If there are dumps among them: a drill needs each as one file, plain or packed with gzip, bzip2, xz or zstd. "+
			"Encrypted ones, zip, lz4 and tar files, and folders written by pg_dump or mongodump cannot be tested.", p.largest(15, beside))
	}
	if len(rest) > 0 {
		p.say("In the backup, but in no drill: %s. For plain folders there is the recipe files.", p.largest(5, rest))
	}
	if p.overflow {
		p.say("The backup holds so much that not everything was looked at.")
	}
}

var unescape = strings.NewReplacer(`\\`, `\`, `\*`, `*`, `\?`, `?`, `\[`, `[`)

func files(n int64) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%s files", number(n))
}
