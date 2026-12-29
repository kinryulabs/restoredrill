//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestNextcloud(t *testing.T) { testNextcloud(t, recipeDefault(t, "nextcloud", "version")) }

func TestNextcloudOlder(t *testing.T) { testNextcloud(t, older("28.0.14")) }

func testNextcloud(t *testing.T, version string) {
	l := newLab(t)
	postgres := recipeDefault(t, "nextcloud", "postgres")
	l.asRoot("mkdir -p nextcloud/html")
	// The live names and passwords must not matter to the drill.
	db := l.start("database", "--publish=127.0.0.1::80", "--add-host=live-db.example:127.0.0.1",
		"--env=POSTGRES_DB=livecloud", "--env=POSTGRES_USER=liveuser", "--env=POSTGRES_PASSWORD="+fakePassword,
		"docker.io/library/postgres:"+postgres)
	l.wait("postgres starts", func() error {
		_, err := l.try("", "podman", "exec", db, "pg_isready", "--host=127.0.0.1")
		return err
	})
	app := l.start("nextcloud", "--network=container:"+db, "--volume="+l.live+"/nextcloud/html:/var/www/html",
		"--env=POSTGRES_HOST=live-db.example", "--env=POSTGRES_DB=livecloud", "--env=POSTGRES_USER=liveuser", "--env=POSTGRES_PASSWORD="+fakePassword,
		"--env=NEXTCLOUD_ADMIN_USER=admin", "--env=NEXTCLOUD_ADMIN_PASSWORD="+fakePassword,
		"docker.io/library/nextcloud:"+version+"-apache")
	url := l.address(db, "80")
	l.wait("nextcloud installs", func() error {
		out, err := request("GET", url+"/status.php", nil, nil)
		if err == nil && !strings.Contains(out, `"installed":true`) {
			err = fmt.Errorf("not installed yet: %s", out)
		}
		return err
	})
	web := func(script string) {
		l.Helper()
		l.sh("", "podman", "exec", "--user=www-data", "--env=OC_PASS="+fakePassword, app, "sh", "-ec", script)
	}
	dump := func(file, database string) {
		l.Helper()
		l.sh("", "sh", "-ec", `podman exec "$1" pg_dump --username=liveuser "$2" > "$3"`, "sh", db, database, "nextcloud/"+file)
	}

	web("php occ user:add --password-from-env someone")
	upload := func(path, body string) {
		l.Helper()
		to := "http://someone:" + fakePassword + "@" + strings.TrimPrefix(url, "http://") + "/remote.php/dav/files/someone/" + path
		if body == "" {
			l.request("MKCOL", to, nil, nil)
			return
		}
		l.request("PUT", to, nil, strings.NewReader(body))
	}
	upload("Letters", "")
	upload("Letters/to%20gran%20%C3%A9.txt", "Dear gran")
	upload("photo.jpg", strings.Repeat("not really a photo ", 5000))
	web("php cron.php")
	// Sends visitors from the login page to a server that a drill cannot reach.
	web(`php occ app:install user_oidc
		php occ user_oidc:provider sso --clientid=x --clientsecret=y --discoveryuri=https://sso.example.com/.well-known/openid-configuration
		php occ config:app:set user_oidc allow_multiple_user_backends --value=0
		php occ app:install groupfolders
		php occ groupfolders:group "$(php occ groupfolders:create Family | tail -n 1)" admin read write`)
	l.request("PUT", "http://admin:"+fakePassword+"@"+strings.TrimPrefix(url, "http://")+"/remote.php/dav/files/admin/Family/tree.txt", nil, strings.NewReader("Gran, mum, me"))
	l.sh("", "podman", "exec", db, "createdb", "--username=liveuser", "nothing")

	// As the manual says: maintenance mode on, then dump, then copy the files.
	web(`php occ maintenance:mode --on
		php -r 'include "config/config.php";
			$CONFIG["memcache.distributed"] = $CONFIG["memcache.locking"] = "\\OC\\Memcache\\Redis";
			$CONFIG["redis"] = ["host" => "live-redis.example", "port" => 6379, "password" => "not-a-real-password"];
			$CONFIG["trusted_domains"] = ["cloud.example.com"];
			$CONFIG["overwriteprotocol"] = "https";
			$CONFIG += ["log_type" => "systemd", "log_type_audit" => "systemd", "logfile" => "/var/log/cloud/cloud.log", "logfile_audit" => "/var/log/cloud/audit.log",
				"tempdirectory" => "/ssd/tmp", "cache_path" => "/ssd/cache/\$user", "updatedirectory" => "/ssd/update", "skeletondirectory" => "/srv/skeleton",
				"default_certificates_bundle_path" => "/srv/ca.crt", "openssl" => ["config" => "/srv/openssl.cnf"], "proxy" => "live-proxy.example:3128",
				"overwritehost" => "cloud.example.com", "overwritewebroot" => "/cloud", "mail_smtphost" => "live-mail.example", "theme" => "ours", "config_is_read_only" => true];
			$CONFIG["apps_paths"] = [["path" => "/srv/cloud/apps", "url" => "/apps", "writable" => false], ["path" => "/srv/cloud/custom_apps", "url" => "/custom_apps", "writable" => true]];
			file_put_contents("config/config.php", "<?php\n\$CONFIG = " . var_export($CONFIG, true) . ";\n");'
		rm config/apps.config.php # only the image has it, and it would win`)
	sql := func(text string) {
		l.Helper()
		l.sh(text, "podman", "exec", "--interactive", db, "psql", "--quiet", "--set=ON_ERROR_STOP=1", "--username=liveuser", "--dbname=livecloud")
	}
	// The data folder was moved once, and a file in a group folder was deleted since.
	sql(`INSERT INTO oc_storages (numeric_id, id, available) VALUES (-1, 'local::/old/data/', 1);
		INSERT INTO oc_filecache (storage, path, path_hash, parent, name, mimetype, mimepart, size, mtime, storage_mtime, encrypted, unencrypted_size, etag, permissions)
		SELECT -1, p, md5(p), -1, 'x', (SELECT id FROM oc_mimetypes WHERE mimetype = m), 1, 4, 1, 1, 0, 0, 'x', 31 FROM (
			SELECT '__groupfolders' AS p, 'httpd/unix-directory' AS m UNION SELECT '__groupfolders/1/gone.txt', 'text/plain') f`)
	dump("dump.sql", "livecloud")
	dump("empty-database.sql", "nothing")
	// This one also holds the live server's own users and their passwords.
	sql("CREATE ROLE postgres SUPERUSER LOGIN PASSWORD '" + fakePassword + "'")
	l.sh("", "sh", "-ec", `podman exec "$1" pg_dumpall --username=liveuser > nextcloud/all.sql`, "sh", db)
	// What the LDAP app notes when the LDAP server names a user's folder.
	sql("INSERT INTO oc_preferences (userid, appid, configkey, configvalue) VALUES ('someone', 'user_ldap', 'homePath', '/var/www/html/data/people/jdoe')")
	dump("ldap.sql", "livecloud")
	sql("DELETE FROM oc_preferences WHERE appid = 'user_ldap'")
	sql("UPDATE oc_jobs SET last_run = last_run - 30 * 86400 WHERE last_run > 0")
	dump("stale.sql", "livecloud")
	sql("DELETE FROM oc_users")
	dump("no-users.sql", "livecloud")
	l.stop(app)
	l.stop(db)

	l.asRoot(`cd nextcloud
		head -c $(($(wc -c < dump.sql) / 2)) dump.sql > cut.sql
		cp dump.sql old.sql
		touch -d '30 days ago' old.sql`)
	// Too much for a sample of 1 MB.
	l.asRoot("for n in 1 2 3; do head -c 900000 /dev/urandom > nextcloud/html/data/filler$n; done")
	l.backup("healthy")
	// Sends visitors without encryption away, and wants an encrypted connection to its database.
	l.asRoot(`cd nextcloud; cp -p html/.htaccess html/config/config.php .
		{ echo 'RewriteEngine On'; echo 'RewriteCond %{HTTPS} off [OR]'; echo 'RewriteCond %{HTTP:X-Forwarded-Proto} !https'; echo 'RewriteRule ^ https://%{HTTP_HOST}%{REQUEST_URI} [L,R=301]'; cat .htaccess; } > html/.htaccess
		sed -i "s/^.CONFIG = array *(/&\n'pgsql_ssl' => array('mode' => 'verify-full'),/" html/config/config.php
		grep -q pgsql_ssl html/config/config.php`)
	l.backup("encrypted-connections")
	l.asRoot("cd nextcloud; mv .htaccess html/; mv config.php html/config/")
	// The rest of the drills need no program files. Leaving them out is also a
	// supported way to back up, and much faster.
	var small []string
	for _, d := range []string{"3rdparty", "apps", "core", "dist", "lib", "resources", "version.php"} {
		small = append(small, "--exclude="+l.live+"/nextcloud/html/"+d)
	}
	with := func(more string) []string { return append(small[:len(small):len(small)], "--exclude="+more) }
	l.backup("small", small...)
	l.backup("files-left-out", with(l.live+"/nextcloud/html/data/someone/files")...)
	l.backup("group-folders-left-out", with("__groupfolders")...)
	l.backup("app-left-out", with("user_oidc")...)
	l.asRoot("mv nextcloud/html/custom_apps nextcloud/html/apps-extra")
	l.backup("apps-in-another-folder", small...)
	l.asRoot("mv nextcloud/html/apps-extra nextcloud/html/custom_apps; mkdir nextcloud/html/data/people; mv nextcloud/html/data/someone nextcloud/html/data/people/jdoe")
	l.backup("ldap", small...)
	l.asRoot("mv nextcloud/html/data/people/jdoe nextcloud/html/data/someone; rmdir nextcloud/html/data/people")
	l.backup("config-left-out", with("config.php")...)
	broken := func(tag, damage string) {
		photo := `f=nextcloud/html/data/someone/files/photo.jpg; `
		l.asRoot(photo + `cp -p "$f" keep; ` + damage)
		l.backup(tag, with(l.live+"/keep")...)
		l.asRoot(photo + `mv keep "$f"`)
	}
	broken("one-file-lost", `rm "$f"`)
	broken("one-file-cut-off", `truncate -s 60000 "$f"`)

	run := func(name, tag string, want model.Status, dump string, says ...string) {
		l.drill(drill{name: name, tag: tag, recipe: "nextcloud", want: want, says: says, vars: map[string]string{
			"html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/" + dump, "min_users": "2", "min_files": "3", "version": version}})
	}
	run("healthy", "healthy", model.Pass, "dump.sql")
	if version != recipeDefault(t, "nextcloud", "version") {
		run("healthy-without-program-files", "small", model.Pass, "dump.sql")
		run("app-left-out", "app-left-out", model.Fail, "dump.sql", "switched on is there", "user_oidc is missing")
		run("group-folders-left-out", "group-folders-left-out", model.Fail, "dump.sql", "missing", "__groupfolders/1/tree.txt")
		run("one-file-lost", "one-file-lost", model.Fail, "dump.sql", "missing", "someone/files/photo.jpg")
		for _, tag := range []string{"healthy", "small"} {
			l.drill(drill{name: "another-version-" + tag, tag: tag, recipe: "nextcloud", want: model.Error, says: []string{"Nextcloud runs", "set version to " + version},
				vars: map[string]string{"html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/dump.sql", "min_users": "2", "min_files": "3"}})
		}
		return
	}
	sample := func(tag string, want model.Status, says ...string) {
		l.drill(drill{name: "sample-" + tag, tag: tag, recipe: "nextcloud", want: want, says: says, sample: "1m", vars: map[string]string{
			"html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/dump.sql", "min_users": "2", "min_files": "3"}})
	}
	sample("healthy", model.Pass)
	sample("one-file-lost", model.Fail, "missing", "someone/files/photo.jpg")
	sample("one-file-cut-off", model.Fail, "wrong size", "someone/files/photo.jpg")
	run("healthy-without-program-files", "small", model.Pass, "dump.sql")
	l.drill(drill{name: "healthy-all-databases", tag: "small", recipe: "nextcloud", want: model.Pass, vars: map[string]string{
		"html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/all.sql", "database": "livecloud", "min_users": "2", "min_files": "3"}})
	run("healthy-encrypted-connections", "encrypted-connections", model.Pass, "dump.sql")
	run("healthy-apps-in-another-folder", "apps-in-another-folder", model.Pass, "dump.sql")
	run("healthy-ldap", "ldap", model.Pass, "ldap.sql")
	run("ldap-folder-lost", "small", model.Fail, "ldap.sql", "Every file the users stored", "people/jdoe/files/")
	run("app-left-out", "app-left-out", model.Fail, "dump.sql", "switched on is there", "user_oidc is missing")
	run("files-left-out", "files-left-out", model.Fail, "dump.sql", "Every file the users stored", "missing")
	run("group-folders-left-out", "group-folders-left-out", model.Fail, "dump.sql", "1 of ", "missing", "__groupfolders/1/files/tree.txt")
	run("one-file-lost", "one-file-lost", model.Fail, "dump.sql", "missing", "someone/files/photo.jpg")
	run("one-file-cut-off", "one-file-cut-off", model.Fail, "dump.sql", "wrong size", "someone/files/photo.jpg")
	run("config-left-out", "config-left-out", model.Fail, "dump.sql", "does not contain", "config.php")
	run("dump-missing", "small", model.Fail, "gone.sql", "does not contain", "gone.sql")
	run("dump-cut-off", "small", model.Fail, "cut.sql", "stops before its end")
	run("dump-job-stopped", "small", model.Fail, "old.sql", "shortly before the backup", "30 days")
	run("old-data-in-a-new-dump", "small", model.Fail, "stale.sql", "database was in use", "30 days")
	run("no-users", "small", model.Fail, "no-users.sql", "user accounts", "returned 0")
	run("empty-database", "small", model.Fail, "empty-database.sql", "has Nextcloud's tables in it", "oc_users is missing")
	l.drill(drill{name: "another-table-prefix", tag: "small", recipe: "nextcloud", want: model.Error, says: []string{"has Nextcloud's tables in it", "begin with oc_"}, vars: map[string]string{
		"html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/dump.sql", "table_prefix": "nc_", "min_users": "2", "min_files": "3"}})
	l.drill(drill{name: "unreachable-repository", recipe: "nextcloud", want: model.Error, repo: l.dir + "/not-mounted",
		says: []string{"no restic repository"}, vars: map[string]string{"html": "x", "data": "x/data", "dump": "y"}})
}
