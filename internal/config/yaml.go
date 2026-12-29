package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kinryulabs/undisaster/internal/model"
)

var durationType = reflect.TypeFor[model.Duration]()

// problems collects everything wrong with a file, so it can be fixed in one go.
type problems struct {
	file string
	errs []error
}

func (p *problems) add(format string, a ...any) {
	p.errs = append(p.errs, fmt.Errorf("%s: %w", p.file, fmt.Errorf(format, a...)))
}

func (p *problems) line(n *yaml.Node, format string, a ...any) {
	p.add("line %d: %w", n.Line, fmt.Errorf(format, a...))
}

func (p *problems) err() error { return errors.Join(p.errs...) }

var yamlLine = regexp.MustCompile(`^yaml: (line \d+: )?`)

// parse returns the top-level mapping of a file holding exactly one YAML document.
func parse(data []byte, file string) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc, extra yaml.Node
	err := dec.Decode(&doc)
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: the file is empty", file)
	}
	if err == nil {
		if err = dec.Decode(&extra); err == nil {
			return nil, fmt.Errorf("%s: line %d: there must be only one document in the file. Remove the \"---\" line and what follows it", file, extra.Line)
		}
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil {
		m := yamlLine.FindStringSubmatch(err.Error())
		where := ""
		if m != nil {
			where = m[1]
		}
		hint := ""
		if bytes.Contains(data, []byte("${")) {
			hint = ". Inside { } or [ ], a ${...} needs quotes around it"
		}
		return nil, fmt.Errorf("%s: %sthis is not valid YAML (%s). Check the indentation, colons and quotes around there%s",
			file, where, yamlLine.ReplaceAllString(err.Error(), ""), hint)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: line %d: expected settings written as \"name: value\"", file, root.Line)
	}
	return root, nil
}

// walker checks a node tree against the type it will be decoded into. yaml.v3 has
// a strict mode, but its messages name Go types and give no line for bad durations.
type walker struct {
	*problems
	// subst rewrites a scalar's text. nil leaves all text alone.
	subst func(string) (string, error)
	// blank drops number and duration settings that still hold ${...}, for listing.
	blank bool
	done  map[*yaml.Node]bool
}

func (w *walker) walk(n *yaml.Node, t reflect.Type, key string) {
	if n.Kind == yaml.AliasNode {
		w.line(n, "%s: YAML aliases (*name) are not supported here. Write the value out in full", key)
		return
	}
	if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == durationType:
		w.number(n, key, func() error {
			var d model.Duration
			if d.UnmarshalText([]byte(n.Value)) != nil {
				return fmt.Errorf("%s must be a length of time such as 7d, 36h or 10m, got %q", key, n.Value)
			}
			return nil
		})
	case t.Kind() == reflect.Struct:
		w.structure(n, t, key)
	case t.Kind() == reflect.Map:
		if n.Kind != yaml.MappingNode {
			w.line(n, "%s must be a group of indented \"name: value\" lines", key)
			return
		}
		w.pairs(n, func(k, v *yaml.Node) { w.walk(v, t.Elem(), key+"."+k.Value) })
	case t.Kind() == reflect.Slice:
		if n.Kind != yaml.SequenceNode {
			w.line(n, "%s must be a list, with each item on its own line starting with \"- \", or written like [one, two]", key)
			return
		}
		for _, item := range n.Content {
			if item.Kind == yaml.ScalarNode && item.Tag == "!!null" {
				w.line(item, "%s has an empty item. Fill it in or remove it", key)
				continue
			}
			w.walk(item, t.Elem(), key)
		}
	case t.Kind() == reflect.String:
		if n.Kind != yaml.ScalarNode {
			w.line(n, "%s must be a single piece of text. If it starts with { or [, put quotes around it", key)
			return
		}
		if w.replace(n, key) {
			// Keep "", "123" and "true" as the text they are.
			n.Tag, n.Style = "!!str", yaml.DoubleQuotedStyle
		}
	case t.Kind() == reflect.Bool:
		w.number(n, key, func() error {
			var b bool
			if n.Decode(&b) != nil {
				return fmt.Errorf("%s must be true or false, got %q", key, n.Value)
			}
			return nil
		})
	default:
		w.number(n, key, func() error {
			// yaml.v3 would quietly cut 1.5 down to 1.
			v, err := strconv.ParseInt(n.Value, 10, t.Bits())
			if err != nil {
				return fmt.Errorf("%s must be a whole number, got %q", key, n.Value)
			}
			n.Value, n.Tag, n.Style = strconv.FormatInt(v, 10), "", 0
			return nil
		})
	}
}

