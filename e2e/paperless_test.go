//go:build e2e

package e2e

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"fmt"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestPaperless(t *testing.T) { testPaperless(t, recipeDefault(t, "paperless", "version")) }

func TestPaperlessOlder(t *testing.T) { testPaperless(t, older("2.7.2")) }

func testPaperless(t *testing.T, version string) {
	l := newLab(t)
	l.asRoot("mkdir -p paperless/data paperless/media dumps")
	// The live names and passwords must not matter to the drill.
	db := l.start("paperless-database", "--publish=127.0.0.1::8000",
		"--env=POSTGRES_DB=livepaper", "--env=POSTGRES_USER=liveuser", "--env=POSTGRES_PASSWORD="+fakePassword,
		"docker.io/library/postgres:"+recipeDefault(t, "paperless", "postgres"))
	l.wait("postgres starts", func() error {
		_, err := l.try("", "podman", "exec", db, "pg_isready", "--host=127.0.0.1")
		return err
	})
	redis := l.start("paperless-redis", "--network=container:"+db, "docker.io/valkey/valkey:"+recipeDefault(t, "paperless", "valkey"))
	app := l.start("paperless", "--network=container:"+db,
		"--volume="+l.live+"/paperless/data:/usr/src/paperless/data", "--volume="+l.live+"/paperless/media:/usr/src/paperless/media",
		"--env=PAPERLESS_DBENGINE=postgresql", "--env=PAPERLESS_DBHOST=127.0.0.1", "--env=PAPERLESS_DBNAME=livepaper",
		"--env=PAPERLESS_DBUSER=liveuser", "--env=PAPERLESS_DBPASS="+fakePassword, "--env=PAPERLESS_REDIS=redis://127.0.0.1:6379",
		"--env=PAPERLESS_SECRET_KEY="+fakePassword, "--env=PAPERLESS_FILENAME_FORMAT="+filenames(version),
		"--env=PAPERLESS_ADMIN_USER=boss", "--env=PAPERLESS_ADMIN_PASSWORD="+fakePassword,
		"ghcr.io/paperless-ngx/paperless-ngx:"+version)
	url := l.address(db, "8000")
	l.wait("paperless starts", func() error { _, err := request("GET", url+"/accounts/login/", nil, nil); return err })
	login := "Basic " + base64.StdEncoding.EncodeToString([]byte("boss:"+fakePassword))
	query := func(text string) string {
		l.Helper()
		return strings.TrimSpace(l.sh(text, "podman", "exec", "--interactive", db, "psql", "--quiet", "--no-align", "--tuples-only",
			"--set=ON_ERROR_STOP=1", "--username=liveuser", "--dbname=livepaper"))
	}
	dump := func(file, options string) {
		l.Helper()
		l.sh("", "sh", "-ec", `podman exec "$1" pg_dump --username=liveuser $2 > "dumps/$3"`, "sh", db, options, file)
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

	dump("no-documents.sql", "livepaper")
	add("Letter to gran é.txt", []byte(strings.Repeat("Dear gran\n", 500)))
	add("Recipe.txt", []byte("Flour, water, salt"))
	add("Receipt.jpg", photo(l, 1)) // gets an archived PDF as well
	l.wait("documents are read", func() error {
		if got := query("SELECT count(*), count(archive_filename) FROM documents_document"); got != "3|1" {
			return fmt.Errorf("documents and archived ones: %s", got)
		}
		return nil
	})
	l.logo(url, login)
	// In the trash, but still on disk.
	l.request("DELETE", url+"/api/documents/"+query("SELECT id FROM documents_document WHERE title = 'Recipe'")+"/", map[string]string{"Authorization": login}, nil)
	dump("good.sql", "livepaper")
	query(fmt.Sprintf("UPDATE documents_document SET checksum = '%x' WHERE title LIKE 'Letter%%'", md5.Sum([]byte(strings.Repeat("Dear gran\n", 500)))))
	dump("version-2.sql", "livepaper") // its checksums were MD5
	dump("good.custom", "--format=custom livepaper")
	l.sh("", "podman", "exec", db, "createdb", "--username=liveuser", "nothing")
	dump("empty-database.sql", "nothing")
	// This one also holds the live server's own users and their passwords.
	query("CREATE ROLE postgres SUPERUSER LOGIN PASSWORD '" + fakePassword + "'")
	l.sh("", "sh", "-ec", `podman exec "$1" pg_dumpall --username=liveuser > dumps/all.sql`, "sh", db)
	l.stop(app)
	l.stop(redis)
	query(`UPDATE documents_document SET modified = now() - interval '60 days';
		UPDATE documents_paperlesstask SET date_created = now() - interval '60 days'; UPDATE auth_user SET last_login = NULL`)
	dump("stale.sql", "livepaper")
	l.stop(db)
	l.asRoot(`cd dumps
		head -c $(($(wc -c < good.sql) / 2)) good.sql > cut.sql
		: > empty.sql
		cp good.sql old.sql
		touch -d '30 days ago' old.sql`)

	l.backup("healthy")
	l.backup("documents-left-out", "--exclude=documents")
	l.backup("originals-left-out", "--exclude=originals")
	l.backup("thumbnails-left-out", "--exclude=thumbnails")
	l.backup("logo-left-out", "--exclude=logo")
	broken := func(tag, damage string) {
		l.asRoot("cp -a paperless good; cd paperless/media/documents; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r paperless; mv good paperless")
	}
	const letter = `f=$(find originals -name 'Letter*'); `
	broken("one-document-lost", letter+`rm "$f"`)
	broken("one-document-cut-off", letter+`truncate -s 100 "$f"`)
	broken("one-document-damaged", letter+`printf X | dd of="$f" bs=1 seek=20 conv=notrunc 2>/dev/null`)
	broken("archived-pdf-lost", "find archive -type f -delete")
	broken("archived-pdf-cut-off", "find archive -type f -exec truncate -s 500 {} +")

	run := func(name, tag string, want model.Status, dump string, says ...string) {
		l.Helper()
		l.drill(drill{name: name, tag: tag, recipe: "paperless", want: want, says: says, vars: map[string]string{
			"media": "paperless/media", "dump": "dumps/" + dump, "min_documents": "2", "version": version}})
	}
	if version != recipeDefault(t, "paperless", "version") {
		run("healthy", "healthy", model.Pass, "good.sql", "No document is damaged")
		run("one-document-damaged", "one-document-damaged", model.Fail, "good.sql", "No document is damaged", "document 1, ", "Letter to gran")
		// Version 3 only takes over the data of version 2.20.15.
		upgraded := drill{name: "upgraded", tag: "healthy", recipe: "paperless", want: model.Error, vars: map[string]string{
			"media": "paperless/media", "dump": "dumps/good.sql", "min_documents": "2"}, says: []string{"login page", "set version"}}
		if version == "2.20.15" {
			upgraded.want, upgraded.says = model.Pass, nil
		}
		l.drill(upgraded)
		return
	}
	run("healthy", "healthy", model.Pass, "good.sql", "All 4 files")
	run("healthy-custom-format", "healthy", model.Pass, "good.custom", "All 4 files")
	l.drill(drill{name: "healthy-all-databases", tag: "healthy", recipe: "paperless", want: model.Pass, vars: map[string]string{
		"media": "paperless/media", "dump": "dumps/all.sql", "database": "livepaper", "min_documents": "2"}})
	run("healthy-version-2", "healthy", model.Pass, "version-2.sql")
	run("one-document-damaged-version-2", "one-document-damaged", model.Fail, "version-2.sql", "No document is damaged", "document 1, ", "Letter to gran")
	run("documents-left-out", "documents-left-out", model.Fail, "good.sql", "Every document", "is not in the backup")
	run("originals-left-out", "originals-left-out", model.Fail, "good.sql", "Every document", "3 of 4 files", "missing")
	run("one-document-lost", "one-document-lost", model.Fail, "good.sql", "1 of 4 files", "Letter to gran")
	run("one-document-cut-off", "one-document-cut-off", model.Fail, "good.sql", "No document is damaged", "document 1, ", "Letter to gran")
	run("one-document-damaged", "one-document-damaged", model.Fail, "good.sql", "No document is damaged", "document 1, ", "Letter to gran")
	run("archived-pdf-lost", "archived-pdf-lost", model.Fail, "good.sql", "1 of 4 files", "archive/")
	run("archived-pdf-cut-off", "archived-pdf-cut-off", model.Fail, "good.sql", "No document is damaged", "archive/", "Receipt.pdf")
	run("thumbnails-left-out", "thumbnails-left-out", model.Fail, "good.sql", "has its thumbnail", "thumbnails/000000")
	run("logo-left-out", "logo-left-out", model.Fail, "good.sql", "The logo is there", "logo/")
	run("dump-missing", "healthy", model.Fail, "gone.sql", "does not contain", "gone.sql")
	run("dump-empty", "healthy", model.Fail, "empty.sql", "is empty")
	run("dump-cut-off", "healthy", model.Fail, "cut.sql", "stops before its end")
	run("dump-job-stopped", "healthy", model.Fail, "old.sql", "shortly before the backup", "30 days")
	run("old-data-in-a-new-dump", "healthy", model.Fail, "stale.sql", "Paperless was in use", "60 days")
	run("empty-database", "healthy", model.Fail, "empty-database.sql", "has Paperless's tables in it", "returned 0")
	run("no-documents", "healthy", model.Fail, "no-documents.sql", "knows enough documents", "returned 0")
}
