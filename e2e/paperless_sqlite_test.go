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

// paper is a live Paperless-ngx with SQLite.
type paper struct {
	*lab
	app, redis, url, login string
}

// filenames asks for names that tell what a file is.
func filenames(version string) string {
	if strings.HasPrefix(version, "2.7.") {
		return "{created_year}/{title}"
	}
	return "{{ created_year }}/{{ title }}"
}

func (l *lab) paper(version string) *paper {
	l.Helper()
	l.asRoot("mkdir -p paperless/data paperless/media")
	redis := l.start("paperless-redis", "--publish=127.0.0.1::8000", "docker.io/valkey/valkey:"+recipeDefault(l.T, "paperless-sqlite", "valkey"))
	app := l.start("paperless", "--network=container:"+redis,
		"--volume="+l.live+"/paperless/data:/usr/src/paperless/data", "--volume="+l.live+"/paperless/media:/usr/src/paperless/media",
		"--env=PAPERLESS_REDIS=redis://127.0.0.1:6379", "--env=PAPERLESS_SECRET_KEY="+fakePassword,
		"--env=PAPERLESS_ADMIN_USER=boss", "--env=PAPERLESS_ADMIN_PASSWORD="+fakePassword,
		"--env=PAPERLESS_FILENAME_FORMAT="+filenames(version),
		"ghcr.io/paperless-ngx/paperless-ngx:"+version)
	p := &paper{l, app, redis, l.address(redis, "8000"), "Basic " + base64.StdEncoding.EncodeToString([]byte("boss:"+fakePassword))}
	l.wait("paperless starts", func() error { _, err := request("GET", p.url+"/accounts/login/", nil, nil); return err })
	return p
}

func (p *paper) query(text string) string {
	p.Helper()
	return strings.TrimSpace(p.sh(text, "podman", "exec", "--interactive", "--user=paperless", p.app, "python3", "-c", `
import sqlite3, sys
db = sqlite3.connect("/usr/src/paperless/data/db.sqlite3", timeout=60)
for row in db.execute(sys.stdin.read()): print(*row, sep="|")
db.commit()`))
}

func (p *paper) add(name string, data []byte) {
	p.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("document", name)
	p.must(err)
	_, err = part.Write(data)
	p.must(err)
	p.must(form.Close())
	p.request("POST", p.url+"/api/documents/post_document/", map[string]string{"Content-Type": form.FormDataContentType(), "Authorization": p.login}, &body)
}

// logo gives Paperless a logo of the user's own.
func (l *lab) logo(url, login string) {
	l.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("app_logo", "logo.jpg")
	l.must(err)
	_, err = part.Write(photo(l, 2))
	l.must(err)
	l.must(form.Close())
	l.request("PATCH", url+"/api/config/1/", map[string]string{"Content-Type": form.FormDataContentType(), "Authorization": login}, &body)
}

// read waits until Paperless has stored so many documents, one of them with an archived PDF.
func (p *paper) read(documents int) {
	p.Helper()
	p.wait("documents are read", func() error {
		if got := p.query("SELECT count(*), count(archive_filename) FROM documents_document"); got != fmt.Sprintf("%d|1", documents) {
			return fmt.Errorf("documents and archived ones: %s", got)
		}
		return nil
	})
}

// Version 3 replaces the checksums of version 2 by new ones of whatever is on disk, which
// must not hide damage.
func TestPaperlessVersion2(t *testing.T) { testPaperlessVersion2(t, "2.20.15") }

func TestPaperlessSQLiteOlder(t *testing.T) { testPaperlessVersion2(t, older("2.7.2")) }

func testPaperlessVersion2(t *testing.T, version string) {
	l := newLab(t)
	p := l.paper(version)
	p.add("Letter.txt", []byte(strings.Repeat("Dear gran\n", 500)))
	p.add("Receipt.jpg", photo(l, 1))
	p.read(2)
	l.stop(p.app)
	l.stop(p.redis)
	l.backup("healthy")
	l.asRoot(`f=$(find paperless/media/documents/originals -name 'Letter*'); printf X | dd of="$f" bs=1 seek=20 conv=notrunc 2>/dev/null
		find paperless/media/documents/archive -type f -exec truncate -s 500 {} +`)
	l.backup("damaged")
	run := func(tag, version string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: tag + "-" + version, tag: tag, recipe: "paperless-sqlite", want: want, says: says, vars: map[string]string{
			"media": "paperless/media", "data": "paperless/data", "min_documents": "2", "version": version}})
	}
	latest := recipeDefault(t, "paperless-sqlite", "version")
	for _, v := range []string{version, latest} {
		if v == latest && version != "2.20.15" { // version 3 takes over no other data
			run("healthy", v, model.Error, "login page", "set version")
			break
		}
		run("healthy", v, model.Pass)
		run("damaged", v, model.Fail, "No document is damaged", "Letter", "archive/")
	}
}

func TestPaperlessSQLite(t *testing.T) {
	l := newLab(t)
	p := l.paper(recipeDefault(t, "paperless-sqlite", "version"))
	l.backup("no-documents")
	p.add("Letter to gran é.txt", []byte(strings.Repeat("Dear gran\n", 500)))
	p.add("Recipe.txt", []byte("Flour, water, salt"))
	p.add("Old.txt", []byte("Not needed any more"))
	p.add("Receipt.jpg", photo(l, 1)) // gets an archived PDF as well
	p.read(4)
	p.logo(p.url, p.login)
	// A document in the trash still has its files, and does not count.
	l.request("DELETE", p.url+"/api/documents/"+p.query("SELECT id FROM documents_document WHERE title = 'Old'")+"/", map[string]string{"Authorization": p.login}, nil)
	l.backup("live")
	l.stop(p.app)
	l.stop(p.redis)

	l.backup("healthy")
	l.backup("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	l.backup("documents-left-out", "--exclude=documents")
	l.backup("thumbnails-left-out", "--exclude=thumbnails")
	l.backup("logo-left-out", "--exclude=logo")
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
	run("thumbnails-left-out", model.Fail, "has its thumbnail", "thumbnails/000000")
	run("logo-left-out", model.Fail, "The logo is there", "logo/")
	run("one-document-lost", model.Fail, "1 of 5 files", "Letter to gran")
	run("one-document-cut-off", model.Fail, "No document is damaged", "document 1, ", "Letter to gran")
	run("one-document-damaged", model.Fail, "No document is damaged", "document 1, ", "Letter to gran")
	run("archived-pdf-cut-off", model.Fail, "No document is damaged", "archive/", "Receipt.pdf")
	run("database-left-out", model.Fail, "does not contain", "db.sqlite3")
	run("database-overwritten", model.Fail, "database is damaged")
	run("database-cut-off", model.Fail, "damaged")
	run("database-emptied", model.Fail, "empty file")
}
