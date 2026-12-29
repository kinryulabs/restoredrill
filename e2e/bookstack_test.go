//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"strconv"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

// The smallest thing that starts and ends like a PDF file.
var letterPDF = []byte("%PDF-1.4\n" + strings.Repeat("% Dear gran\n", 500) + "%%EOF\n")

// scanPDF is as some printers write it: lines for the printer come first. Newer PDFs end in packed data.
var scanPDF = append([]byte("\x1b%-12345X@PJL JOB\r\n@PJL ENTER LANGUAGE=PDF\r\n"), append(bytes.Repeat([]byte("%PDF-1.7\n\x01\x02\x03\n"), 300), "%%EOF\n"...)...)

// uploadForm makes the body of an upload.
func uploadForm(l *lab, fields map[string]string, field, name string, content []byte) (contentType string, body *bytes.Buffer) {
	l.Helper()
	body = &bytes.Buffer{}
	w := multipart.NewWriter(body)
	for k, v := range fields {
		l.must(w.WriteField(k, v))
	}
	part, err := w.CreateFormFile(field, name)
	l.must(err)
	_, err = part.Write(content)
	l.must(err)
	l.must(w.Close())
	return w.FormDataContentType(), body
}

// mariaDB starts a database whose names and passwords must not matter to the drill.
// The returned functions run SQL in it and dump one of its databases to a file.
func (l *lab) mariaDB(image, port string) (db string, sql func(string) string, dump func(file, database string)) {
	l.Helper()
	db = l.start("database", "--publish=127.0.0.1::"+port, "--add-host=live-db.example:127.0.0.1",
		"--env=MARIADB_ROOT_PASSWORD="+fakePassword, "--env=MARIADB_DATABASE=livedb", "--env=MARIADB_USER=liveuser", "--env=MARIADB_PASSWORD="+fakePassword, image)
	try := func(text string) (string, error) {
		return l.try(text, "podman", "exec", "--interactive", "--env=MYSQL_PWD="+fakePassword, db, "mariadb", "--host=127.0.0.1", "--user=root", "-N", "livedb")
	}
	l.wait("the database starts", func() error { _, err := try("SELECT 1"); return err })
	sql = func(text string) string {
		l.Helper()
		out, err := try(text)
		l.must(err)
		return strings.TrimSpace(out)
	}
	dump = func(file, database string) {
		l.Helper()
		l.sh("", "sh", "-ec", `podman exec --env=MYSQL_PWD="$1" "$2" mariadb-dump --single-transaction --user=root "$3" > "$4"`, "sh", fakePassword, db, database, file)
	}
	return db, sql, dump
}

func TestBookStack(t *testing.T) { testBookStack(t, release{}) }

func TestBookStackOlder(t *testing.T) {
	testBookStack(t, release{map[string]string{"version": "24.02.3"}, []string{"healthy", "one-attachment-lost"}})
}

