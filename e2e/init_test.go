//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The config that init writes has to work with nothing changed but what it left open.
func TestInit(t *testing.T) {
	l := newLab(t)
	l.asRoot("mkdir -p vaultwarden/data gitea dumps")
	app := l.start("vaultwarden", "--publish=127.0.0.1::80", "--volume="+l.live+"/vaultwarden/data:/data",
		"docker.io/vaultwarden/server:"+recipeDefault(t, "vaultwarden", "version"))
	v := &vault{lab: l, url: l.address(app, "80")}
	l.wait("vaultwarden starts", func() error { _, err := request("GET", v.url+"/alive", nil, nil); return err })
	v.signUp("someone@example.com")
	v.attach(v.addLogin(), 5000)
	l.stop(app)

	// Only its database tells it from a Forgejo.
	app = l.start("gitea", "--publish=127.0.0.1::3000", "--volume="+l.live+"/gitea:/data", "--env=GITEA__security__INSTALL_LOCK=true",
		"--env=APP_NAME=Our code", "docker.io/gitea/gitea:"+recipeDefault(t, "gitea", "version"))
	f := &forge{lab: l, url: l.address(app, "3000"), user: "someone"}
	l.wait("gitea starts", func() error { _, err := request("GET", f.url+"/api/healthz", nil, nil); return err })
	l.sh("", "podman", "exec", "--user=git", app, "gitea", "admin", "user", "create", "--username=someone", "--email=someone@example.com",
		"--password="+fakePassword, "--must-change-password=false", "--admin")
	f.addRepo("notes")
	l.stop(app)

	db := l.start("postgres", "--env=POSTGRES_PASSWORD="+fakePassword, recipeDefault(t, "postgres", "image"))
	psql := func(q string) error {
		_, err := l.try("", "podman", "exec", db, "psql", "--host=127.0.0.1", "--username=postgres", "--command="+q)
		return err
	}
	l.wait("postgres starts", func() error { return psql("SELECT 1") })
	l.must(psql("CREATE TABLE orders AS SELECT generate_series(1, 50) AS id"))
	today := time.Now().Format(time.DateOnly)
	l.must(l.writeLive("dumps/shop-"+today+".backup", []byte(l.sh("", "podman", "exec", db, "pg_dump", "--username=postgres", "--format=custom"))))
	l.must(l.writeLive("dumps/crm-"+today+".sql.gpg", []byte("x")))
	l.backup("all")

	config := filepath.Join(l.dir, "c.yaml")
	t.Log(l.sh("", binary, "init", "-c", config, "--repo", l.repo, "--password-file", filepath.Join(l.dir, "password")))
	text, err := os.ReadFile(config)
	l.must(err)
	filled := strings.Replace(string(text), "query: FILL-IN", "query: SELECT count(*) FROM orders", 1)
	if !strings.Contains(filled, "recipe: gitea\n") || strings.Contains(filled, "Forgejo") {
		t.Error("the Gitea was not recognised for sure")
	}
	if !strings.Contains(filled, "crm-*.sql.gpg (1 file") {
		t.Error("the dump that cannot be tested was not named")
	}
	if n := strings.Count(filled, ": FILL-IN"); n > 0 {
		t.Errorf("%d more to fill in", n)
	}
	l.must(os.WriteFile(config, []byte("state_dir: state\n"+filled), 0o600))
	out, _, code := runBinary(t, config)
	if code != 0 || strings.Count(out, "came back") != 3 {
		t.Errorf("exit %d:\n%s\n%s", code, out, filled)
	}

	// An old dump that was copied without its time: init says so, and the drill fails.
	l.asRoot("mv dumps/shop-" + today + ".backup dumps/shop-2026-01-02.backup; touch dumps/shop-2026-01-02.backup")
	l.backup("stopped")
	config = filepath.Join(l.dir, "stopped.yaml")
	l.sh("", binary, "init", "-c", config, "--repo", l.repo, "--password-file", filepath.Join(l.dir, "password"))
	text, err = os.ReadFile(config)
	l.must(err)
	flat := strings.Join(strings.Fields(strings.ReplaceAll(string(text), "\n  #", "")), " ")
	if !strings.Contains(flat, "shop-2026-01-02.backup, is from 2 Jan 2026, but by its file time from") || !strings.Contains(flat, "CHECK: by its name, the newest dump") {
		t.Errorf("no word about the old date in a dump's name:\n%s", text)
	}
	filled = strings.Replace(string(text), "query: FILL-IN", "query: SELECT count(*) FROM orders", 1)
	l.must(os.WriteFile(config, []byte("state_dir: state\n"+filled), 0o600))
	if out, _, code := runBinary(t, config); code != 1 || !strings.Contains(out, "2 Jan 2026 in its name") {
		t.Errorf("a stopped dump: exit %d:\n%s", code, out)
	}
}
