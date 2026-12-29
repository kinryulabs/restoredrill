package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/recipes"
)

const tiny = "checks: [{type: files, path: x}]\n"

func useBuiltins(t *testing.T, files map[string]string) {
	t.Helper()
	fsys := fstest.MapFS{}
	for name, text := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(text)}
	}
	old := builtins
	SetBuiltins(fsys)
	t.Cleanup(func() { builtins = old })
}

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func wantErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one with %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error lacks %q:\n%v", p, err)
		}
	}
}

func TestLoadDefaultsAndPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	useBuiltins(t, map[string]string{"tiny.yaml": tiny})
	dir := t.TempDir()
	write(t, dir, "own.yaml", tiny)
	c, err := Load(write(t, dir, "c.yaml", `
drills:
  - name: photos
    max_age: 2d
    source: {type: dir, path: backups/photos, include: [2024]}
    recipe: tiny
  - name: app-2
    every: 2d
    timeout: 5m
    max_age: 36h
    source:
      type: restic
      repo: ~/repo
      password_file: pw
      env_file: ~/env
      include: [/srv/app]
    recipe: ./own.yaml
  - name: cloud
    max_age: 2d
    source: {type: restic, repo: "s3:s3.example.com/bucket", password_file: /etc/pw}
    recipe: own.yaml
notify:
  - ntfy: https://ntfy.example.com/topic
  - {on: always, command: [./tell.sh, ok]}
  - command: [mail]
`))
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, ".local/state/undisaster")
	for _, tc := range [][2]string{
		{c.StateDir, state},
		{c.WorkDir, state + "/work"},
		{c.Drills[0].Source.Path, dir + "/backups/photos"},
		{c.Drills[1].Source.Repo, home + "/repo"},
		{c.Drills[1].Source.PasswordFile, dir + "/pw"},
		{c.Drills[1].Source.EnvFile, home + "/env"},
		{c.Drills[2].Source.Repo, "s3:s3.example.com/bucket"},
		{c.Drills[0].Loaded.Name, "tiny"},
		{c.Drills[1].Loaded.Name, "own"},
		{c.Notify[0].On, "failure"},
		{c.Notify[1].On, "always"},
		{c.Notify[1].Command[0], dir + "/tell.sh"},
		{c.Notify[2].Command[0], "mail"},
	} {
		if tc[0] != tc[1] {
			t.Errorf("got %q, want %q", tc[0], tc[1])
		}
	}
	if d := c.Drills[0]; d.Every.D() != 7*24*time.Hour || d.Timeout.D() != time.Hour || d.MaxAge.D() != 48*time.Hour {
		t.Errorf("wrong defaults: %+v", d)
	}
	if d := c.Drills[1]; d.Every.D() != 48*time.Hour || d.Timeout.D() != 5*time.Minute || d.MaxAge.D() != 36*time.Hour {
		t.Errorf("settings not kept: %+v", d)
	}
}

