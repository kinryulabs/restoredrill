//go:build e2e

package e2e

import (
	"maps"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestMongoDB(t *testing.T) {
	l := newLab(t)
	db := l.start("mongo", "docker.io/library/mongo:"+recipeDefault(t, "mongodb", "version"))
	l.wait("mongo starts", func() error {
		_, err := l.try("", "podman", "exec", db, "mongosh", "--quiet", "--eval", "1")
		return err
	})
	eval := func(script string) {
		l.Helper()
		l.sh("", "podman", "exec", db, "mongosh", "--quiet", "shop", "--eval", script)
	}
	dump := func(file, options string) {
		l.Helper()
		l.sh("", "sh", "-ec", `podman exec "$1" sh -c "mongodump --quiet --archive $2" > "dumps/$3"`, "sh", db, options, file)
	}
	l.sh("", "mkdir", "dumps")
	eval(`db.createCollection("orders")`)
	dump("no-orders.archive", "--db=shop")
	eval(`db.orders.createIndex({n: 1}); db.orders.insertMany([...Array(20000).keys()].map(n => ({n, note: "order " + n})))`)
	eval(`db.runCommand({collMod: "orders", validator: {$jsonSchema: {required: ["price"]}}})`) // which none has
	// These have expired since; the dump still holds them.
	eval(`db.sessions.insertMany([...Array(100).keys()].map(n => ({at: new Date(Date.now() - 3600000)})))`)
	eval(`db.sessions.createIndex({at: 1}, {expireAfterSeconds: 3000})`)
	dump("good.archive", "--db=shop")
	if out := l.sh("", "podman", "exec", db, "mongosh", "--quiet", "shop", "--eval", "db.sessions.countDocuments()"); strings.TrimSpace(out) != "100" {
		t.Skipf("the live server was faster: %s sessions left", out)
	}
	dump("good.archive.gz", "--gzip")
	l.stop(db)
	l.asRoot(`cd dumps
		head -c $(($(wc -c < good.archive) / 2)) good.archive > cut.archive
		head -c $(($(wc -c < good.archive) - 20)) good.archive > cut-at-end.archive
		head -c $(($(wc -c < good.archive.gz) / 2)) good.archive.gz > cut.archive.gz
		: > empty.archive
		echo 'Failed: connection refused' > error-text.archive
		cp good.archive old.archive
		touch -d '30 days ago' old.archive
		# Copied without its times, an old dump looks like the newest.
		cp good.archive copied-2026-01-02.archive
		cp cut.archive nightly-$(date +%F).archive
		touch -d '1 hour ago' nightly-$(date +%F).archive
		cp good.archive nightly-2026-01-02.archive`)
	l.backup("dumps")

	run := func(name string, want model.Status, file string, vars map[string]string, says ...string) {
		all := map[string]string{"folder": "dumps", "dump": file, "database": "shop", "collection": "orders", "min": "20000"}
		maps.Copy(all, vars)
		l.drill(drill{name: name, tag: "dumps", recipe: "mongodb", want: want, vars: all, says: says})
	}
	run("healthy", model.Pass, "good.archive", nil, "holds enough")
	run("healthy-gzip", model.Pass, "good.archive.g*", nil, "holds enough")
	run("missing", model.Fail, "gone.archive", nil, "does not contain")
	run("cut-off", model.Fail, "cut.archive", nil, "damaged or cut off")
	run("cut-off-near-the-end", model.Fail, "cut-at-end.archive", nil, "damaged or cut off")
	run("cut-off-gzip", model.Fail, "cut.archive.gz", nil, "damaged or cut off")
	run("empty-file", model.Fail, "empty.archive", nil, "shortly before the backup")
	run("error-text-instead-of-dump", model.Fail, "error-text.archive", nil, "damaged or cut off")
	run("dump-job-stopped", model.Fail, "old.archive", nil, "30 days")
	run("dump-job-stopped-new-file-time", model.Error, "copied-*.archive", nil, "2 Jan 2026")
	run("newest-by-name-cut-off", model.Fail, "nightly-*.archive", nil, "damaged or cut off")
	run("collection-emptied", model.Fail, "no-orders.archive", nil, "it holds 0, and at least 20000")
	run("another-collection", model.Fail, "good.archive", map[string]string{"collection": "gone"}, "it holds 0")
}
