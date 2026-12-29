package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kinryulabs/undisaster/internal/model"
)

var builtins fs.FS

// SetBuiltins registers the built-in recipes: every *.yaml file in fsys, named
// after its file. Call it before Load, LoadRecipe or Builtins.
func SetBuiltins(fsys fs.FS) { builtins = fsys }

func builtinFiles() (map[string]string, error) {
	files := map[string]string{}
	if builtins == nil {
		return files, nil
	}
	err := fs.WalkDir(builtins, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && path.Ext(p) == ".yaml" {
			files[strings.TrimSuffix(path.Base(p), ".yaml")] = p
		}
		return err
	})
	return files, err
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Builtins returns the built-in recipes for listing, sorted by name. Text still
// holds ${var}; numbers and durations given as ${var} are left at zero.
func Builtins() ([]*model.Recipe, error) {
	files, err := builtinFiles()
	if err != nil {
		return nil, err
	}
	var out []*model.Recipe
	for _, name := range sortedKeys(files) {
		data, err := fs.ReadFile(builtins, files[name])
		if err != nil {
			return nil, err
		}
		label := "built-in recipe " + name
		root, err := parse(data, label)
		if err != nil {
			return nil, err
		}
		r := &model.Recipe{}
		if err := decode(root, r, &walker{problems: &problems{file: label}, blank: true}); err != nil {
			return nil, err
		}
		if r.Name == "" {
			r.Name = name
		}
		if r.Name != name {
			return nil, fmt.Errorf("%s: its name is %q, which must match its file name", label, r.Name)
		}
		out = append(out, r)
	}
	return out, nil
}

// LoadRecipe reads a recipe, fills in vars and validates the result. ref is a
// built-in name, or a file (relative to baseDir) if it has a slash or a YAML suffix.
func LoadRecipe(ref, baseDir string, vars map[string]string) (*model.Recipe, error) {
	if ref == "" {
		return nil, errors.New("no recipe is named. Set recipe to a built-in name or to a file such as ./myapp.yaml")
	}
	var data []byte
	var label, fallback string
	if strings.Contains(ref, "/") || strings.HasSuffix(ref, ".yaml") || strings.HasSuffix(ref, ".yml") {
		file, err := resolvePath(ref, baseDir)
		if err != nil {
			return nil, err
		}
		if err := trusted(file, os.Geteuid(), os.Getenv("SUDO_UID")); err != nil {
			return nil, err
		}
		if data, err = os.ReadFile(file); err != nil {
			return nil, fmt.Errorf("cannot read the recipe file: %w. For a built-in recipe, write only its name", err)
		}
		label, fallback = file, strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	} else {
		files, err := builtinFiles()
		if err != nil {
			return nil, err
		}
		p, ok := files[ref]
		if !ok {
			return nil, fmt.Errorf("there is no built-in recipe called %q. The built-in ones are: %s. To use your own file, write its path, such as ./%s.yaml",
				ref, strings.Join(sortedKeys(files), ", "), ref)
		}
		if data, err = fs.ReadFile(builtins, p); err != nil {
			return nil, err
		}
		label, fallback = "built-in recipe "+ref, ref
	}
	return buildRecipe(data, label, fallback, vars)
}

func buildRecipe(data []byte, label, fallback string, vars map[string]string) (*model.Recipe, error) {
	root, err := parse(data, label)
	if err != nil {
		return nil, err
	}
	var decl struct {
		Vars map[string]model.Var `yaml:"vars"`
	}
	if n := child(root, "vars"); n != nil {
		only := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Line: n.Line, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: "vars"}, n}}
		if err := decode(only, &decl, &walker{problems: &problems{file: label}}); err != nil {
			return nil, err
		}
	}
	values, err := varValues(label, decl.Vars, vars)
	if err != nil {
		return nil, err
	}
	r := &model.Recipe{}
	w := &walker{problems: &problems{file: label}, subst: func(s string) (string, error) { return substitute(s, values) }}
	if err := decode(root, r, w); err != nil {
		return nil, err
	}
	if r.Name == "" {
		r.Name = fallback
	}
	p := &problems{file: label}
	validateRecipe(p, r)
	if err := p.err(); err != nil {
		return nil, err
	}
	return r, nil
}