func testBookStack(t *testing.T, live release) {
	l := newLab(t)
	l.release = live
	l.asRoot("mkdir -p bookstack dumps; chmod 777 dumps")
	db, sql, dump := l.mariaDB(l.version("bookstack", "image"), "80")
	app := l.start("bookstack", "--network=container:"+db, "--volume="+l.live+"/bookstack:/config",
		"--env=APP_URL=https://wiki.example.com", "--env=APP_KEY=base64:"+strings.Repeat("B", 43)+"=",
		"--env=DB_HOST=live-db.example", "--env=DB_DATABASE=livedb", "--env=DB_USERNAME=liveuser", "--env=DB_PASSWORD="+fakePassword,
		"docker.io/linuxserver/bookstack:"+l.version("bookstack", "version"))
	url := l.address(db, "80")
	l.wait("bookstack starts", func() error { _, err := request("GET", url+"/status", nil, nil); return err })
	dump("dumps/no-pages.sql", "livedb")

	hash := l.sh("", "podman", "exec", app, "php", "-r", `echo password_hash("`+fakePassword+`", PASSWORD_BCRYPT);`)
	sql(`INSERT INTO api_tokens (name, token_id, secret, user_id, expires_at) VALUES ('e2e', 'e2e', '` + hash + `', 1, '2100-01-01')`)
	send := func(path, contentType string, body *bytes.Buffer) string {
		l.Helper()
		var made struct{ ID int }
		l.must(json.Unmarshal([]byte(l.request("POST", url+"/api/"+path,
			map[string]string{"Authorization": "Token e2e:" + fakePassword, "Content-Type": contentType}, body)), &made))
		return strconv.Itoa(made.ID)
	}
	post := func(path string, body map[string]string) string {
		l.Helper()
		data, err := json.Marshal(body)
		l.must(err)
		return send(path, "application/json", bytes.NewBuffer(data))
	}
	upload := func(path, field, name string, fields map[string]string, content []byte) {
		l.Helper()
		contentType, body := uploadForm(l, fields, field, name, content)
		send(path, contentType, body)
	}
	post("users", map[string]string{"name": "Someone", "email": "someone@example.com"})
	book := post("books", map[string]string{"name": "Recipes"})
	bread := post("pages", map[string]string{"book_id": book, "name": "Bread é 😀", "html": "<p>Flour, water, salt</p>"})
	post("pages", map[string]string{"book_id": book, "name": "Soup", "markdown": "Water, *salt*"})
	upload("image-gallery", "image", "bread.jpg", map[string]string{"type": "gallery", "uploaded_to": bread}, photo(l, 1))
	upload("attachments", "file", "letter.pdf", map[string]string{"name": "Letter", "uploaded_to": bread}, letterPDF)
	upload("attachments", "file", "scan.pdf", map[string]string{"name": "Scan", "uploaded_to": bread}, scanPDF)
	upload("attachments", "file", "notes.txt", map[string]string{"name": "Notes", "uploaded_to": bread}, []byte("Dear gran"))
	upload("attachments", "file", "empty.txt", map[string]string{"name": "Nothing", "uploaded_to": bread}, nil)
	upload("attachments", "file", "song.mp3", map[string]string{"name": "Song", "uploaded_to": bread}, []byte("ID3 la la la"))
	post("attachments", map[string]string{"name": "A link", "uploaded_to": bread, "link": "https://example.com"})

	sql(`INSERT INTO images (name, url, path, type, created_by, updated_by, uploaded_to, created_at, updated_at) VALUES ('logo.jpg',
		'https://wiki.example.com/uploads/images/system/2026-01/logo.jpg', '/uploads/images/system/2026-01/logo.jpg', 'system', 1, 1, 0, now(), now())`)
	dump("dumps/good.sql", "livedb")
	// Root only at some hosts, and one that covers podman's networks with another password.
	sql(`CREATE USER root@'10.%' IDENTIFIED BY 'other'; GRANT ALL ON *.* TO root@'10.%' WITH GRANT OPTION;
		CREATE USER root@'127.%' IDENTIFIED BY '` + fakePassword + `'; GRANT ALL ON *.* TO root@'127.%' WITH GRANT OPTION; DROP USER root@'%'`)
	dump("dumps/all.sql", "--all-databases")
	sql("CREATE DATABASE nothing")
	dump("dumps/empty-database.sql", "nothing")
	l.stop(app)
	// Settings that only fit the live server's surroundings.
	l.asRoot(`cd bookstack/www; mkdir -p uploads/images/system/2026-01
		cp "$(find uploads/images/gallery -name '*.jpg' | head -n 1)" uploads/images/system/2026-01/logo.jpg`)
	l.asRoot(`cat >> bookstack/www/.env <<'END'
DATABASE_URL=mysql://liveuser:not-a-real-password@live-db.example/livedb
MYSQL_ATTR_SSL_CA=/certs/live-ca.pem
CACHE_DRIVER=redis
SESSION_DRIVER=redis
REDIS_SERVERS=live-redis.example:6379:0
AUTH_METHOD=ldap
LDAP_SERVER=live-ldap.example:389
APP_THEME=house
END
		mkdir bookstack/www/themes/house; echo '<?php' > bookstack/www/themes/house/functions.php`)
	sql("RENAME TABLE page_revisions TO kept; CREATE DATABASE aside; RENAME TABLE kept TO aside.kept")
	dump("dumps/table-lost.sql", "livedb")
	sql("RENAME TABLE aside.kept TO page_revisions")
	sql("UPDATE activities SET created_at = created_at + INTERVAL 8 HOUR")
	dump("dumps/time-zone.sql", "livedb")
	sql("UPDATE activities SET created_at = created_at - INTERVAL 8 HOUR")
	sql("UPDATE activities SET created_at = created_at - INTERVAL 60 DAY")
	dump("dumps/stale.sql", "livedb")
	sql("DELETE FROM users WHERE system_name IS NULL OR system_name <> 'public'")
	dump("dumps/no-users.sql", "livedb")
	l.stop(db)
	l.asRoot(`cd dumps
		head -c $(($(wc -c < good.sql) / 2)) good.sql > cut.sql
		: > empty.sql
		cp good.sql old.sql
		touch -d '30 days ago' old.sql`)

	l.backup("healthy")
	l.backup("uploads-left-out", "--exclude="+l.live+"/bookstack/www/uploads")
	l.backup("attachments-left-out", "--exclude="+l.live+"/bookstack/www/files")
	broken := func(tag, damage string) {
		l.asRoot("cp -a bookstack good; cd bookstack/www; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r bookstack; mv good bookstack")
	}
	const image = `f=$(find uploads/images/gallery -name '*.jpg' -not -path '*thumbs-*' -not -path '*scaled-*'); [ -f "$f" ]; `
	const letter = `f=$(grep -rl gran files --include='*-pdf'); [ -f "$f" ]; `
	broken("secure-images", "for d in uploads/images/*; do [ $d = uploads/images/system ] || mv $d images/; done")
	broken("only-www", "cd ..; find . -mindepth 1 -maxdepth 1 -not -name www -exec rm -r {} +")
	broken("settings-lost", "rm .env")
	broken("theme-lost", "rm -r themes/house")
	broken("logo-lost", "rm -r uploads/images/system")
	broken("files-are-error-pages", `find uploads files -type f -size +0 -exec sh -c 'echo "<!DOCTYPE html><html><body>502 Bad Gateway</body></html>" > "$1"' sh {} ';'`)
	broken("thumbnails-lost", "find uploads -type d -name 'thumbs-*' -prune -exec rm -r {} +; find uploads -type d -name 'scaled-*' -prune -exec rm -r {} +")
	broken("one-image-lost", image+`rm "$f"`)
	broken("one-image-cut-off", image+`truncate -s $(($(wc -c < "$f") - 100)) "$f"`)
	broken("one-image-scrambled", image+`head -c 5000 /dev/urandom > "$f"`)
	broken("one-attachment-lost", letter+`rm "$f"`)
	broken("one-attachment-cut-off", letter+`truncate -s 3000 "$f"`)
	broken("one-attachment-scrambled", letter+`head -c 6000 /dev/urandom > "$f"`)
	broken("one-attachment-emptied", `f=$(find files -name '*-mp3'); [ -f "$f" ]; : > "$f"`)
	broken("one-attachment-zeroed", letter+`: > "$f"; truncate -s 6000 "$f"`)

	run := func(name, tag string, want model.Status, dump string, says ...string) {
		l.Helper()
		vars := map[string]string{"data": "bookstack", "dump": "dumps/" + dump, "min_users": "2", "min_pages": "2"}
		if tag == "secure-images" {
			vars["images"] = "www/images"
		}
		if dump == "all.sql" {
			vars["database"] = "livedb"
		}
		l.drill(drill{name: name, tag: tag, recipe: "bookstack", want: want, says: says, vars: vars})
	}
	run("healthy", "healthy", model.Pass, "good.sql", "Every attachment", "All 5 files")
	run("healthy-all-databases", "healthy", model.Pass, "all.sql", "Every attachment")
	run("secure-images", "secure-images", model.Pass, "good.sql", "Every uploaded image")
	run("time-zone", "healthy", model.Pass, "time-zone.sql", "BookStack was in use")
	run("only-www", "only-www", model.Pass, "good.sql", "BookStack shows them")
	run("settings-lost", "settings-lost", model.Fail, "good.sql", "does not contain", ".env")
	run("theme-lost", "theme-lost", model.Fail, "good.sql", "pages are there", "www/themes/house")
	run("logo-lost", "logo-lost", model.Fail, "good.sql", "The logo and icons", "missing")
	run("files-are-error-pages", "files-are-error-pages", model.Fail, "good.sql", "cut off or scrambled", "-pdf")
	run("thumbnails-lost", "thumbnails-lost", model.Pass, "good.sql", "Every uploaded image")
	run("uploads-left-out", "uploads-left-out", model.Fail, "good.sql", "Every uploaded image", "is not in the backup")
	run("attachments-left-out", "attachments-left-out", model.Fail, "good.sql", "Every attachment", "is not in the backup")
	run("one-image-lost", "one-image-lost", model.Fail, "good.sql", "Every uploaded image", "missing")
	run("one-image-cut-off", "one-image-cut-off", model.Fail, "good.sql", "is cut off", ".jpg")
	run("one-image-scrambled", "one-image-scrambled", model.Fail, "good.sql", "cut off or scrambled", ".jpg")
	run("one-attachment-lost", "one-attachment-lost", model.Fail, "good.sql", "Every attachment", "1 of 5 files", "missing")
	run("one-attachment-cut-off", "one-attachment-cut-off", model.Fail, "good.sql", "is cut off", "-pdf")
	run("one-attachment-scrambled", "one-attachment-scrambled", model.Fail, "good.sql", "scrambled", "-pdf")
	run("one-attachment-emptied", "one-attachment-emptied", model.Fail, "good.sql", "is cut off", "-mp3")
	run("one-attachment-zeroed", "one-attachment-zeroed", model.Fail, "good.sql", "Every attachment", "only zeros")
	run("dump-missing", "healthy", model.Fail, "gone.sql", "does not contain", "gone.sql")
	run("dump-empty", "healthy", model.Fail, "empty.sql", "is empty")
	run("dump-cut-off", "healthy", model.Fail, "cut.sql", "stops before its end")
	run("dump-job-stopped", "healthy", model.Fail, "old.sql", "shortly before the backup", "30 days")
	run("old-data-in-a-new-dump", "healthy", model.Fail, "stale.sql", "BookStack was in use", "60 days")
	run("table-lost", "healthy", model.Fail, "table-lost.sql", "all tables of BookStack", "page_revisions is missing")
	run("no-pages", "healthy", model.Fail, "no-pages.sql", "pages are there", "has 0 pages")
	run("no-users", "healthy", model.Fail, "no-users.sql", "user accounts", "returned 0")
	run("empty-database", "healthy", model.Fail, "empty-database.sql", "has BookStack's tables in it", "returned 0")
}
