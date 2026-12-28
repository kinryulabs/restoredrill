package discover

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/kinryulabs/undisaster/internal/model"
)

// A Backup is one source with the drills proposed for it.
type Backup struct {
	Title  string // what it is, for a comment
	Label  string // tells its drills from those of others with the same name
	Source model.SourceSpec
	// Notes on the values in Source, by setting.
	SourceNotes map[string]string
	MaxAge      string
	MaxAgeNote  string
	Drills      []Drill
	Notes       []string
}

const intro = `# undisaster: https://github.com/kinryulabs/undisaster
# Written by "undisaster init" after a look at the backup.
#
# FILL-IN  only you know this. The drill is not run until you have written it.
# CHECK    a guess or a default. Compare it with your live server.
#
# More settings of a recipe: undisaster recipes NAME
# All other settings: https://github.com/kinryulabs/undisaster/blob/main/docs/config.md

`

const outro = `
# notify:
#   - ntfy: https://ntfy.sh/your-long-random-topic
`

// Write makes the config file, and gives the drills in backups their final names.
func Write(backups []Backup) ([]byte, error) {
	name(backups)
	var b bytes.Buffer
	b.WriteString(intro)
	b.WriteString("drills:\n")
	for i, k := range backups {
		if i > 0 {
			b.WriteString("\n")
		}
		comment(&b, k.Title)
		for _, n := range k.Notes {
			comment(&b, n)
		}
		for _, d := range k.Drills {
			b.WriteString("\n")
			comment(&b, strings.ToUpper(d.Title[:1])+d.Title[1:])
			for _, n := range d.Notes {
				comment(&b, n)
			}
			var item bytes.Buffer
			enc := yaml.NewEncoder(&item)
			enc.SetIndent(2)
			if err := enc.Encode(&yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{k.drill(d)}}); err != nil {
				return nil, err
			}
			for _, line := range strings.Split(strings.TrimSpace(item.String()), "\n") {
				b.WriteString("  " + line + "\n")
			}
		}
	}
	b.WriteString(outro)
	return []byte(visible(b.String())), nil
}

func (k *Backup) drill(d Drill) *yaml.Node {
	out := mapping()
	put(out, "name", d.Name, "")
	put(out, "every", "7d", "")
	put(out, "max_age", k.MaxAge, k.MaxAgeNote)

	src := mapping()
	s := k.Source
	for _, kv := range [][2]string{{"type", s.Type}, {"repo", s.Repo}, {"password_file", s.PasswordFile}, {"password_command", s.PasswordCommand},
		{"env_file", s.EnvFile}, {"host", s.Host}, {"path", s.Path}} {
		if kv[1] != "" {
			put(src, kv[0], kv[1], k.SourceNotes[kv[0]])
		}
	}
	if len(s.Tags) > 0 {
		list(src, "tags", s.Tags, k.SourceNotes["tags"])
	}
	if len(d.Include) > 0 {
		var paths []string
		for _, i := range d.Include {
			if s.Type == "restic" {
				i = "/" + i
			}
			paths = append(paths, i)
		}
		list(src, "include", paths, "")
	}
	out.Content = append(out.Content, text("source"), src)

	put(out, "recipe", d.Recipe, "")
	vars := mapping()
	for _, v := range d.Vars {
		put(vars, v.Name, v.Value, v.Note)
	}
	out.Content = append(out.Content, text("vars"), vars)
	return out
}

func mapping() *yaml.Node { return &yaml.Node{Kind: yaml.MappingNode} }

// text is a value that stays text, and shows every character it is made of.
func text(s string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		n.Style = yaml.DoubleQuotedStyle
	}
	return n
}

func put(m *yaml.Node, key, value, note string) {
	v := text(value)
	if note != "" {
		v.LineComment = "# " + Clean(note)
	}
	m.Content = append(m.Content, text(key), v)
}

func list(m *yaml.Node, key string, values []string, note string) {
	seq := &yaml.Node{Kind: yaml.SequenceNode}
	for _, v := range values {
		seq.Content = append(seq.Content, text(v))
	}
	if note != "" {
		seq.Content[0].LineComment = "# " + Clean(note)
	}
	m.Content = append(m.Content, text(key), seq)
}

// visible writes characters that would not show, or would reorder a line, as escapes.
// They only occur between double quotes: text puts them there, and Clean drops them.
func visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			fmt.Fprintf(&b, `\U%08X`, r)
		}
	}
	return b.String()
}

// Clean makes text with names from a backup fit for one line of a comment or a terminal.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

func comment(b *bytes.Buffer, s string) {
	const width = 92
	line := "  #"
	for _, word := range strings.Fields(Clean(s)) {
		if len(line)+1+len(word) > width && line != "  #" {
			b.WriteString(line + "\n")
			line = "  #"
		}
		line += " " + word
	}
	b.WriteString(line + "\n")
}

// slug is s in the letters a drill's name may have.
func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	out := b.String()
	return strings.TrimRight(out[:min(len(out), 40)], "-")
}

// name gives every drill a name of its own.
func name(backups []Backup) {
	wanted := map[string]int{}
	for _, k := range backups {
		for _, d := range k.Drills {
			wanted[slug(d.Name)]++
		}
	}
	var taken []string
	for _, k := range backups {
		for i := range k.Drills {
			d := &k.Drills[i]
			n := slug(d.Name)
			if n == "" {
				n = "backup"
			}
			if label := slug(k.Label); wanted[slug(d.Name)] > 1 && label != "" {
				n = label + "-" + n
			}
			base := n
			for j := 2; slices.Contains(taken, n); j++ {
				n = base + "-" + strconv.Itoa(j)
			}
			taken = append(taken, n)
			d.Name = n
		}
	}
}

// MaxAge proposes a max_age from the times of the snapshots, newest first.
func MaxAge(times []time.Time) (age, note string) {
	// Two shortly after each other belong to the same night.
	var gaps []time.Duration
	last := time.Time{}
	for _, t := range times {
		if last.IsZero() {
			last = t
		} else if gap := last.Sub(t); gap >= 30*time.Minute {
			gaps = append(gaps, gap)
			last = t
		}
		// Older ones have been thinned out, and say little.
		if len(gaps) == 7 {
			break
		}
	}
	if len(gaps) == 0 {
		return "2d", checkThis + "a little more than the time between two backups"
	}
	slices.Sort(gaps)
	usual := gaps[len(gaps)/2]
	const day = 24 * time.Hour
	switch hours := int((usual + 30*time.Minute) / time.Hour); {
	case usual <= 12*time.Hour:
		return "1d", fmt.Sprintf("backups were %s apart", plural(hours, "hour"))
	case usual <= 36*time.Hour:
		return "2d", "backups were a day apart"
	default:
		days := int((usual + day/2) / day)
		return strconv.Itoa(days+days/4+1) + "d", fmt.Sprintf("backups were %s apart", plural(days, "day"))
	}
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}