var varName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func varValues(label string, decl map[string]model.Var, given map[string]string) (map[string]string, error) {
	p := &problems{file: label}
	values := map[string]string{}
	for _, name := range sortedKeys(decl) {
		v := decl[name]
		if !varName.MatchString(name) {
			p.add("the var name %q may only use letters, digits, _ and -, and must not start with a digit", name)
		}
		values[name] = v.Default
		if g := given[name]; g != "" {
			values[name] = g
		} else if _, set := given[name]; set && !v.Required {
			values[name] = ""
		} else if v.Required {
			help := ""
			if v.Help != "" {
				help = " (" + v.Help + ")"
			}
			p.add("this recipe needs a value for %q%s. Add it under vars in the drill, like\n  vars:\n    %s: ...", name, help, name)
		}
	}
	for _, name := range sortedKeys(given) {
		if _, ok := decl[name]; !ok {
			hint := "This recipe has no vars"
			if len(decl) > 0 {
				hint = suggest(name, sortedKeys(decl))
				hint = strings.Replace(hint, "The settings allowed here are", "Its vars are", 1)
			}
			p.add("the recipe has no var called %q. %s", name, hint)
		}
	}
	return values, p.err()
}

var placeholder = regexp.MustCompile(`\$\$\{|\$\{[^}]*\}?`)

func substitute(s string, values map[string]string) (string, error) {
	var errs []error
	out := placeholder.ReplaceAllStringFunc(s, func(m string) string {
		if m == "$${" {
			return "${"
		}
		name, closed := strings.CutSuffix(m[2:], "}")
		if !closed {
			errs = append(errs, errors.New("a ${ has no closing }. To get a literal ${, write $${"))
			return m
		}
		v, ok := values[name]
		if !ok {
			errs = append(errs, fmt.Errorf("${%s} is not one of the vars this recipe declares. Declare it under vars, or write $${%s} if the ${ should stay as it is", name, name))
		}
		return v
	})
	return out, errors.Join(errs...)
}

var (
	sha256Text = regexp.MustCompile(`^[0-9a-f]{64}$`)
	memoryText = regexp.MustCompile(`^[1-9][0-9]{0,6}[mg]$`)
)

var hostname = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// checkFields lists, per check type, the settings that mean something. Others are
// refused: an ignored "min" would let a check pass without testing what was asked.
var checkFields = map[string][]string{
	"files":       {"path", "min_files", "min_bytes", "newest", "sha256"},
	"file_types":  {"path", "min", "max_damaged"},
	"sqlite":      {"path", "query", "min", "newest"},
	"sql":         {"service", "query", "min", "newest"},
	"http":        {"http"},
	"exec":        {"service", "command", "show"},
	"files_match": {"service", "path", "query", "min", "root", "strip_prefix", "max_missing"},
}

// plainWord is what some people write behind a script, as its $0.
var plainWord = regexp.MustCompile(`^[\w-]+$`)

var shell, shellScript = regexp.MustCompile(`^(?:/.*/)?(?:sh|bash|dash|ash)$`), regexp.MustCompile(`^-[a-z]*c$`)

