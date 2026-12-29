//go:build e2e

package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestGitea(t *testing.T) { testGitea(t, release{}) }

func TestGiteaOlder(t *testing.T) {
	testGitea(t, release{map[string]string{"version": "1.22.6"}, []string{"healthy", "one-object-damaged"}})
}

func testGitea(t *testing.T, live release) {
	l := newLab(t)
	l.release = live
	// A folder that only the app's user may enter is an ordinary setup.
	l.asRoot("mkdir -p gitea; chown 1000:1000 gitea; chmod 700 gitea")
	f := &forge{lab: l}
	var app string
	serve := func(name string, more ...string) {
		l.Helper()
		app = l.start(name, append(append([]string{"--publish=127.0.0.1::3000", "--volume=" + l.live + "/gitea:/data",
			"--env=GITEA__security__INSTALL_LOCK=true", "--env=GITEA__server__LFS_START_SERVER=true"}, more...),
			"docker.io/gitea/gitea:"+l.version("gitea", "version"))...)
		f.url = l.address(app, "3000")
		l.wait("gitea starts", func() error { _, err := request("GET", f.url+"/api/healthz", nil, nil); return err })
	}
	serve("gitea")
	git := func(script string) {
		l.Helper()
		l.sh("", "podman", "exec", "--user=git", app, "sh", "-ec", script)
	}
	l.backup("no-users")
	for _, name := range []string{"Boss", "someone"} {
		git("gitea admin user create --username " + name + " --email " + name + "@example.com --password " + fakePassword + " --must-change-password=false --admin")
	}
	l.backup("no-repositories")

	f.user = "someone"
	f.addRepo("notes")
	l.backup("only-a-repository")
	// A common setting. The default writes the newest changes into the database at once.
	l.stop(app)
	serve("gitea-wal", "--env=GITEA__database__SQLITE_JOURNAL_MODE=WAL")
	f.user = "Boss"
	f.addRepo("Letters")
	f.post("/user/repos", map[string]any{"name": "empty"})
	f.addRepo(".dotfiles")
	f.post("/repos/Boss/Letters/branches", map[string]any{"new_branch_name": "feature/draft"})
	// Gitea 1.22 makes the page, and then says that it does not find it.
	_, _ = request("POST", strings.Replace(f.url, "://", "://Boss:"+fakePassword+"@", 1)+"/api/v1/repos/Boss/Letters/wiki/new",
		map[string]string{"Content-Type": "application/json"}, strings.NewReader(`{"title": "Home", "content_base64": "V2VsY29tZQ=="}`))
	git("git -C /data/git/repositories/boss/letters.wiki.git log -1 --all --format=%H | grep -q .")
	f.post("/repos/Boss/Letters/issues", map[string]any{"title": "Write more"})
	f.attach("Letters", 5000)
	f.attach("Letters", 70000)
	f.send("PUT", "/api/packages/Boss/generic/tool/1.0/tool.bin", "application/octet-stream", bytes.Repeat([]byte("p"), 9000))
	f.post("/repos/Boss/Letters/releases", map[string]any{"tag_name": "v1", "name": "One"})
	avatar := map[string]any{"image": "iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAIAAACQkWg2AAAAFklEQVR42mNQaDhAEmIY1TCqYfhqAACClmAQSAPgaAAAAABJRU5ErkJggg=="}
	f.post("/user/avatar", avatar)
	f.post("/repos/Boss/Letters/avatar", avatar)
	video := bytes.Repeat([]byte("v"), 8000)
	sum := sha256.Sum256(video)
	f.send("PUT", fmt.Sprintf("/Boss/Letters.git/info/lfs/objects/%s/%d", hex.EncodeToString(sum[:]), len(video)), "application/octet-stream", video)
	// Old projects have commits like this one, which git fsck calls an error.
	git(`cd /data/git/repositories/boss/letters.git
		commit=$(printf 'tree %s\nauthor A <a@example.com> 0123 +0000\ncommitter A <a@example.com> 0123 +0000\n\nold\n' $(git rev-parse main^{tree}) |
			git hash-object -t commit -w --literally --stdin)
		git update-ref refs/heads/old $commit
		! git fsck 2>/dev/null`)
	// The log still holds everything since the start, whole repositories included.
	l.backup("early-log-left-out", "--exclude=gitea.db-wal", "--exclude=gitea.db-shm")
	git("sqlite3 /data/gitea/gitea.db 'PRAGMA wal_checkpoint(TRUNCATE)'")
	l.asRoot("cp -a gitea/git git-before")
	f.commit("Letters", "gran.txt", strings.Repeat("Dear gran\n", 500))
	// Copied while the app runs, with and without the log that holds the newest changes.
	l.backup("live", "--exclude=git-before")
	l.backup("log-left-out", "--exclude=git-before", "--exclude=gitea.db-wal", "--exclude=gitea.db-shm")
	l.stop(app)
	// As after a run of Actions, which would need a runner.
	l.asRoot(`cd gitea/gitea; mkdir -p actions_artifacts/1/1 actions_log/boss/letters/01; echo x > actions_artifacts/1/1/1.chunk; echo x > actions_log/boss/letters/01/1.log.zst
		python3 -I -c 'import sqlite3
db = sqlite3.connect("gitea.db")
db.execute("INSERT INTO action_artifact (repo_id, storage_path, status) VALUES (1, ?, 2), (1, ?, 4)", ("1/1/1.chunk", "expired"))
db.execute("INSERT INTO action_task (repo_id, log_filename, log_in_storage, log_expired, status) VALUES (1, ?, 1, 0, 1), (1, ?, 1, 1, 1), (1, ?, 0, 0, 6)",
    ("boss/letters/01/1.log.zst", "expired", "running"))
db.commit()'`)
	// The live server's surroundings must not matter to the drill.
	l.asRoot(`sed -i -e 's/^HTTP_PORT .*/HTTP_PORT = 443\nPROTOCOL = https\nCERT_FILE = \/certs\/live.pem/' \
		-e 's/^ROOT_URL .*/ROOT_URL = https:\/\/git.example.com\/\nUSE_PROXY_PROTOCOL = true\nSTART_SSH_SERVER = true/' gitea/gitea/conf/app.ini
		sed -i -e '/^RUN_USER/d' -e '1i RUN_USER = live' gitea/gitea/conf/app.ini
		grep -q live.pem gitea/gitea/conf/app.ini
		grep -q USE_PROXY gitea/gitea/conf/app.ini
		printf '\n[cache]\nADAPTER = redis\nHOST = redis://live-redis.example:6379/0\n[queue]\nTYPE = redis\nCONN_STR = redis://live-redis.example:6379/0\n[queue.push_update]\nTYPE = redis\n[indexer]\nISSUE_INDEXER_TYPE = elasticsearch\nISSUE_INDEXER_CONN_STR = http://live-search.example:9200\n[git]\nHOME_PATH = /mnt/live/home\n[repo-archive]\nPATH = /mnt/live/archives\n[repository.upload]\nTEMP_PATH = /mnt/live/tmp\n[mailer]\nENABLED = true\nPROTOCOL = smtp\nSMTP_ADDR = live-mail.example\nFROM = git@example.com\n' >> gitea/gitea/conf/app.ini`)

	healthy := func(tag string, extra ...string) { l.Helper(); l.backup(tag, append(extra, "--exclude=git-before")...) }
	healthy("healthy")
	healthy("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	healthy("repositories-left-out", "--exclude="+l.live+"/gitea/git")
	healthy("attachments-left-out", "--exclude=attachments")
	healthy("database-left-out", "--exclude=gitea.db")
	healthy("settings-left-out", "--exclude=app.ini")
	broken := func(tag, damage string) {
		l.asRoot("cp -a gitea good; cd gitea; " + damage)
		healthy(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r gitea; mv good gitea")
	}
	const letters = "cd git/repositories/boss/letters.git; "
	largest := letters + `f=$(find objects -type f -exec ls -S {} + | head -n 1); `
	broken("keys-lost", "sed -i -e '/^SECRET_KEY/d' -e '/^INTERNAL_TOKEN/d' -e '/^JWT_SECRET/d' gitea/conf/app.ini")
	broken("keys-in-files", `sed -i -e 's|^SECRET_KEY .*|SECRET_KEY_URI = file:/run/secrets/key|' -e 's|^INTERNAL_TOKEN .*|INTERNAL_TOKEN_URI = file:/run/secrets/token|' -e 's|^\(LFS_JWT_SECRET\) .*|\1_URI = file:/run/secrets/lfs|' -e 's|^\(JWT_SECRET\) .*|\1_URI = file:/run/secrets/jwt|' gitea/conf/app.ini; [ $(grep -c secrets/ gitea/conf/app.ini) = 4 ]`)
	broken("settings-of-one-line", "echo 'APP_NAME = Gitea' > gitea/conf/app.ini")
	broken("one-repository-lost", "rm -r git/repositories/boss/letters.git")
	broken("one-object-lost", largest+`rm "$f"`)
	broken("dot-repository-emptied", "find git/repositories/boss/.dotfiles.git/objects -type f -delete")
	broken("one-object-cut-off", largest+`truncate -s 20 "$f"`)
	broken("one-object-damaged", largest+`printf XX | dd of="$f" bs=1 seek=20 conv=notrunc 2>/dev/null`)
	broken("branches-lost", letters+"rm -r refs/heads/* packed-refs 2>/dev/null || true")
	broken("tags-lost", letters+"rm -r refs/tags; ! grep -s refs/tags packed-refs")
	broken("repository-settings-lost", letters+"mv config config.old")
	broken("avatars-lost", "rm -r gitea/avatars gitea/repo-avatars")
	broken("actions-lost", "rm -r gitea/actions_artifacts gitea/actions_log")
	broken("repositories-older-than-database", "rm -r git; cp -a ../git-before git")
	broken("one-attachment-lost", `rm "$(find gitea/attachments -type f -size +20k)"`)
	broken("one-attachment-cut-off", `truncate -s 60000 "$(find gitea/attachments -type f -size +20k)"`)
	broken("lfs-file-lost", "find git/lfs -type f -delete")
	broken("package-cut-off", "find gitea/packages -type f -exec truncate -s 100 {} +")
	broken("database-overwritten", "dd if=/dev/zero of=gitea/gitea.db bs=4096 seek=12 count=8 conv=notrunc 2>/dev/null")
	broken("database-emptied", ": > gitea/gitea.db")

	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "gitea", want: want, says: says,
			vars: map[string]string{"data": "gitea", "min_users": "2", "min_repos": "3"}})
	}
	run("healthy", model.Pass, "All 8 files")
	run("live", model.Pass, "All 6 files") // without those of Actions
	l.drill(drill{name: "only-a-repository", recipe: "gitea", want: model.Pass, vars: map[string]string{"data": "gitea"}})
	// With the lowest expectations, only the repositories give it away.
	l.drill(drill{name: "early-log-left-out", recipe: "gitea", want: model.Fail, vars: map[string]string{"data": "gitea"},
		says: []string{"The database knows every repository", "boss/letters is not in the database"}})
	run("stale", model.Fail, "in use shortly before", "60 days")
	run("no-users", model.Fail, "user accounts", "returned 0")
	run("no-repositories", model.Fail, "Every repository", "lists no files")
	run("log-left-out", model.Fail, "the latest commit of every branch")
	run("repositories-left-out", model.Fail, "Every repository", "is not in the backup")
	run("attachments-left-out", model.Fail, "Every attachment", "2 of 8 files", "missing")
	run("database-left-out", model.Fail, "does not contain", "gitea.db")
	run("settings-left-out", model.Fail, "does not contain", "app.ini")
	run("keys-lost", model.Fail, "The settings hold the key", "app.ini has no SECRET_KEY")
	run("settings-of-one-line", model.Fail, "The settings hold the key", "app.ini has no SECRET_KEY")
	run("keys-in-files", model.Fail, "The settings hold the key", "not in the data folder")
	l.drill(drill{name: "keys-in-files-elsewhere", tag: "keys-in-files", recipe: "gitea", want: model.Pass, vars: map[string]string{"data": "gitea", "secret_key_elsewhere": "yes"}})
	l.drill(drill{name: "keys-elsewhere", tag: "keys-lost", recipe: "gitea", want: model.Pass, vars: map[string]string{"data": "gitea", "secret_key_elsewhere": "yes"}})
	run("one-repository-lost", model.Fail, "Every repository", "boss/letters.git", "missing")
	run("dot-repository-emptied", model.Fail, "No repository or wiki is damaged", "boss/.dotfiles.git")
	run("one-object-lost", model.Fail, "No repository or wiki is damaged")
	run("one-object-cut-off", model.Fail, "No repository or wiki is damaged")
	run("one-object-damaged", model.Fail, "No repository or wiki is damaged")
	run("branches-lost", model.Fail, "the latest commit of every branch")
	run("tags-lost", model.Fail, "and every tag", "boss/letters tag v1")
	run("repository-settings-lost", model.Fail, "No repository or wiki is damaged", "boss/letters.git has no config")
	run("avatars-lost", model.Fail, "Every attachment", "2 of 8 files", "missing")
	run("actions-lost", model.Fail, "Every attachment", "2 of 8 files", "missing")
	run("repositories-older-than-database", model.Fail, "the latest commit of every branch")
	run("one-attachment-lost", model.Fail, "Every attachment", "1 of 8 files", "missing")
	run("one-attachment-cut-off", model.Fail, "Every attachment", "1 of 8 files", "wrong size")
	run("lfs-file-lost", model.Fail, "Every attachment", "1 of 8 files", "missing")
	run("package-cut-off", model.Fail, "Every attachment", "1 of 8 files", "wrong size")
	run("database-overwritten", model.Fail, "database is damaged")
	run("database-emptied", model.Fail, "empty file")
}