func TestLoadErrors(t *testing.T) {
	useBuiltins(t, map[string]string{"tiny.yaml": tiny})
	const src = "source: {type: dir, path: /b}, recipe: tiny"
	drill := func(s string) string { return "drills:\n  - {name: a, max_age: 2d, " + s + "}\n" }
	for name, tc := range map[string]struct {
		yaml string
		want []string
	}{
		"empty":            {"", []string{"file is empty"}},
		"comment only":     {"# hi\n", []string{"file is empty"}},
		"null document":    {"---\n", []string{"name: value"}},
		"not a mapping":    {"- a\n", []string{"line 1", "name: value"}},
		"bad syntax":       {"drills:\n  - name: a\n bad\n", []string{"line", "not valid YAML"}},
		"unquoted var":     {"a: {b: ${c}}\n", []string{"needs quotes"}},
		"two documents":    {drill(src) + "---\na: 1\n", []string{"only one document"}},
		"unknown key":      {"drills:\n  - name: a\n    recipee: tiny\n", []string{"line 3", `"recipee"`, `Did you mean "recipe"`}},
		"far unknown key":  {"zzzzzz: 1\n", []string{"line 1", "allowed here are", "state_dir"}},
		"duplicate key":    {"engine: podman\nengine: docker\n", []string{"line 2", "set twice", "line 1"}},
		"alias":            {"state_dir: &x /a\nwork_dir: *x\n", []string{"line 2", "aliases"}},
		"bad duration":     {drill("every: weekly, " + src), []string{"line 2", "every", "7d", `"weekly"`}},
		"bare number":      {drill("every: 7, " + src), []string{"every", "7d"}},
		"list for text":    {"state_dir: [a]\n", []string{"state_dir", "single piece of text"}},
		"text for list":    {drill("source: {type: dir, path: /b, include: x}, recipe: tiny"), []string{"include must be a list"}},
		"empty item":       {drill("source: {type: dir, path: /b, include: [~]}, recipe: tiny"), []string{"include has an empty item"}},
		"text for group":   {drill("source: /b, recipe: tiny"), []string{"source must be a group"}},
		"no drills":        {"engine: podman\n", []string{"no drills"}},
		"engine":           {"engine: lxc\n" + drill(src), []string{"podman or docker", "lxc"}},
		"no max_age":       {"drills: [{name: a, " + src + "}]\n", []string{`drill "a"`, "needs max_age", "max_age: 2d"}},
		"zero max_age":     {"drills: [{name: a, max_age: 0, " + src + "}]\n", []string{"needs max_age"}},
		"no name":          {"drills: [{" + src + "}]\n", []string{"drill number 1", "name"}},
		"bad name":         {"drills: [{name: My App, " + src + "}]\n", []string{"small letters"}},
		"same name":        {"drills: [{name: a, " + src + "}, {name: a, " + src + "}]\n", []string{"two drills"}},
		"no source type":   {drill("source: {path: /b}, recipe: tiny"), []string{"it needs a type"}},
		"bad source type":  {drill("source: {type: borg}, recipe: tiny"), []string{"borg"}},
		"dir no path":      {drill("source: {type: dir}, recipe: tiny"), []string{"needs path"}},
		"dir with repo":    {drill("source: {type: dir, path: /b, repo: /r}, recipe: tiny"), []string{"only for type restic"}},
		"dir include up":   {drill("source: {type: dir, path: /b, include: [../x]}, recipe: tiny"), []string{"inside the backup folder"}},
		"restic empty":     {drill("source: {type: restic}, recipe: tiny"), []string{"needs repo", "password_file"}},
		"restic url":       {drill("source: {type: restic, repo: 'https://h/r', password_file: p}, recipe: tiny"), []string{"rest:"}},
		"repo typo":        {drill("source: {type: restic, repo: 'Rest:https://h/r', password_file: p}, recipe: tiny"), []string{"rest:"}},
		"restic include":   {drill("source: {type: restic, repo: /r, password_file: p, include: [data]}, recipe: tiny"), []string{"full paths"}},
		"restic path":      {drill("source: {type: restic, repo: /r, password_file: p, path: data}, recipe: tiny"), []string{"full path"}},
		"other home":       {drill("source: {type: dir, path: ~bob/x}, recipe: tiny"), []string{"only ~/"}},
		"no recipe":        {drill("source: {type: dir, path: /b}"), []string{"no recipe"}},
		"missing recipe":   {drill("source: {type: dir, path: /b}, recipe: nope"), []string{`"nope"`, "tiny", "./nope.yaml"}},
		"recipe var":       {drill(src + ", vars: {x: 1}"), []string{`"x"`, "no vars"}},
		"work in backup":   {"work_dir: /b/w\n" + drill(src), []string{"inside the backup"}},
		"backup in work":   {"work_dir: /\nstate_dir: /s\n" + drill(src), []string{"where things get deleted"}},
		"state in repo":    {"state_dir: /r/s\nwork_dir: /w\n" + drill("source: {type: restic, repo: /r, password_file: p}, recipe: tiny"), []string{"state_dir", "inside the backup"}},
		"notify none":      {drill(src) + "notify: [{on: always}]\n", []string{"notify number 1", "exactly one"}},
		"notify two":       {drill(src) + "notify: [{ntfy: 'https://h/t', command: [x]}]\n", []string{"exactly one", "has 2"}},
		"notify on":        {drill(src) + "notify: [{on: never, command: [x]}]\n", []string{"failure or always"}},
		"notify command":   {drill(src) + "notify: [{command: []}]\n", []string{"needs a command"}},
		"notify no token":  {drill(src) + "notify: [{telegram: 5}, {gotify: 'https://h'}]\n", []string{"number 1: it needs token_file", "number 2: it needs token_file"}},
		"notify token":     {drill(src) + "notify: [{webhook: 'https://h', token_file: t}]\n", []string{"token_file is only for"}},
		"notify chat":      {drill(src) + "notify: [{telegram: my chat, token_file: t}]\n", []string{"number of a chat"}},
		"notify not mail":  {drill(src) + "notify: [{ntfy: 'https://h/t', user: u}]\n", []string{"only for email"}},
		"notify no smtp":   {drill(src) + "notify: [{email: me@example.org, from: a@example.org}]\n", []string{"it needs smtp"}},
		"notify smtp url":  {drill(src) + "notify: [{email: me@example.org, from: a@example.org, smtp: 'smtps://h:465'}]\n", []string{"it needs smtp"}},
		"notify password":  {drill(src) + "notify: [{email: me@example.org, smtp: 'h:587', user: a@example.org}]\n", []string{"go together"}},
		"notify no from":   {drill(src) + "notify: [{email: me@example.org, smtp: 'h:587', user: a, password_file: p}]\n", []string{"it needs from"}},
		"notify addresses": {drill(src) + "notify: [{email: me, smtp: 'h:587', from: you}]\n", []string{"email must be", "from must be"}},
		"several at once":  {"engine: lxc\ndrills: [{name: a}]\n", []string{"engine", "it needs a type", "no recipe"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(write(t, t.TempDir(), "c.yaml", tc.yaml))
			wantErr(t, err, tc.want...)
		})
	}
	_, err := Load(filepath.Join(t.TempDir(), "none.yaml"))
	wantErr(t, err, "no config file")
	old := write(t, t.TempDir(), "restoredrill.yaml", "drills: []\n")
	_, err = Load(filepath.Join(filepath.Dir(old), "undisaster.yaml"))
	wantErr(t, err, "Rename it")
}