func validateRecipe(p *problems, r *model.Recipe) {
	if len(r.Checks) > 0 && !slices.ContainsFunc(r.Checks, func(c model.Check) bool { return c.Type != "file_types" || c.Min != nil }) {
		p.add("the checks would pass on an empty folder too. Give file_types a min, or add another check")
	}
	services := map[string]model.Service{}
	for _, s := range r.Services {
		services[s.Name] = s
	}
	seen := map[string]bool{}
	for i, s := range r.Services {
		where := fmt.Sprintf("service %q", s.Name)
		switch {
		case s.Name == "":
			where = fmt.Sprintf("service number %d", i+1)
			p.add("%s: it needs a name", where)
		case !hostname.MatchString(s.Name) || s.Name == "localhost":
			p.add("%s: the name is also its address, so use only a-z, 0-9 and - (not at the start or end), at most 63 characters, and not \"localhost\"", where)
		case seen[s.Name]:
			p.add("%s: two services have this name. Rename one", where)
		}
		seen[s.Name] = true
		validateService(p, where, s, services)
	}

	if r.Sample != nil {
		if len(r.Sample.Paths) == 0 {
			p.add("sample: it needs paths, the folders of which a part is enough")
		}
		for _, f := range slices.Concat(r.Sample.Paths, r.Sample.Listed) {
			inTree(p, "sample: path", f)
		}
		for _, k := range r.Sample.Keep {
			if k == "" || k == "." || k == ".." || strings.Contains(k, "/") {
				p.add("sample: keep holds names, not paths, got %q", k)
			}
		}
	}

	if len(r.Checks) == 0 {
		p.add("the recipe has no checks, so it would prove nothing. Add at least one under checks")
	}
	for i := range r.Checks {
		c := &r.Checks[i]
		where := fmt.Sprintf("check number %d", i+1)
		if c.Name != "" {
			where = fmt.Sprintf("check %q", c.Name)
		}
		validateCheck(p, where, c, services)
		if c.Name == "" {
			c.Name = strings.TrimSpace(c.Type + " check " + c.Service + c.Path)
		}
	}
}

func validateService(p *problems, where string, s model.Service, services map[string]model.Service) {
	if s.Image == "" || strings.HasPrefix(s.Image, "-") || strings.ContainsAny(s.Image, " \t\n") {
		p.add("%s: image must be a container image such as docker.io/library/postgres:16", where)
	}
	targets := map[string]bool{}
	for _, m := range s.Mounts {
		inTree(p, where+": mount from", m.From)
		if !path.IsAbs(m.To) || path.Clean(m.To) == "/" {
			p.add("%s: mount to must be a full folder path inside the container, such as /data, got %q", where, m.To)
		} else if targets[path.Clean(m.To)] {
			p.add("%s: two mounts go to %s", where, m.To)
		}
		targets[path.Clean(m.To)] = true
	}

	probes := 0
	if len(s.Ready.Exec) > 0 {
		probes++
		command(p, where+": ready exec", s.Ready.Exec)
	}
	if s.Ready.HTTP != nil {
		probes++
		validateHTTP(p, where+": ready", s.Ready.HTTP, services)
	}
	if probes > 1 {
		p.add("%s: ready has both exec and http. Keep one", where)
	}
	if probes == 0 {
		p.add("%s: it needs ready, with exec (a command that works once the service is up) or http (an address that answers). Without it, nobody would notice that it never started", where)
	}

	if l := s.Load; l != nil {
		if l.Engine != "postgres" && l.Engine != "mysql" {
			p.add("%s: load engine must be postgres or mysql (also for MariaDB), got %q", where, l.Engine)
		}
		inTree(p, where+": load dump", l.Dump)
		if l.Database == "" {
			p.add("%s: load needs database, the name of the database to load into", where)
		}
		if l.User == "" {
			p.add("%s: load needs user, the database user to load as", where)
		}
	}
	for _, argv := range s.Prepare {
		command(p, where+": prepare", argv)
	}
	for _, argv := range s.Setup {
		command(p, where+": setup", argv)
	}
	if s.Memory != "" && !memoryText.MatchString(s.Memory) {
		p.add("%s: memory must be a number with m or g, such as 512m or 4g, got %q", where, s.Memory)
	}
}

