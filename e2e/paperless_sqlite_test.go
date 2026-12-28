//go:build e2e

package e2e

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime/multipart"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestPaperlessSQLite(t *testing.T) {
	l := newLab(t)
	l.asRoot("mkdir -p paperless/data paperless/media")
	redis := l.start("paperless-redis", "--publish=127.0.0.1::8000", "docker.io/valkey/valkey:"+recipeDefault(t, "paperless-sqlite", "valkey"))
	app := l.start("paperless", "--network=container:"+redis,
		"--volume="+l.live+"/paperless/data:/usr/src/paperless/data", "--volume="+l.live+"/paperless/media:/usr/src/paperless/media",
		"--env=PAPERLESS_REDIS=redis://127.0.0.1:6379", "--env=PAPERLESS_SECRET_KEY="+fakePassword,
		"--env=PAPERLESS_ADMIN_USER=boss", "--env=PAPERLESS_ADMIN_PASSWORD="+fakePassword,
		"--env=PAPERLESS_FILENAME_FORMAT={{ created_year }}/{{ title }}",
		"ghcr.io/paperless-ngx/paperless-ngx:"+recipeDefault(t, "paperless-sqlite", "version"))
	url := l.address(redis, "8000")
	l.wait("paperless starts", func() error { _, err := request("GET", url+"/accounts/login/", nil, nil); return err })
	login := "Basic " + base64.StdEncoding.EncodeToString([]byte("boss:"+fakePassword))
	query := func(text string) string {
		l.Helper()
		return strings.TrimSpace(l.sh(text, "podman", "exec", "--interactive", "--user=paperless", app, "python3", "-c", `
import sqlite3, sys
db = sqlite3.connect("/usr/src/paperless/data/db.sqlite3", timeout=60)
for row in db.execute(sys.stdin.read()): print(*row, sep="|")
db.commit()`))
	}
	add := func(name string, data []byte) {
		l.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, err := form.CreateFormFile("document", name)
		l.must(err)
		_, err = part.Write(data)
		l.must(err)
		l.must(form.Close())
		l.request("POST", url+"/api/documents/post_document/", map[string]string{"Content-Type": form.FormDataContentType(), "Authorization": login}, &body)
	}

	l.backup("no-documents")
	add("Letter to gran é.txt", []byte(strings.Repeat("Dear gran\n", 500)))
	add("Recipe.txt", []byte("Flour, water, salt"))
	add("Old.txt", []byte("Not needed any more"))
	add("Receipt.jpg", photo(l, 1)) // gets an archived PDF as well
	l.wait("documents are read", func() error {
		if got := query("SELECT count(*), count(archive_filename) FROM documents_document"); got != "4|1" {
			return fmt.Errorf("documents and archived ones: %s", got)
		}
		return nil
	})
	// A document in the trash still has its files, and does not count.
	l.request("DELETE", url+"/api/documents/"+query("SELECT id FROM documents_document WHERE title = 'Old'")+"/", map[string]string{"Authorization": login}, nil)
	l.backup("live")
	l.stop(app)
	l.stop(redis)

	l.backup("healthy")
	l.backup("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	l.backup("documents-left-out", "--exclude=documents")
	l.backup("thumbnails-left-out", "--exclude=thumbnails")
	l.backup("database-left-out", "--exclude=db.sqlite3")
	broken := func(tag, damage string) {
		l.Helper()
		l.asRoot("cp -a paperless good; cd paperless; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r paperless; mv good paperless")
	}
	const letter = `cd media/documents; f=$(find originals -name 'Letter*'); `
	broken("one-document-lost", letter+`rm "$f"`)
	broken("one-document-cut-off", letter+`truncate -s 100 "$f"`)
	broken("one-document-damaged", letter+`printf X | dd of="$f" bs=1 seek=20 conv=notrunc 2>/dev/null`)
	broken("archived-pdf-cut-off", "find media/documents/archive -type f -exec truncate -s 500 {} +")
	broken("database-overwritten", "dd if=/dev/zero of=data/db.sqlite3 bs=4096 seek=12 count=8 conv=notrunc 2>/dev/null")
	broken("database-cut-off", "truncate -s 200000 data/db.sqlite3")
	broken("database-emptied", ": > data/db.sqlite3")

	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "paperless-sqlite", want: want, says: says, vars: map[string]string{
			"media": "paperless/media", "data": "paperless/data", "min_documents": "3"}})
	}
	run("healthy", model.Pass, "All 5 files")
	run("live", model.Pass, "All 5 files")
	run("no-documents", model.Fail, "knows enough documents", "returned 0")
	run("stale", model.Fail, "Paperless was in use", "60 days")
	run("documents-left-out", model.Fail, "Every document", "is not in the backup")
	run("thumbnails-left-out", model.Fail, "No document is damaged", "thumbnail 0000001.webp")
	run("one-document-lost", model.Fail, "1 of 5 files", "Letter to gran")
	run("one-document-cut-off", model.Fail, "No document is damaged", "document 1, ", "Letter to gran")
	run("one-document-damaged", model.Fail, "No document is damaged", "document 1, ", "Letter to gran")
	run("archived-pdf-cut-off", model.Fail, "No document is damaged", "archive/", "Receipt.pdf")
	run("database-left-out", model.Fail, "does not contain", "db.sqlite3")
	run("database-overwritten", model.Fail, "database is damaged")
	run("database-cut-off", model.Fail, "damaged")
	run("database-emptied", model.Fail, "empty file")
}