func TestNotifyAddressIsNotRepeated(t *testing.T) {
	useBuiltins(t, map[string]string{"tiny.yaml": tiny})
	_, err := Load(write(t, t.TempDir(), "c.yaml", "drills: [{name: a, max_age: 2d, source: {type: dir, path: /b}, recipe: tiny}]\nnotify: [{webhook: h.example/s3cret}]\n"))
	wantErr(t, err, "webhook", "https://")
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("address leaked: %v", err)
	}
}

func TestNotifyTargets(t *testing.T) {
	useBuiltins(t, map[string]string{"tiny.yaml": tiny})
	dir := t.TempDir()
	c, err := Load(write(t, dir, "c.yaml", `
drills: [{name: a, max_age: 2d, source: {type: dir, path: /b}, recipe: tiny}]
notify:
  - {telegram: -1001234567890, token_file: tg}
  - {telegram: "@channel", token_file: /etc/tg}
  - {gotify: "https://gotify.example.org", token_file: g}
  - {discord: "https://discord.example.org/api/webhooks/1/x"}
  - {slack: "https://slack.example.org/services/T/B", token_file: s}
  - {ntfy: "https://ntfy.example.org/t", token_file: n}
  - {email: "a@example.org, b@example.org", smtp: "mail.example.org:587", user: u@example.org, password_file: p}
  - {email: a@example.org, from: "Backups <b@example.org>", smtp: "localhost:25"}
`))
	if err != nil {
		t.Fatal(err)
	}
	n := c.Notify
	for _, tc := range [][2]string{
		{n[0].Telegram, "-1001234567890"},
		{n[0].TokenFile, dir + "/tg"},
		{n[1].TokenFile, "/etc/tg"},
		{n[6].PasswordFile, dir + "/p"},
		{n[6].From, "u@example.org"},
		{n[7].From, "Backups <b@example.org>"},
	} {
		if tc[0] != tc[1] {
			t.Errorf("got %q, want %q", tc[0], tc[1])
		}
	}
}

