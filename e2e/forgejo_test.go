//go:build e2e

package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

type forge struct {
	*lab
	url, user, version string
}

func (f *forge) send(method, path, contentType string, body []byte) string {
	f.Helper()
	login := base64.StdEncoding.EncodeToString([]byte(f.user + ":" + fakePassword))
	return f.request(method, f.url+path, map[string]string{"Authorization": "Basic " + login, "Content-Type": contentType}, bytes.NewReader(body))
}

func (f *forge) post(path string, body any) {
	f.Helper()
	data, err := json.Marshal(body)
	f.must(err)
	f.send("POST", "/api/v1"+path, "application/json", data)
}

func (f *forge) addRepo(name string) {
	f.Helper()
	f.post("/user/repos", map[string]any{"name": name, "auto_init": true, "default_branch": "main"})
}

func (f *forge) commit(repo, file, text string) {
	f.Helper()
	f.post("/repos/"+f.user+"/"+repo+"/contents/"+file, map[string]any{"content": base64.StdEncoding.EncodeToString([]byte(text))})
}

func (f *forge) attach(repo string, size int) {
	f.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("attachment", "notes.txt")
	f.must(err)
	_, err = part.Write(bytes.Repeat([]byte("x"), size))
	f.must(err)
	f.must(form.Close())
	f.send("POST", "/api/v1/repos/"+f.user+"/"+repo+"/issues/1/assets", form.FormDataContentType(), body.Bytes())
}

// fill gives Boss a picture, a repository with one, a branch, a wiki, attachments and an
// LFS file, an empty one, and a package.
func (f *forge) fill(git func(script string)) {
	f.Helper()
	f.user = "Boss"
	f.addRepo("Letters")
	f.post("/user/repos", map[string]any{"name": "empty"})
	f.addRepo(".dotfiles")
	f.post("/repos/Boss/Letters/branches", map[string]any{"new_branch_name": "feature/draft"})
	f.post("/repos/Boss/Letters/branches", map[string]any{"new_branch_name": "größe"})
	f.post("/repos/Boss/Letters/releases", map[string]any{"tag_name": "v1", "name": "One"})
	if strings.HasPrefix(f.version, "7.") { // its API cannot make the first page
		git(`mkdir /tmp/wiki; cd /tmp/wiki; git init --quiet --initial-branch=master .; echo Welcome > Home.md; git add .
			git -c user.name=Boss -c user.email=boss@example.com commit --quiet --message=Home
			git clone --quiet --bare . /data/git/repositories/boss/letters.wiki.git`)
	} else {
		f.post("/repos/Boss/Letters/wiki/new", map[string]any{"title": "Home", "content_base64": base64.StdEncoding.EncodeToString([]byte("Welcome"))})
	}
	f.post("/repos/Boss/Letters/issues", map[string]any{"title": "Write more"})
	var picture bytes.Buffer
	f.must(png.Encode(&picture, image.NewGray(image.Rect(0, 0, 300, 300))))
	for _, path := range []string{"/user/avatar", "/repos/Boss/Letters/avatar"} {
		f.post(path, map[string]any{"image": base64.StdEncoding.EncodeToString(picture.Bytes())})
	}
	f.attach("Letters", 5000)
	f.attach("Letters", 70000)
	f.send("PUT", "/api/packages/Boss/generic/tool/1.0/tool.bin", "application/octet-stream", bytes.Repeat([]byte("p"), 9000))
	video := bytes.Repeat([]byte("v"), 8000)
	sum := sha256.Sum256(video)
	f.send("PUT", fmt.Sprintf("/Boss/Letters.git/info/lfs/objects/%s/%d", hex.EncodeToString(sum[:]), len(video)), "application/octet-stream", video)
	// Old projects have commits like this one, which git fsck calls an error.
	git(`cd /data/git/repositories/boss/letters.git
		commit=$(printf 'tree %s\nauthor A <a@example.com> 0123 +0000\ncommitter A <a@example.com> 0123 +0000\n\nold\n' $(git rev-parse main^{tree}) |
			git hash-object -t commit -w --literally --stdin)
		git update-ref refs/heads/old $commit
		! git fsck 2>/dev/null`)
}

// surroundings gives the live server a user, a proxy, a log folder and other servers that
// a drill does not have.
const surroundings = `sed -i -e '/^RUN_USER/d' -e 's/^\[server\]/[server]\nUSE_PROXY_PROTOCOL = true\nSTART_SSH_SERVER = true/' \
	-e 's/^MODE .*/MODE = file/' -e 's|^ROOT_PATH .*|ROOT_PATH = /var/log/forgejo|' forgejo/gitea/conf/app.ini
	sed -i '1i RUN_USER = forgejo' forgejo/gitea/conf/app.ini
	printf '\n[queue.push_update]\nTYPE = redis\nCONN_STR = redis://live-redis.example:6379/0\n' >> forgejo/gitea/conf/app.ini
	printf '\n[indexer]\nISSUE_INDEXER_TYPE = elasticsearch\nISSUE_INDEXER_CONN_STR = http://live-search.example:9200\nREPO_INDEXER_ENABLED = true\nREPO_INDEXER_TYPE = elasticsearch\nREPO_INDEXER_CONN_STR = http://live-search.example:9200\n' >> forgejo/gitea/conf/app.ini
	printf '\n[repository.upload]\nTEMP_PATH = /ssd/tmp\n[git]\nHOME_PATH = /ssd/home\n[storage.repo-archive]\nSTORAGE_TYPE = minio\nMINIO_ENDPOINT = live-s3.example:9000\n[mailer]\nENABLED = true\nSMTP_ADDR = live-mail.example\nPASSWD_URI = file:/run/secrets/mail\n' >> forgejo/gitea/conf/app.ini`