func validateCheck(p *problems, where string, c *model.Check, services map[string]model.Service) {
	allowed, ok := checkFields[c.Type]
	if !ok {
		p.add("%s: type must be one of files, file_types, sqlite, sql, http, exec or files_match, got %q", where, c.Type)
		return
	}
	v := reflect.ValueOf(*c)
	for i := range v.NumField() {
		tag := v.Type().Field(i).Tag.Get("yaml")
		if tag != "type" && tag != "name" && !v.Field(i).IsZero() && !slices.Contains(allowed, tag) {
			p.add("%s: %s does nothing in a %s check. Remove it, or change the type", where, tag, c.Type)
		}
	}
	if c.MinFiles < 0 || c.MinBytes < 0 || c.MaxMissing < 0 {
		p.add("%s: min_files, min_bytes and max_missing cannot be negative", where)
	}
	if c.MaxDamaged < 0 || c.MaxDamaged > 99 {
		p.add("%s: max_damaged is a percentage from 0 to 99", where)
	}
	if c.SHA256 = strings.ToLower(c.SHA256); c.SHA256 != "" && !sha256Text.MatchString(c.SHA256) {
		p.add("%s: sha256 must be the 64 digits that sha256sum prints", where)
	}
	if c.Query == "" && c.Type != "files" && c.Type != "file_types" {
		if c.Min != nil {
			p.add("%s: min needs a query whose result it can be compared with", where)
		}
		if c.Newest != 0 {
			p.add("%s: newest needs a query that returns a time", where)
		}
	}

	database := func() {
		if s, ok := service(p, where, c.Service, services); ok && s.Load == nil {
			p.add("%s: service %q has no load section, which is where the database name and user come from", where, c.Service)
		}
	}
	needQuery := func() {
		if strings.TrimSpace(c.Query) == "" {
			p.add("%s: a %s check needs a query", where, c.Type)
		}
	}
	switch c.Type {
	case "files", "file_types", "sqlite":
		inTree(p, where+": path", c.Path)
	case "sql":
		database()
		needQuery()
	case "http":
		if c.HTTP == nil {
			p.add("%s: an http check needs an http section with a url", where)
		} else {
			validateHTTP(p, where, c.HTTP, services)
		}
	case "exec":
		service(p, where, c.Service, services)
		command(p, where+": command", c.Command)
		if a := c.Command; len(a) > 3 && (len(a) > 4 || !plainWord.MatchString(a[3])) && shell.MatchString(a[0]) && shellScript.MatchString(a[1]) && !strings.Contains(a[2], "$") {
			p.add("%s: %s runs only %q and leaves out what follows. Write the whole command as one text", where, a[0], a[2])
		}
	case "files_match":
		needQuery()
		inTree(p, where+": root", c.Root)
		switch {
		case (c.Service == "") == (c.Path == ""):
			p.add("%s: set exactly one of service (a database service) or path (an SQLite file) to say where the query runs", where)
		case c.Service != "":
			database()
		default:
			inTree(p, where+": path", c.Path)
		}
	}
}

func service(p *problems, where, name string, services map[string]model.Service) (model.Service, bool) {
	s, ok := services[name]
	switch {
	case ok && name != "":
		return s, true
	case name == "":
		p.add("%s: it needs service, the name of one of the recipe's services", where)
	case len(services) == 0:
		p.add("%s: there is no service called %q, because the recipe has no services", where, name)
	default:
		p.add("%s: there is no service called %q. The recipe has: %s", where, name, strings.Join(sortedKeys(services), ", "))
	}
	return s, false
}

func command(p *problems, where string, argv []string) {
	if len(argv) == 0 || argv[0] == "" {
		p.add("%s: it needs a command, written as a list like [\"ls\", \"/data\"]", where)
	}
}

// inTree checks a path that is looked up inside the restored files.
func inTree(p *problems, where, s string) {
	if s == "" {
		p.add("%s is missing. Give a path inside the restored files", where)
	} else if slices.Contains(strings.Split(s, "/"), "..") {
		p.add("%s must stay inside the restored files, so it cannot contain \"..\", got %q", where, s)
	}
}

func validateHTTP(p *problems, where string, h *model.HTTPProbe, services map[string]model.Service) {
	u, err := url.Parse(h.URL)
	if h.URL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		p.add("%s: http url must look like http://SERVICE:PORT/path, where SERVICE is the name of a service in the recipe", where)
	} else {
		service(p, where+": http url", u.Hostname(), services)
	}
	if h.Status == 0 {
		h.Status = 200
	}
	if h.Status < 100 || h.Status > 599 {
		p.add("%s: http status must be a number like 200, got %d", where, h.Status)
	}
}