const full = `
description: "${title}"
vars:
  title: {help: words, default: "literal ${nothing}"}
  image: {required: true, help: the image}
  password: {default: ""}
  n: {default: "5"}
  code: {default: "204"}
  wait: {default: 2m}
  age: {}
services:
  - name: db
    image: ${image}
    env: {PASS: "${password}", KEEP: "$${HOME}", PORT: 5432, FLAG: true}
    user: ${n}
    mounts: [{from: "/srv/${n}/*", to: /data}]
    ready: {exec: [pg_isready], timeout: "${wait}"}
    load: {engine: postgres, dump: "db-*.sql", database: app, user: app, password: "${password}"}
    setup: [[echo, "${password}"]]
checks:
  - {type: files, name: f, path: x, min_files: "${n}", min_bytes: "${n}", newest: "${age}"}
  - {type: sql, name: s, service: db, query: "select 1", min: "${n}", newest: "${wait}"}
  - {type: http, name: h, http: {url: "http://db:80/", status: "${code}"}}
  - {type: files_match, name: m, service: db, query: q, root: r, min: "${n}", max_missing: "${n}"}
  - {type: exec, service: db, command: ["true"]}
`

func TestSubstitution(t *testing.T) {
	useBuiltins(t, map[string]string{"recipes/full.yaml": full})
	nasty := "a\"}\n- evil: [${image}] # ' $${x}"
	r, err := LoadRecipe("full", "", map[string]string{"image": "pg:16", "password": nasty, "n": "123"})
	if err != nil {
		t.Fatal(err)
	}
	s := r.Services[0]
	for _, tc := range [][2]string{
		{r.Name, "full"},
		{r.Description, "literal ${nothing}"},
		{s.Image, "pg:16"},
		{s.Env["PASS"], nasty},
		{s.Load.Password, nasty},
		{s.Setup[0][1], nasty},
		{s.Env["KEEP"], "${HOME}"},
		{s.Env["PORT"], "5432"},
		{s.Env["FLAG"], "true"},
		{s.User, "123"},
		{s.Mounts[0].From, "/srv/123/*"},
		{r.Checks[4].Name, "exec check db"},
	} {
		if tc[0] != tc[1] {
			t.Errorf("got %q, want %q", tc[0], tc[1])
		}
	}
	c := r.Checks
	if s.Ready.Timeout.D() != 2*time.Minute || c[0].MinFiles != 123 || c[0].MinBytes != 123 || c[0].Newest != 0 ||
		*c[1].Min != 123 || c[1].Newest.D() != 2*time.Minute || c[2].HTTP.Status != 204 || c[3].MaxMissing != 123 {
		t.Errorf("typed values wrong: %+v", r)
	}
}

// Text that YAML would read as another type has to arrive as it was written.
func TestTextStaysText(t *testing.T) {
	useBuiltins(t, map[string]string{"r.yaml": "vars: {v: {}}\ndescription: ${v}\n" + tiny})
	for _, v := range []string{"", "null", "~", "true", "123", "0x10", "1.10", "2024-01-01", " pad ", "[a]", "{a: b}", "*x", "!!int 3", "a: b", "- a", "ünï\n\tx"} {
		r, err := LoadRecipe("r", "", map[string]string{"v": v})
		if err != nil || r.Description != v {
			t.Errorf("%q became %q (%v)", v, r.Description, err)
		}
	}
}