func TestForgejo(t *testing.T) { testForgejo(t, recipeDefault(t, "forgejo", "version")) }

func TestForgejoOlder(t *testing.T) { testForgejo(t, older("7.0.16")) }

func testForgejo(t *testing.T, version string) {
	l := newLab(t)
	// A folder that only the app's user may enter is an ordinary setup.
	l.asRoot("mkdir -p forgejo; chown 1000:1000 forgejo; chmod 700 forgejo")
	app := l.start("forgejo", "--publish=127.0.0.1::3000", "--volume="+l.live+"/forgejo:/data",
		"--env=FORGEJO__security__INSTALL_LOCK=true", "--env=FORGEJO__server__LFS_START_SERVER=true",
		"codeberg.org/forgejo/forgejo:"+version)
	f := &forge{lab: l, url: l.address(app, "3000"), version: version}
	l.wait("forgejo starts", func() error { _, err := request("GET", f.url+"/api/healthz", nil, nil); return err })
	git := func(script string) {
		l.Helper()
		l.sh("", "podman", "exec", "--user=git", app, "sh", "-ec", script)
	}
	l.backup("no-users")
	for _, name := range []string{"Boss", "someone"} {
		git("forgejo admin user create --username " + name + " --email " + name + "@example.com --password " + fakePassword + " --must-change-password=false")
	}
	l.backup("no-repositories")

	f.user = "someone"
	f.addRepo("notes")
	l.backup("only-a-repository")
	git("sqlite3 /data/gitea/gitea.db '.backup /data/gitea/early.db'")
	l.asRoot("mv forgejo/gitea/early.db ../early.db")
	f.fill(git)
	l.asRoot("cp -a forgejo/git git-before")
	f.commit("Letters", "gran.txt", strings.Repeat("Dear gran\n", 500))
	// Copied while the app runs, with and without the log that holds the newest changes.
	l.backup("live", "--exclude=git-before")
	l.backup("log-left-out", "--exclude=git-before", "--exclude=gitea.db-wal", "--exclude=gitea.db-shm")
	l.stop(app)
	// The live server's surroundings must not matter to the drill.
	l.asRoot(`sed -i -e 's/^HTTP_PORT .*/HTTP_PORT = 443\nPROTOCOL = https\nCERT_FILE = \/certs\/live.pem/' \
		-e 's/^ROOT_URL .*/ROOT_URL = https:\/\/git.example.com\//' forgejo/gitea/conf/app.ini
		grep -q live.pem forgejo/gitea/conf/app.ini
		printf '\n[cache]\nADAPTER = redis\nHOST = redis://live-redis.example:6379/0\n[queue]\nTYPE = redis\nCONN_STR = redis://live-redis.example:6379/0\n' >> forgejo/gitea/conf/app.ini`)

	healthy := func(tag string, extra ...string) { l.Helper(); l.backup(tag, append(extra, "--exclude=git-before")...) }
	l.asRoot("grep -q '^SECRET_KEY' forgejo/gitea/conf/app.ini; " + surroundings)
	healthy("healthy")
	healthy("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	healthy("repositories-left-out", "--exclude="+l.live+"/forgejo/git")
	healthy("attachments-left-out", "--exclude=attachments")
	healthy("database-left-out", "--exclude=gitea.db")
	healthy("settings-left-out", "--exclude=app.ini")
	broken := func(tag, damage string, extra ...string) {
		l.asRoot("cp -a forgejo good; cd forgejo; " + damage)
		healthy(tag, append(extra, "--exclude="+l.live+"/good")...)
		l.asRoot("rm -r forgejo; mv good forgejo")
	}
	broken("secret-key-lost", "sed -i '/^SECRET_KEY/d' gitea/conf/app.ini")
	broken("secret-key-in-a-file", "sed -i 's|^SECRET_KEY .*|SECRET_KEY_URI = file:/run/secrets/key|' gitea/conf/app.ini; grep -q secrets/key gitea/conf/app.ini")
	const letters = "cd git/repositories/boss/letters.git; "
	largest := letters + `f=$(find objects -type f -exec ls -S {} + | head -n 1); `
	broken("one-repository-lost", "rm -r git/repositories/boss/letters.git")
	broken("one-object-lost", largest+`rm "$f"`)
	broken("dot-repository-emptied", "find git/repositories/boss/.dotfiles.git/objects -type f -delete")
	broken("dot-repository-unknown", "cp -a git/repositories/boss/.dotfiles.git git/repositories/boss/.other.git")
	broken("one-object-cut-off", largest+`truncate -s 20 "$f"`)
	broken("one-object-damaged", largest+`printf XX | dd of="$f" bs=1 seek=20 conv=notrunc 2>/dev/null`)
	broken("tags-lost", letters+"rm -r refs/tags; ! grep -s refs/tags packed-refs")
	broken("branches-lost", letters+"rm -r refs/heads/* packed-refs 2>/dev/null || true")
	broken("repositories-older-than-database", "rm -r git; cp -a ../git-before git")
	broken("database-older-than-repositories", "cp ../../early.db gitea/gitea.db", "--exclude=gitea.db-wal", "--exclude=gitea.db-shm")
	broken("one-attachment-lost", `rm "$(find gitea/attachments -type f -size +20k)"`)
	broken("one-attachment-cut-off", `truncate -s 60000 "$(find gitea/attachments -type f -size +20k)"`)
	broken("lfs-file-lost", "find git/lfs -type f -delete")
	broken("avatars-lost", "rm -r gitea/avatars gitea/repo-avatars")
	broken("package-cut-off", "find gitea/packages -type f -exec truncate -s 100 {} +")
	broken("database-overwritten", "dd if=/dev/zero of=gitea/gitea.db bs=4096 seek=12 count=8 conv=notrunc 2>/dev/null")
	broken("database-emptied", ": > gitea/gitea.db")

	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "forgejo", want: want, says: says,
			vars: map[string]string{"data": "forgejo", "min_users": "2", "min_repos": "3", "version": version}})
	}
	run("healthy", model.Pass, "All 6 files")
	if version != recipeDefault(t, "forgejo", "version") {
		run("one-attachment-lost", model.Fail, "Every attachment", "1 of 6 files", "missing")
		run("repositories-older-than-database", model.Fail, "the latest commit of every branch")
		l.drill(drill{name: "healthy-upgraded", tag: "healthy", recipe: "forgejo", want: model.Pass, vars: map[string]string{"data": "forgejo", "min_users": "2", "min_repos": "3"}})
		return
	}
	run("live", model.Pass, "All 6 files")
	l.drill(drill{name: "only-a-repository", recipe: "forgejo", want: model.Pass, vars: map[string]string{"data": "forgejo"}})
	// With the lowest expectations, only the repositories give it away.
	l.drill(drill{name: "database-older-than-repositories", recipe: "forgejo", want: model.Fail, vars: map[string]string{"data": "forgejo"},
		says: []string{"The database knows every repository", "boss/letters is not in the database"}})
	run("stale", model.Fail, "in use shortly before", "60 days")
	run("no-users", model.Fail, "user accounts", "returned 0")
	run("no-repositories", model.Fail, "Every repository", "lists no files")
	run("log-left-out", model.Fail, "the latest commit of every branch")
	run("repositories-left-out", model.Fail, "Every repository", "is not in the backup")
	run("attachments-left-out", model.Fail, "Every attachment", "2 of 6 files", "missing")
	run("database-left-out", model.Fail, "does not contain", "gitea.db")
	run("settings-left-out", model.Fail, "does not contain", "app.ini")
	run("secret-key-lost", model.Fail, "encrypts secrets with", "app.ini has no SECRET_KEY")
	run("secret-key-in-a-file", model.Fail, "encrypts secrets with", "not in the data folder")
	l.drill(drill{name: "secret-key-elsewhere", tag: "secret-key-in-a-file", recipe: "forgejo", want: model.Pass,
		vars: map[string]string{"data": "forgejo", "secret_key_elsewhere": "yes"}})
	run("one-repository-lost", model.Fail, "Every repository", "boss/letters.git", "missing")
	run("dot-repository-emptied", model.Fail, "No repository or wiki is damaged", "boss/.dotfiles.git")
	run("dot-repository-unknown", model.Fail, "The database knows every repository", "boss/.other is not in the database")
	run("one-object-lost", model.Fail, "No repository or wiki is damaged")
	run("one-object-cut-off", model.Fail, "No repository or wiki is damaged")
	run("one-object-damaged", model.Fail, "No repository or wiki is damaged")
	run("tags-lost", model.Fail, "and every tag", "boss/letters tag v1")
	run("branches-lost", model.Fail, "the latest commit of every branch")
	run("repositories-older-than-database", model.Fail, "the latest commit of every branch")
	run("one-attachment-lost", model.Fail, "Every attachment", "1 of 6 files", "missing")
	run("one-attachment-cut-off", model.Fail, "Every attachment", "1 of 6 files", "wrong size")
	run("lfs-file-lost", model.Fail, "Every attachment", "1 of 6 files", "missing")
	run("avatars-lost", model.Fail, "Every attachment", "2 of 6 files", "missing", "gitea/avatars/", "gitea/repo-avatars/")
	run("package-cut-off", model.Fail, "Every attachment", "1 of 6 files", "wrong size")
	run("database-overwritten", model.Fail, "database is damaged")
	run("database-emptied", model.Fail, "empty file")
}
