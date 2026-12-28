//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The config that init writes has to work with nothing changed but what it left open.
func TestInit(t *testing.T) {
	l := newLab(t)
	l.asRoot("mkdir -p vaultwarden/data dumps")
	app := l.start("vaultwarden", "--publish=127.0.0.1::80", "--volume="+l.live+"/vaultwarden/data:/data",
		"docker.io/vaultwarden/server:"+recipeDefault(t, "vaultwarden", "version"))
	v := &vault{lab: l, url: l.address(app, "80")}
	l.wait("vaultwarden starts", func() error { _, err := request("GET", v.url+"/alive", nil, nil); return err })
	v.signUp("someone@example.com")
	v.attach(v.addLogin(), 5000)
	l.stop(app)

	db := l.start("postgres", "--env=POSTGRES_PASSWORD="+fakePassword, recipeDefault(t, "postgres", "image"))
	psql := func(q string) error {
		_, err := l.try("", "podman", "exec", db, "psql", "--host=127.0.0.1", "--username=postgres", "--command="+q)
		return err
	}
	l.wait("postgres starts", func() error { return psql("SELECT 1") })
	l.must(psql("CREATE TABLE orders AS SELECT generate_series(1, 50) AS id"))
	l.must(l.writeLive("dumps/shop-2026-01-02.dump", []byte(l.sh("", "podman", "exec", db, "pg_dump", "--username=postgres", "--format=custom"))))
	l.backup("all")

	config := filepath.Join(l.dir, "c.yaml")
	t.Log(l.sh("", binary, "init", "-c", config, "--repo", l.repo, "--password-file", filepath.Join(l.dir, "password")))
	text, err := os.ReadFile(config)
	l.must(err)
	filled := strings.Replace(string(text), "query: FILL-IN", "query: SELECT count(*) FROM orders", 1)
	if n := strings.Count(filled, ": FILL-IN"); n > 0 {
		t.Errorf("%d more to fill in", n)
	}
	l.must(os.WriteFile(config, []byte("state_dir: state\n"+filled), 0o600))
	out, _, code := runBinary(t, config)
	if code != 0 || strings.Count(out, "came back") != 2 {
		t.Errorf("exit %d:\n%s\n%s", code, out, filled)
	}
}