func TestRecipeErrors(t *testing.T) {
	const db = "services: [{name: db, image: i, ready: {exec: [x]}, load: {engine: mysql, dump: d, database: a, user: u}}, {name: web, image: i, ready: {exec: [x]}}]\n"
	svc := func(s string) string {
		return "services: [{name: a, image: i, ready: {exec: [x]}, " + s + "}]\n" + tiny
	}
	check := func(s string) string { return db + "checks: [{" + s + "}]\n" }
	for name, tc := range map[string]struct {
		yaml string
		vars map[string]string
		want []string
	}{
		"no checks":          {"name: x\n", nil, []string{"no checks"}},
		"unknown key":        {"checks:\n  - type: files\n    paht: x\n", nil, []string{"line 3", `Did you mean "path"`}},
		"unknown var":        {"description: ${oops}\n" + tiny, nil, []string{"line 1", "${oops}", "$${oops}"}},
		"unclosed":           {"description: 'a ${oops'\n" + tiny, nil, []string{"no closing }"}},
		"missing var":        {"vars: {a: {required: true, help: the thing}}\n" + tiny, nil, []string{`"a"`, "the thing"}},
		"empty required var": {"vars: {a: {required: true}}\n" + tiny, map[string]string{"a": ""}, []string{`"a"`}},
		"undeclared var":     {"vars: {folder: {}}\n" + tiny, map[string]string{"foldr": "x"}, []string{`Did you mean "folder"`}},
		"bad var name":       {"vars: {'a b': {}}\n" + tiny, nil, []string{"a b"}},
		"number does not fit": {"vars: {n: {}}\nchecks: [{type: files, path: x, min_files: '${n}'}]\n", map[string]string{"n": "lots"},
			[]string{`min_files must be a whole number, got "lots"`}},
		"fraction":            {"checks: [{type: files, path: x, min_files: 1.5}]\n", nil, []string{"min_files must be a whole number"}},
		"duration not fit":    {"vars: {n: {}}\nchecks: [{type: files, path: x, newest: '${n}'}]\n", map[string]string{"n": "soon"}, []string{"newest must be a length of time", `"soon"`}},
		"structure injection": {"vars: {n: {}}\nchecks: [{type: files, path: x, min_files: '${n}'}]\n", map[string]string{"n": "[1]"}, []string{"whole number"}},
		"service name":        {"services: [{name: My_DB, image: i}]\n" + tiny, nil, []string{"address"}},
		"service twice":       {"services: [{name: a, image: i}, {name: a, image: i}]\n" + tiny, nil, []string{"two services"}},
		"no image":            {"services: [{name: a}]\n" + tiny, nil, []string{"image"}},
		"image flag":          {"services: [{name: a, image: --privileged}]\n" + tiny, nil, []string{"image must be"}},
		"mount up":            {svc("mounts: [{from: a/../../b, to: /d}]"), nil, []string{"inside the restored files"}},
		"mount relative":      {svc("mounts: [{from: a, to: d}]"), nil, []string{"full folder path"}},
		"mount twice":         {svc("mounts: [{from: a, to: /d}, {from: b, to: /d/}]"), nil, []string{"two mounts"}},
		"both probes":         {"services: [{name: a, image: i, ready: {exec: [x], http: {url: 'http://a/'}}}]\n" + tiny, nil, []string{"both"}},
		"idle timeout":        {"services: [{name: a, image: i, ready: {timeout: 5s}}]\n" + tiny, nil, []string{"needs ready"}},
		"no ready":            {"services: [{name: a, image: i}]\n" + tiny, nil, []string{`service "a"`, "needs ready", "never started"}},
		"load engine":         {svc("load: {engine: oracle}"), nil, []string{"postgres or mysql", "dump", "database", "user"}},
		"empty setup":         {svc("setup: [[]]"), nil, []string{"setup", "needs a command"}},
		"check type":          {check("type: ping"), nil, []string{"files_match", `"ping"`}},
		"no type":             {check("name: x"), nil, []string{`check "x"`, "type must be"}},
		"files path":          {check("type: files"), nil, []string{"path is missing"}},
		"stray field":         {check("type: files, path: x, min: 0"), nil, []string{"min does nothing in a files check"}},
		"empty limit":         {check("type: files, path: x, newest: "), nil, []string{"newest is empty"}},
		"nothing but types":   {check("type: file_types, path: x"), nil, []string{"empty folder"}},
		"sh and more words":   {check("type: exec, service: a, command: [sh, -c, ls, /data]"), nil, []string{"runs only"}},
		"a word as $0, more":  {check("type: exec, service: a, command: [sh, -c, ls, sh, /data]"), nil, []string{"runs only"}},
		"another shell":       {check("type: exec, service: a, command: [/bin/sh, -ec, ls, /data]"), nil, []string{"runs only"}},
		"empty contains":      {check("type: http, http: {url: 'http://a/', contains: }"), nil, []string{"contains is empty"}},
		"negative":            {check("type: files, path: x, min_files: -1"), nil, []string{"negative"}},
		"min without query":   {check("type: sqlite, path: x, min: 1"), nil, []string{"min needs a query"}},
		"newest needs query":  {check("type: sqlite, path: x, newest: 1d"), nil, []string{"newest needs a query"}},
		"sql no query":        {check("type: sql, service: db"), nil, []string{"needs a query"}},
		"sql no service":      {check("type: sql, query: q"), nil, []string{"needs service"}},
		"sql wrong service":   {check("type: sql, service: dbb, query: q"), nil, []string{`"dbb"`, "db, web"}},
		"sql no load":         {check("type: sql, service: web, query: q"), nil, []string{"no load section"}},
		"http missing":        {check("type: http"), nil, []string{"http section"}},
		"http url":            {check("type: http, http: {url: web/}"), nil, []string{"http://SERVICE:PORT/path"}},
		"http host":           {check("type: http, http: {url: 'http://example.com/'}"), nil, []string{"example.com", "db, web"}},
		"http status":         {check("type: http, http: {url: 'http://web/', status: 9}"), nil, []string{"status"}},
		"exec":                {check("type: exec, service: web"), nil, []string{"needs a command"}},
		"match nothing":       {check("type: files_match, query: q, root: r"), nil, []string{"exactly one of service"}},
		"match both":          {check("type: files_match, query: q, root: r, path: p, service: db"), nil, []string{"exactly one of service"}},
		"match root":          {check("type: files_match, query: q, path: p"), nil, []string{"root is missing"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "r.yaml", tc.yaml)
			_, err := LoadRecipe("r.yaml", dir, tc.vars)
			wantErr(t, err, tc.want...)
		})
	}
	_, err := LoadRecipe("./gone.yaml", t.TempDir(), nil)
	wantErr(t, err, "cannot read the recipe file")
}