// number handles scalars that are not text: after substitution the value is typed
// afresh, and an empty one counts as not set.
func (w *walker) number(n *yaml.Node, key string, check func() error) {
	if n.Kind != yaml.ScalarNode {
		w.line(n, "%s must be a single value", key)
		return
	}
	if w.blank && strings.Contains(n.Value, "${") {
		n.Value, n.Tag, n.Style = "", "!!null", 0
		return
	}
	changed := w.replace(n, key)
	if changed && strings.TrimSpace(n.Value) == "" {
		n.Value, n.Tag, n.Style = "", "!!null", 0
		return
	}
	if changed {
		n.Tag, n.Style = "", 0
	}
	if err := check(); err != nil {
		w.line(n, "%w", err)
	}
}

func (w *walker) replace(n *yaml.Node, key string) bool {
	if w.subst == nil || w.done[n] {
		return false
	}
	w.done[n] = true
	out, err := w.subst(n.Value)
	if err != nil {
		w.line(n, "%s: %w", key, err)
		return false
	}
	if out == n.Value {
		return false
	}
	n.Value = out
	return true
}

func (w *walker) pairs(n *yaml.Node, visit func(k, v *yaml.Node)) {
	seen := map[string]int{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			w.line(k, "a setting name must be plain text")
			continue
		}
		if first, dup := seen[k.Value]; dup {
			w.line(k, "%q is set twice (first on line %d). Remove one of them", k.Value, first)
			continue
		}
		seen[k.Value] = k.Line
		visit(k, v)
	}
}

func (w *walker) structure(n *yaml.Node, t reflect.Type, key string) {
	where := ""
	if key != "" {
		where = " in " + key
	}
	if n.Kind != yaml.MappingNode {
		w.line(n, "%s must be a group of indented \"name: value\" lines", key)
		return
	}
	fields := map[string]reflect.Type{}
	var names []string
	for i := range t.NumField() {
		if tag := t.Field(i).Tag.Get("yaml"); tag != "-" {
			fields[tag] = t.Field(i).Type
			names = append(names, tag)
		}
	}
	w.pairs(n, func(k, v *yaml.Node) {
		ft, ok := fields[k.Value]
		if !ok {
			w.line(k, "unknown setting %q%s. %s", k.Value, where, suggest(k.Value, names))
			return
		}
		// Var declarations are what substitution reads from, not a place it applies to.
		if t == reflect.TypeFor[model.Recipe]() && k.Value == "vars" {
			sub := *w
			sub.subst, sub.blank = nil, false
			sub.walk(v, ft, k.Value)
			return
		}
		if (t == reflect.TypeFor[model.Check]() || t == reflect.TypeFor[model.HTTPProbe]()) && v.Kind == yaml.ScalarNode && v.Tag == "!!null" && !w.done[v] {
			w.line(k, "%s is empty, so it checks nothing. Fill it in or remove it", k.Value)
			return
		}
		w.walk(v, ft, k.Value)
	})
}

func suggest(got string, known []string) string {
	best, dist := "", 3
	for _, k := range known {
		if d := distance(strings.ToLower(got), k); d < dist && d < len(k) {
			best, dist = k, d
		}
	}
	if best != "" {
		return fmt.Sprintf("Did you mean %q?", best)
	}
	return "The settings allowed here are: " + strings.Join(known, ", ")
}

// distance is the number of single-letter edits between a and b.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		prev := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := prev
			if a[i] != b[j] {
				cost++
			}
			prev = row[j+1]
			row[j+1] = min(cost, row[j]+1, row[j+1]+1)
		}
	}
	return row[len(b)]
}

// decode checks the tree and then fills out, which must be a pointer to a struct.
func decode(root *yaml.Node, out any, w *walker) error {
	w.done = map[*yaml.Node]bool{}
	w.walk(root, reflect.TypeOf(out).Elem(), "")
	if err := w.err(); err != nil {
		return err
	}
	if err := root.Decode(out); err != nil {
		return fmt.Errorf("%s: %s", w.file, yamlLine.ReplaceAllString(err.Error(), ""))
	}
	return nil
}

func child(n *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}
