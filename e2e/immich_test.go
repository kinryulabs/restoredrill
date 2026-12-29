//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"math/rand"
	"mime/multipart"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// photo makes a real JPEG that is different for every seed.
func photo(l *lab, seed int64) []byte {
	l.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 320, 240))
	rand.New(rand.NewSource(seed)).Read(img.Pix)
	var b bytes.Buffer
	l.must(jpeg.Encode(&b, img, nil))
	return b.Bytes()
}

type photos struct {
	*lab
	url, token string
}

func (p *photos) call(method, path string, body, into any) {
	p.Helper()
	headers := map[string]string{"Authorization": "Bearer " + p.token}
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		p.must(err)
		headers["Content-Type"] = "application/json"
	}
	out := p.request(method, p.url+"/api"+path, headers, bytes.NewReader(data))
	if into != nil {
		p.must(json.Unmarshal([]byte(out), into))
	}
}

func (p *photos) logIn(email string) (user string) {
	p.Helper()
	var login struct{ AccessToken, UserID string }
	p.call("POST", "/auth/login", map[string]string{"email": email, "password": fakePassword}, &login)
	p.token = login.AccessToken
	return login.UserID
}

func (p *photos) upload(seed int64) (id string) {
	p.Helper()
	return p.send(fmt.Sprintf("holiday é %d.jpg", seed), photo(p.lab, seed))
}

func (p *photos) send(name string, data []byte) (id string) {
	p.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	now := time.Now().UTC().Format(time.RFC3339)
	p.must(form.WriteField("fileCreatedAt", now))
	p.must(form.WriteField("fileModifiedAt", now))
	if p.vars != nil { // older versions insist on these
		p.must(form.WriteField("deviceAssetId", name))
		p.must(form.WriteField("deviceId", "e2e"))
	}
	part, err := form.CreateFormFile("assetData", name)
	p.must(err)
	_, err = part.Write(data)
	p.must(err)
	p.must(form.Close())
	var asset struct{ ID string }
	p.must(json.Unmarshal([]byte(p.request("POST", p.url+"/api/assets",
		map[string]string{"Content-Type": form.FormDataContentType(), "Authorization": "Bearer " + p.token}, &body)), &asset))
	return asset.ID
}

func TestImmich(t *testing.T) { testImmich(t, release{}) }

func TestImmichOlder(t *testing.T) {
	testImmich(t, release{map[string]string{"version": "v1.136.0", "postgres": "14-vectorchord0.4.3-pgvectors0.2.0"}, []string{"healthy", "one-photo-damaged"}})
}