func TestBuiltins(t *testing.T) {
	useBuiltins(t, map[string]string{"zeta.yaml": tiny, "full.yaml": full, "embed.go": "x"})
	all, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].Name != "full" || all[1].Name != "zeta" {
		t.Fatalf("got %+v", all)
	}
	r := all[0]
	if r.Description != "${title}" || !r.Vars["image"].Required || len(r.Checks) != 5 || r.Checks[0].Type != "files" || r.Checks[0].Name != "f" || r.Checks[0].MinFiles != 0 {
		t.Errorf("got %+v", r)
	}
	useBuiltins(t, map[string]string{"a.yaml": "name: b\n" + tiny})
	_, err = Builtins()
	wantErr(t, err, "must match its file name")
}

// Every shipped recipe has to load once its required vars are filled in.
func TestShippedRecipes(t *testing.T) {
	old := builtins
	SetBuiltins(recipes.FS)
	t.Cleanup(func() { builtins = old })
	all, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		vars := map[string]string{}
		for name, v := range r.Vars {
			if v.Required {
				vars[name] = "1"
			}
		}
		if _, err := LoadRecipe(r.Name, "", vars); err != nil {
			t.Errorf("%s: %v", r.Name, err)
		}
	}
	r, err := LoadRecipe("files", "", map[string]string{"min_files": "3", "newest": "2d"})
	if err != nil {
		t.Fatal(err)
	}
	if c := r.Checks[0]; c.MinFiles != 3 || c.Newest != model.Duration(48*time.Hour) || c.Path != "." {
		t.Errorf("got %+v", c)
	}
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, dir string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLinksDoNotHideOverlap(t *testing.T) {
	useBuiltins(t, map[string]string{"tiny.yaml": tiny})
	base := t.TempDir()
	mkdir(t, base+"/backup/sub", 0o700)
	mkdir(t, base+"/own", 0o700)
	link(t, base+"/backup", base+"/tobackup")
	link(t, "backup/later", base+"/dangling")
	link(t, base+"/own", base+"/toown")
	for name, tc := range map[string]struct{ state, work, source, want string }{
		"work through a link":       {"/own", "/tobackup/new/work", "{type: dir, path: BASE/backup}", "work_dir"},
		"state through a link":      {"/tobackup/state", "/own/work", "{type: dir, path: BASE/backup}", "state_dir"},
		"state is a dangling link":  {"/dangling", "/own/work", "{type: dir, path: BASE/backup}", "state_dir"},
		"backup through a link":     {"/own", "/backup/work", "{type: dir, path: BASE/tobackup}", "work_dir"},
		"repository through a link": {"/own", "/backup/work", "{type: restic, repo: BASE/tobackup, password_file: p}", "work_dir"},
		"backup in linked work":     {"/own", "/toown", "{type: dir, path: BASE/own/b}", "where things get deleted"},
		"backup in work":            {"/own", "/own", "{type: dir, path: BASE/toown/b}", "where things get deleted"},
		"apart":                     {"/own", "/own/work", "{type: dir, path: BASE/tobackup}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			text := "state_dir: BASE" + tc.state + "\nwork_dir: BASE" + tc.work + "\ndrills: [{name: a, max_age: 1d, recipe: tiny, source: " + tc.source + "}]\n"
			_, err := Load(write(t, t.TempDir(), "c.yaml", strings.ReplaceAll(text, "BASE", base)))
			if tc.want != "" {
				wantErr(t, err, tc.want, "backup")
			} else if err != nil {
				t.Error(err)
			}
		})
	}
}

