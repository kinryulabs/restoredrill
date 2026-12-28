package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/config"
	"github.com/kinryulabs/undisaster/recipes"
)

// Every command and option in the usage text is in the man page and the completions.
func TestCompletionIsComplete(t *testing.T) {
	texts := map[string]string{}
	for _, shell := range []string{"bash", "zsh", "fish"} {
		code, out := call(t, "completion", shell)
		if code != 0 {
			t.Fatal(out)
		}
		texts[shell] = out
	}
	man, err := os.ReadFile("../../packaging/undisaster.1")
	if err != nil {
		t.Fatal(err)
	}
	texts["man page"] = strings.ReplaceAll(string(man), `\-`, "-")
	texts["fish"] = strings.ReplaceAll(texts["fish"], " -l ", " --")
	var words []string
	for _, m := range regexp.MustCompile(`(?m)^  undisaster ([a-z-]+)|(--[a-z-]+)`).FindAllStringSubmatch(usage, -1) {
		words = append(words, m[1]+m[2])
	}
	if len(words) < 18 {
		t.Fatalf("found only %q in the usage text", words)
	}
	for where, text := range texts {
		for _, w := range words {
			if !regexp.MustCompile(`(^|[^a-z-])` + w + `($|[^a-z-])`).MatchString(text) {
				t.Errorf("%s: no %s", where, w)
			}
		}
	}
}

func TestCompletion(t *testing.T) {
	config.SetBuiltins(recipes.FS)
	file := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(file, []byte(`
drills:
  - {name: photos, max_age: 2d, source: {type: dir, path: /b}, recipe: files}
  - {name: my-docs, max_age: 2d, source: {type: dir, path: /b}, recipe: files}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := call(t, "completion", "drills", "-c", file); code != 0 || out != "photos\nmy-docs\n" {
		t.Errorf("%d %q", code, out)
	}
	if code, out := call(t, "completion", "drills", "-c", file+"x"); code != 2 || out != "" {
		t.Errorf("%d %q", code, out)
	}
	for _, args := range [][]string{{"completion"}, {"completion", "tcsh"}} {
		if code, out := call(t, args...); code != 2 || !strings.Contains(out, "name your shell") {
			t.Errorf("%d %q", code, out)
		}
	}
}