func testImmich(t *testing.T, live release) {
	l := newLab(t)
	l.release = live
	l.asRoot("mkdir -p immich/library outside")
	l.must(l.writeLive("outside/kept.jpg", photo(l, 100)))
	l.must(l.writeLive("outside/gone.jpg", photo(l, 101)))
	// The live names and passwords must not matter to the drill.
	db := l.start("immich-database", "--publish=127.0.0.1::2283",
		"--env=POSTGRES_DB=livephotos", "--env=POSTGRES_USER=liveuser", "--env=POSTGRES_PASSWORD="+fakePassword,
		"ghcr.io/immich-app/postgres:"+l.version("immich", "postgres"))
	l.wait("postgres starts", func() error {
		_, err := l.try("", "podman", "exec", db, "pg_isready", "--host=127.0.0.1")
		return err
	})
	redis := l.start("immich-redis", "--network=container:"+db, "docker.io/valkey/valkey:"+l.version("immich", "valkey"))
	folder, config := "/data", "/admin/config"
	if l.vars != nil {
		folder, config = "/usr/src/app/upload", "/system-config"
	}
	app := l.start("immich", "--network=container:"+db, "--volume="+l.live+"/immich/library:"+folder, "--env=IMMICH_MEDIA_LOCATION="+folder, "--volume="+l.live+"/outside:/outside",
		"--env=DB_HOSTNAME=127.0.0.1", "--env=DB_DATABASE_NAME=livephotos", "--env=DB_USERNAME=liveuser", "--env=DB_PASSWORD="+fakePassword,
		"--env=REDIS_HOSTNAME=127.0.0.1", "ghcr.io/immich-app/immich-server:"+l.version("immich", "version"))
	p := &photos{lab: l, url: l.address(db, "2283")}
	l.wait("immich starts", func() error { _, err := request("GET", p.url+"/api/server/ping", nil, nil); return err })
	query := func(text string) string {
		l.Helper()
		return strings.TrimSpace(l.sh(text, "podman", "exec", "--interactive", db, "psql", "--quiet", "--no-align", "--tuples-only",
			"--set=ON_ERROR_STOP=1", "--username=liveuser", "--dbname=livephotos"))
	}
	until := func(what, text, want string) {
		l.Helper()
		l.wait(what, func() error {
			if got := query(text); got != want {
				return fmt.Errorf("%s returned %s, not %s", text, got, want)
			}
			return nil
		})
	}
	// Immich's own dump job. It writes under another name first.
	dump := func(to string) {
		l.Helper()
		l.asRoot("rm -f immich/library/backups/*.sql.gz")
		var asked time.Time
		l.wait("immich writes a dump", func() error {
			// Older versions now and then give up: "Gzip exited with code 0 but pgdump exited with null".
			if time.Since(asked) > time.Minute {
				p.call("POST", "/jobs", map[string]string{"name": "backup-database"}, nil)
				asked = time.Now()
			}
			_, err := l.try("", "sh", "-ec", "ls immich/library/backups/immich-db-backup-*.sql.gz")
			return err
		})
		if to != "" {
			l.asRoot(`mkdir -p dumps; mv immich/library/backups/*.sql.gz "dumps/$1"`, to)
		}
	}

	p.call("POST", "/auth/admin-sign-up", map[string]string{"email": "admin@example.com", "name": "Admin", "password": fakePassword}, nil)
	admin := p.logIn("admin@example.com")
	dump("no-photos.sql.gz")
	described := p.upload(1)
	trashed := p.upload(2)
	until("details are read", `SELECT count("fileSizeInByte") FROM asset_exif`, "2")
	// A storage template moves photos from upload/ to library/. With it off again, new
	// ones stay in upload/, so there are some of both.
	var settings map[string]any
	p.call("GET", config, nil, &settings)
	settings["storageTemplate"].(map[string]any)["enabled"] = true
	p.call("PUT", config, settings, nil)
	until("photos are moved", `SELECT count(*) FROM asset WHERE "originalPath" LIKE '`+folder+`/library/%'`, "2")
	p.call("PUT", "/assets/"+described, map[string]string{"description": "Bread"}, nil)
	until("the description is in a file", `SELECT count(coalesce(f.path, to_jsonb(a) ->> 'sidecarPath')) FROM asset a
		LEFT JOIN asset_file f ON f."assetId" = a.id AND f.type::text = 'sidecar'`, "1")
	var face bytes.Buffer
	form := multipart.NewWriter(&face)
	part, err := form.CreateFormFile("file", "me.jpg")
	l.must(err)
	_, err = part.Write(photo(l, 200))
	l.must(err)
	l.must(form.Close())
	p.request("POST", p.url+"/api/users/profile-image", map[string]string{"Authorization": "Bearer " + p.token, "Content-Type": form.FormDataContentType()}, &face)
	settings["storageTemplate"].(map[string]any)["enabled"] = false
	p.call("PUT", config, settings, nil)
	p.call("POST", "/admin/users", map[string]any{"email": "someone@example.com", "name": "Someone", "password": fakePassword}, nil)
	p.logIn("someone@example.com")
	p.upload(3)
	p.upload(4)
	// A phone's motion photo: a video behind the picture. Immich takes it out into encoded-video.
	p.send("motion.jpg", []byte(l.sh("", "podman", "exec", app, "bash", "-ec", `cd /tmp
		ffmpeg=/usr/lib/jellyfin-ffmpeg/ffmpeg
		$ffmpeg -loglevel error -f lavfi -i testsrc=s=320x240 -frames:v 1 motion.jpg
		$ffmpeg -loglevel error -f lavfi -i testsrc=s=320x240:d=1:r=10 -pix_fmt yuv420p -c:v libx264 motion.mp4
		$(find /usr/src/app -path '*/bin/exiftool' | head -n 1) -q -overwrite_original \
			-XMP-GCamera:MicroVideo=1 -XMP-GCamera:MicroVideoVersion=1 -XMP-GCamera:MicroVideoOffset=$(stat -c %s motion.mp4) motion.jpg
		cat motion.jpg motion.mp4`)))
	until("the video in a motion photo is found", `SELECT count(*) FROM asset WHERE "originalPath" LIKE '`+folder+`/encoded-video/%-MP.mp4'`, "1")
	p.logIn("admin@example.com")
	p.call("DELETE", "/assets", map[string]any{"ids": []string{trashed}}, nil)
	// Files in an external library are not in Immich's folder, and one of them is gone.
	var library struct{ ID string }
	p.call("POST", "/libraries", map[string]any{"ownerId": admin, "importPaths": []string{"/outside"}}, &library)
	p.call("POST", "/libraries/"+library.ID+"/scan", nil, nil)
	until("the external library is read", `SELECT count(*) FROM asset WHERE "isExternal"`, "2")
	l.asRoot("rm outside/gone.jpg")
	p.call("POST", "/libraries/"+library.ID+"/scan", nil, nil)
	until("a file is noticed to be gone", `SELECT count(*) FROM asset WHERE "isOffline"`, "1")
	until("a photo is in the trash", `SELECT count(*) FROM asset WHERE status = 'trashed' AND NOT "isExternal"`, "1")
	until("thumbnails are made", `SELECT count(DISTINCT "assetId") >= 6 FROM asset_file WHERE type = 'thumbnail'`, "t")

	dump("")
	l.sh("", "sh", "-ec", `mkdir -p dumps; podman exec "$1" pg_dump --username=liveuser livephotos > dumps/plain.sql`, "sh", db)
	l.sh("", "sh", "-ec", `podman exec "$1" pg_dump --username=liveuser --exclude-table=activity livephotos > dumps/table-lost.sql`, "sh", db)
	// All databases, with the live passwords. The user of the drill's database may be among them.
	query("CREATE ROLE postgres SUPERUSER LOGIN PASSWORD 'live-made-up'")
	l.sh("", "sh", "-ec", `podman exec "$1" pg_dumpall --clean --if-exists --username=liveuser > dumps/all.sql`, "sh", db)
	l.sh("", "sh", "-ec", `podman exec "$1" sh -c 'createdb --username=liveuser nothing; pg_dump --username=liveuser nothing' > dumps/empty-database.sql`, "sh", db)
	l.stop(app)
	l.stop(redis)
	// Installs from before version 1.137 kept their photos under another path, and may still do.
	// The first file it lists is one of an external library.
	query(`CREATE TEMP TABLE files AS SELECT "assetId", type, path FROM asset_file;
		DELETE FROM asset_file;
		INSERT INTO asset_file ("assetId", type, path) SELECT id, 'sidecar', '/outside/kept.jpg.xmp' FROM asset WHERE "isExternal" LIMIT 1;
		INSERT INTO asset_file ("assetId", type, path) SELECT * FROM files;
		UPDATE asset SET "originalPath" = replace("originalPath", '/data/', '/usr/src/app/upload/');
		UPDATE asset_file SET path = replace(path, '/data/', '/usr/src/app/upload/');
		UPDATE "user" SET "profileImagePath" = replace("profileImagePath", '/data/', '/usr/src/app/upload/');
		UPDATE system_metadata SET value = '{"location": "/usr/src/app/upload"}' WHERE key = 'MediaLocation'`)
	l.sh("", "sh", "-ec", `podman exec "$1" pg_dump --username=liveuser livephotos > dumps/older-install.sql`, "sh", db)
	query(`UPDATE session SET "updatedAt" = now() - interval '60 days'; UPDATE asset SET "createdAt" = now() - interval '60 days'`)
	// A trigger sets updatedAt again, so the sessions have to go.
	query("DELETE FROM session")
	l.sh("", "sh", "-ec", `podman exec "$1" pg_dump --username=liveuser livephotos > dumps/stale.sql`, "sh", db)
	query(`DELETE FROM "user"`)
	l.sh("", "sh", "-ec", `podman exec "$1" pg_dump --username=liveuser livephotos > dumps/no-users.sql`, "sh", db)
	l.stop(db)
	l.asRoot(`cd dumps
		good=$(ls ../immich/library/backups/immich-db-backup-*.sql.gz)
		head -c $(($(wc -c < "$good") / 2)) "$good" > cut.sql.gz
		: > empty.sql.gz
		cp "$good" old.sql.gz
		touch -d '30 days ago' old.sql.gz`)

	// Too much for a sample of 1 MB.
	l.asRoot("for n in 1 2 3; do head -c 900000 /dev/urandom > immich/library/upload/filler$n; done")
	l.backup("healthy")
	l.backup("only-originals", "--exclude=thumbs", "--exclude=encoded-video")
	l.backup("uploads-left-out", "--exclude="+l.live+"/immich/library/upload")
	l.backup("dumps-left-out", "--exclude="+l.live+"/immich/library/backups")
	broken := func(tag, damage string) {
		l.asRoot("cp -a immich good; cd immich/library; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r immich; mv good immich")
	}
	one := `f=$(find library -name '*.jpg' | sort | head -n 1); `
	broken("one-photo-lost", one+`rm "$f"`)
	broken("one-photo-cut-off", one+`truncate -s 5000 "$f"`)
	broken("one-photo-damaged", one+`printf damaged | dd of="$f" bs=1 seek=5000 conv=notrunc 2>/dev/null`)
	broken("descriptions-lost", `find . -name '*.xmp' | grep -q .; find . -name '*.xmp' -delete`)
	broken("faces-lost", "rm -r profile")
	broken("newest-dump-empty", `: > backups/immich-db-backup-29990101T020000-v4.0.1-pg19.0.sql.gz`)

	const own = "immich/library/backups/immich-db-backup-*.sql.gz"
	run := func(name, tag string, want model.Status, dump string, says ...string) {
		vars := map[string]string{"upload": "immich/library", "dump": dump, "min_users": "2", "min_files": "5"}
		if l.vars != nil { // Immich used pg_dumpall then, whose dumps name the live database
			vars["database"] = "livephotos"
		}
		l.drill(drill{name: name, tag: tag, recipe: "immich", want: want, says: says, vars: vars})
	}
	run("descriptions-lost", "descriptions-lost", model.Fail, own, "Every profile picture", "1 of 2 files", ".xmp")
	run("table-lost", "healthy", model.Fail, "dumps/table-lost.sql", "all tables of Immich", "activity is missing")
	run("faces-lost", "faces-lost", model.Fail, own, "Every profile picture", "1 of 2 files", "profile/")
	run("healthy", "healthy", model.Pass, own, "All 5 files")
	if l.vars != nil { // a newer Immich on the live server's database, whose indexes it builds again
		l.verdict(drill{name: "healthy-upgraded-same-database", tag: "healthy", recipe: "immich", want: model.Pass, says: []string{"All 5 files"}, vars: map[string]string{
			"upload": "immich/library", "dump": own, "min_users": "2", "min_files": "5", "database": "livephotos", "postgres": l.vars["postgres"]}})
	}
	sample := func(tag string, want model.Status, says ...string) {
		l.drill(drill{name: "sample-" + tag, tag: tag, recipe: "immich", want: want, says: says, sample: "1m", vars: map[string]string{
			"upload": "immich/library", "dump": own, "min_users": "2", "min_files": "5"}})
	}
	sample("healthy", model.Pass, "All 5 files")
	sample("one-photo-lost", model.Fail, "1 of 5 files", "missing")
	sample("one-photo-cut-off", model.Fail, "1 of 5 files", "wrong size")
	run("healthy-pg_dump", "healthy", model.Pass, "dumps/plain.sql", "All 5 files")
	l.drill(drill{name: "healthy-pg_dumpall", tag: "healthy", recipe: "immich", want: model.Pass, says: []string{"All 5 files"}, vars: map[string]string{
		"upload": "immich/library", "dump": "dumps/all.sql", "database": "livephotos", "min_users": "2", "min_files": "5"}})
	run("healthy-only-originals", "only-originals", model.Pass, own, "All 5 files")
	run("healthy-older-install", "healthy", model.Pass, "dumps/older-install.sql", "All 5 files")
	run("damaged-older-install", "one-photo-damaged", model.Fail, "dumps/older-install.sql", "No original photo or video is damaged")
	run("uploads-left-out", "uploads-left-out", model.Fail, own, "3 of 5 files", "missing")
	run("one-photo-lost", "one-photo-lost", model.Fail, own, "1 of 5 files", "missing")
	run("one-photo-cut-off", "one-photo-cut-off", model.Fail, own, "1 of 5 files", "wrong size")
	run("one-photo-damaged", "one-photo-damaged", model.Fail, own, "No original photo or video is damaged")
	run("dumps-left-out", "dumps-left-out", model.Fail, own, "does not contain")
	run("newest-dump-empty", "newest-dump-empty", model.Fail, own, "is empty")
	run("dump-empty", "healthy", model.Fail, "dumps/empty.sql.gz", "is empty")
	run("dump-cut-off", "healthy", model.Fail, "dumps/cut.sql.gz", "damaged or cut off")
	run("dump-job-stopped", "healthy", model.Fail, "dumps/old.sql.gz", "shortly before the backup", "30 days")
	run("old-data-in-a-new-dump", "healthy", model.Fail, "dumps/stale.sql", "Immich was in use", "60 days")
	run("empty-database", "healthy", model.Fail, "dumps/empty-database.sql", "has Immich's tables in it", "returned 0")
	run("no-users", "healthy", model.Fail, "dumps/no-users.sql", "user accounts", "returned 0")
	run("no-photos", "healthy", model.Fail, "dumps/no-photos.sql.gz", "lists no files")
}