func TestCheckWorkDir(t *testing.T) {
	me := os.Geteuid()
	base := t.TempDir()
	link(t, "/usr", base+"/usr")
	link(t, "loop", base+"/loop")
	write(t, base, "file", "")
	mkdir(t, base+"/open", 0o777)
	mkdir(t, base+"/sticky", 0o777|os.ModeSticky)
	mkdir(t, base+"/group", 0o770)
	for _, tc := range []struct {
		dir  string
		euid int
		want string
	}{
		{mkdir(t, base+"/good", 0o700), me, ""},
		{mkdir(t, base+"/readable", 0o755), me, ""},
		{base + "/new/er", me, ""},
		{"/work", me, "folder of its own"},
		{base + "/usr", me, "folder of its own"},
		{base + "/file", me, "not a folder"},
		{base + "/good", me + 1, "belongs to another user"},
		{base + "/group", me, "chmod 700"},
		{base + "/open", me, "chmod 700"},
		{base + "/open/new/er", 0, "any user can change"},
		{base + "/open/new", 1000, ""},
		{base + "/sticky/new", 0, ""},
		{base + "/good/new", 0, ""},
		{base + "/loop", me, "work_dir"},
	} {
		err := checkWorkDir(tc.dir, tc.euid)
		if tc.want != "" {
			wantErr(t, err, tc.want)
		} else if err != nil {
			t.Errorf("%s: %v", tc.dir, err)
		}
	}
}

func TestFingerprint(t *testing.T) {
	useBuiltins(t, map[string]string{
		"r.yaml":     "vars: {p: {default: x}, q: {default: y}}\nservices: [{name: s, image: i, ready: {exec: [x]}, env: {A: '1', B: '2', C: '3', D: '4'}}]\nchecks: [{type: files, path: '${p}'}]\n",
		"other.yaml": tiny,
	})
	const base = `drills: [{name: a, max_age: 1d, recipe: r, source: {type: restic, repo: "rest:https://u:pw@h/r", password_file: p, host: h, tags: [x, y]}}]`
	print := func(pairs ...string) string {
		t.Helper()
		text := strings.NewReplacer(pairs...).Replace(base)
		if len(pairs) > 0 && text == base {
			t.Fatalf("%q changes nothing", pairs)
		}
		c, err := Load(write(t, t.TempDir(), "c.yaml", text))
		if err != nil {
			t.Fatal(err)
		}
		return c.Drills[0].Fingerprint
	}
	want := print()
	if len(want) != 16 {
		t.Fatalf("fingerprint %q", want)
	}
	for range 20 {
		if got := print(); got != want {
			t.Fatal("not stable")
		}
	}
	for _, same := range [][]string{
		{"name: a", "name: b"},
		{"max_age: 1d", "max_age: 1d, every: 2d, timeout: 5m"},
		{"drills:", "notify: [{command: [x]}]\ndrills:"},
		{"u:pw@", "u:%zz@"},
		{"password_file: p", "password_file: elsewhere, env_file: e"},
		{"[x, y]", "[y, x]"},
	} {
		if print(same...) != want {
			t.Errorf("%q changed it", same)
		}
	}
	for _, differs := range [][]string{
		{"@h/r", "@h/r2"},
		{"host: h", "host: h2"},
		{"u:pw@", "other:pw@"},
		{"[x, y]", "[x]"},
		{"host: h", "host: h, path: /p"},
		{"host: h", "host: h, include: [/p]"},
		{"recipe: r", "recipe: other"},
		{"recipe: r", "recipe: r, vars: {p: z}"},
	} {
		if print(differs...) == want {
			t.Errorf("%q did not change it", differs)
		}
	}
}
