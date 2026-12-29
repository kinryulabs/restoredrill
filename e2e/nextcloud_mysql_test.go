//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestNextcloudMariaDB(t *testing.T) {
	testNextcloudMySQL(t, recipeDefault(t, "nextcloud-mysql", "image"), recipeDefault(t, "nextcloud-mysql", "version"), false)
}

func TestNextcloudMariaDBOlder(t *testing.T) {
	testNextcloudMySQL(t, recipeDefault(t, "nextcloud-mysql", "image"), older("28.0.14"), false)
}

// The other product, and a server that encrypts its files.
func TestNextcloudMySQLEncrypted(t *testing.T) {
	testNextcloudMySQL(t, recipeDefault(t, "mysql", "image"), recipeDefault(t, "nextcloud-mysql", "version"), true)
}

func testNextcloudMySQL(t *testing.T, image, version string, encrypted bool) {
	l := newLab(t)
	l.asRoot("mkdir -p nextcloud/html")
	const prepare = `export MYSQL_PWD=` + fakePassword + `
		c=mariadb d=mariadb-dump; command -v $c >/dev/null || { c=mysql d=mysqldump; }
		`
	// The live names and passwords must not matter to the drill.
	db := l.start("database", "--publish=127.0.0.1::80", "--add-host=live-db.example:127.0.0.1",
		"--env=MYSQL_ROOT_PASSWORD="+fakePassword, "--env=MYSQL_DATABASE=livecloud", "--env=MYSQL_USER=liveuser", "--env=MYSQL_PASSWORD="+fakePassword,
		image, "--transaction-isolation=READ-COMMITTED")
	sql := func(text string) error {
		_, err := l.try(text, "podman", "exec", "--interactive", db, "sh", "-ec", prepare+"$c --host=127.0.0.1 --user=root livecloud")
		return err
	}
	l.wait("the database starts", func() error { return sql("SELECT 1") })
	app := l.start("nextcloud", "--network=container:"+db, "--volume="+l.live+"/nextcloud/html:/var/www/html",
		"--env=MYSQL_HOST=live-db.example", "--env=MYSQL_DATABASE=livecloud", "--env=MYSQL_USER=liveuser", "--env=MYSQL_PASSWORD="+fakePassword,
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
		l.sh("", "sh", "-ec", `podman exec "$1" sh -ec "$2" > "$3"`, "sh", db,
			prepare+"$d --single-transaction --default-character-set=utf8mb4 --user=root "+database, "nextcloud/"+file)
	}

	if encrypted {
		web("php occ app:enable encryption; php occ encryption:enable")
	} else {
		// Sends visitors from the login page to a server that a drill cannot reach.
		web(`php occ app:install user_saml
			php occ config:app:set user_saml type --value saml
			php occ saml:config:create
			php occ saml:config:set 1 --general-uid_mapping uid --idp-entityId https://idp.example.com --idp-singleSignOnService.url https://idp.example.com/sso --idp-x509cert MIIB`)
	}
	web(`php occ user:add --password-from-env someone
		php occ app:install groupfolders
		php occ groupfolders:group "$(php occ groupfolders:create Family | tail -n 1)" admin read write`)
	l.request("PUT", "http://admin:"+fakePassword+"@"+strings.TrimPrefix(url, "http://")+"/remote.php/dav/files/admin/Family/tree.txt", nil, strings.NewReader("Gran, mum, me"))
	upload := func(method, path, body string) {
		l.Helper()
		l.request(method, "http://someone:"+fakePassword+"@"+strings.TrimPrefix(url, "http://")+"/remote.php/dav/files/someone/"+path, nil, strings.NewReader(body))
	}
	upload("MKCOL", "Letters", "")
	upload("PUT", "Letters/to%20gran%20%C3%A9%20%F0%9F%98%80.txt", "Dear gran") // é and an emoji
	upload("PUT", "notes.txt", strings.Repeat("not really a note ", 5000))
	web("php cron.php")
	l.must(sql("CREATE DATABASE nothing"))

	// As the manual says: maintenance mode on, then dump, then copy the files.
	web(`php occ maintenance:mode --on
		php -r 'include "config/config.php";
			$CONFIG["memcache.distributed"] = $CONFIG["memcache.locking"] = "\\OC\\Memcache\\Redis";
			$CONFIG["redis"] = ["host" => "live-redis.example", "port" => 6379, "password" => "not-a-real-password"];
			$CONFIG["dbdriveroptions"] = [PDO::MYSQL_ATTR_SSL_CA => "/certs/live-ca.pem"];
			$CONFIG["dbreplica"] = [["host" => "live-replica.example", "user" => "liveuser", "password" => "not-a-real-password", "dbname" => "livecloud"]];
			$CONFIG["trusted_domains"] = ["cloud.example.com"];
			$CONFIG["apps_paths"] = [["path" => "/srv/cloud/apps", "url" => "/apps", "writable" => false], ["path" => "/srv/cloud/custom_apps", "url" => "/custom_apps", "writable" => true]];
			file_put_contents("config/config.php", "<?php\n\$CONFIG = " . var_export($CONFIG, true) . ";\n");'
			rm config/apps.config.php # only the image has it, and it would win`)
	// The data folder was moved once, and a file in a group folder was deleted since.
	l.must(sql(`INSERT INTO oc_storages (numeric_id, id, available) VALUES (-1, 'local::/old/data/', 1);
		INSERT INTO oc_filecache (storage, path, path_hash, parent, name, mimetype, mimepart, size, mtime, storage_mtime, encrypted, unencrypted_size, etag, permissions)
		SELECT -1, p, md5(p), -1, 'x', (SELECT id FROM oc_mimetypes WHERE mimetype = m), 1, 4, 1, 1, 0, 0, 'x', 31 FROM (
			SELECT '__groupfolders' AS p, 'httpd/unix-directory' AS m UNION SELECT '__groupfolders/1/gone.txt', 'text/plain') f`))
	dump("dump.sql", "livecloud")
	dump("empty-database.sql", "nothing")
	l.must(sql("INSERT INTO oc_preferences (userid, appid, configkey, configvalue) VALUES ('someone', 'user_ldap', 'homePath', '/var/www/html/data/people/jdoe')"))
	dump("ldap.sql", "livecloud")
	l.must(sql("DELETE FROM oc_preferences WHERE appid = 'user_ldap'"))
	// Each user has a key instead of the master key, which Nextcloud names all the same.
	l.must(sql("DELETE FROM oc_appconfig WHERE appid = 'encryption' AND configkey = 'useMasterKey'"))
	l.must(sql("INSERT INTO oc_appconfig (appid, configkey, configvalue) VALUES ('encryption', 'useMasterKey', '0')"))
	dump("user-keys.sql", "livecloud")
	l.must(sql("UPDATE oc_jobs SET last_run = last_run - 30 * 86400 WHERE last_run > 0"))
	dump("stale.sql", "livecloud")
	l.must(sql("DELETE FROM oc_users"))
	dump("no-users.sql", "livecloud")
	l.stop(app)
	l.stop(db)

	l.asRoot(`cd nextcloud
		head -c $(($(wc -c < dump.sql) / 2)) dump.sql > cut.sql
		: > empty.sql
		cp dump.sql old.sql
		touch -d '30 days ago' old.sql`)
	// The program files come from the image. Leaving them out is a supported way to back up.
	var small []string
	for _, d := range []string{"3rdparty", "apps", "core", "dist", "lib", "resources", "version.php"} {
		small = append(small, "--exclude="+l.live+"/nextcloud/html/"+d)
	}
	with := func(more string) []string { return append(small[:len(small):len(small)], "--exclude="+more) }
	l.backup("healthy", small...)
	l.backup("group-folders-left-out", with("__groupfolders")...)
	l.backup("files-left-out", with(l.live+"/nextcloud/html/data/someone/files")...)
	l.asRoot("mv nextcloud/html/custom_apps nextcloud/html/apps-extra")
	l.backup("apps-in-another-folder", small...)
	l.asRoot("mv nextcloud/html/apps-extra nextcloud/html/custom_apps; mkdir nextcloud/html/data/people; mv nextcloud/html/data/someone nextcloud/html/data/people/jdoe")
	l.backup("ldap", small...)
	l.asRoot("mv nextcloud/html/data/people/jdoe nextcloud/html/data/someone; rmdir nextcloud/html/data/people")
	l.backup("config-left-out", with("config.php")...)
	broken := func(tag, file, damage string) {
		file = "nextcloud/html/data/" + file
		l.asRoot(`f=$(ls -d "$1"); cp -p "$f" keep; echo "$f" > name; eval "$2"`, file, damage)
		l.backup(tag, append(with(l.live+"/keep"), "--exclude="+l.live+"/name")...)
		l.asRoot(`mv keep "$(cat name)"; rm name`)
	}
	const notes = "someone/files/notes.txt"
	broken("one-file-lost", notes, `rm "$f"`)
	broken("one-file-cut-off", notes, `truncate -s 60000 "$f"`)
	broken("one-file-zeroed", notes, `n=$(wc -c < "$f"); : > "$f"; truncate -s $n "$f"`)
	if encrypted {
		l.backup("keys-left-out", with("files_encryption")...)
		l.backup("master-key-left-out", with(l.live+"/nextcloud/html/data/files_encryption")...)
		l.backup("public-master-key-left-out", with("master_*.publicKey")...)
	}

	run := func(name, tag string, want model.Status, dump string, says ...string) {
		l.Helper()
		l.drill(drill{name: name, tag: tag, recipe: "nextcloud-mysql", want: want, says: says, vars: map[string]string{
			"image": image, "html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/" + dump, "min_users": "2", "min_files": "3", "version": version}})
	}
	run("healthy", "healthy", model.Pass, "dump.sql", "Every file the users stored")
	run("group-folders-left-out", "group-folders-left-out", model.Fail, "dump.sql", "missing", "__groupfolders/1/")
	if version != recipeDefault(t, "nextcloud-mysql", "version") {
		run("one-file-lost", "one-file-lost", model.Fail, "dump.sql", "missing", notes)
		l.drill(drill{name: "another-version", tag: "healthy", recipe: "nextcloud-mysql", want: model.Error, says: []string{"Nextcloud runs", "set version to " + version}, vars: map[string]string{
			"image": image, "html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/dump.sql", "min_users": "2", "min_files": "3"}})
		return
	}
	run("healthy-ldap", "ldap", model.Pass, "ldap.sql")
	run("one-file-lost", "one-file-lost", model.Fail, "dump.sql", "missing", notes)
	run("one-file-cut-off", "one-file-cut-off", model.Fail, "dump.sql", "wrong size", notes)
	run("one-file-zeroed", "one-file-zeroed", model.Fail, "dump.sql", "only zeros", notes)
	if encrypted {
		run("keys-left-out", "keys-left-out", model.Fail, "dump.sql", "Every file the users stored", "missing", "files_encryption")
		run("master-key-left-out", "master-key-left-out", model.Fail, "dump.sql", "its master key are there", "2 of 2")
		run("healthy-user-keys", "master-key-left-out", model.Pass, "user-keys.sql")
		run("public-master-key-left-out", "public-master-key-left-out", model.Fail, "dump.sql", "its master key are there", "1 of 2", ".publicKey")
		return
	}
	run("healthy-apps-in-another-folder", "apps-in-another-folder", model.Pass, "dump.sql")
	run("files-left-out", "files-left-out", model.Fail, "dump.sql", "Every file the users stored", "missing")
	run("config-left-out", "config-left-out", model.Fail, "dump.sql", "does not contain", "config.php")
	run("dump-missing", "healthy", model.Fail, "gone.sql", "does not contain", "gone.sql")
	run("dump-empty", "healthy", model.Fail, "empty.sql", "is empty")
	run("dump-cut-off", "healthy", model.Fail, "cut.sql", "stops before its end")
	run("dump-job-stopped", "healthy", model.Fail, "old.sql", "shortly before the backup", "30 days")
	run("old-data-in-a-new-dump", "healthy", model.Fail, "stale.sql", "database was in use", "30 days")
	run("no-users", "healthy", model.Fail, "no-users.sql", "user accounts", "returned 0")
	run("empty-database", "healthy", model.Fail, "empty-database.sql", "has Nextcloud's tables in it", "oc_users is missing")
	l.drill(drill{name: "another-table-prefix", tag: "healthy", recipe: "nextcloud-mysql", want: model.Error, says: []string{"has Nextcloud's tables in it", "begin with oc_"}, vars: map[string]string{
		"image": image, "html": "nextcloud/html", "data": "nextcloud/html/data", "dump": "nextcloud/dump.sql", "table_prefix": "nc_", "min_users": "2", "min_files": "3"}})
}
