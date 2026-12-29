//go:build e2e

package e2e

import (
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestForgejoPostgres(t *testing.T) {
	testForgejoPostgres(t, recipeDefault(t, "forgejo-postgres", "version"))
}

func TestForgejoPostgresOlder(t *testing.T) { testForgejoPostgres(t, older("7.0.16")) }

func testForgejoPostgres(t *testing.T, version string) {
	testForgejoDatabase(t, "forgejo-postgres", version, "docker.io/library/postgres:"+recipeDefault(t, "forgejo-postgres", "postgres"),
		[]string{"--env=POSTGRES_DB=liveforge", "--env=POSTGRES_USER=liveuser", "--env=POSTGRES_PASSWORD=" + fakePassword}, "postgres", "5432",
		"psql --quiet --set=ON_ERROR_STOP=1 --host=127.0.0.1 --username=liveuser --dbname=liveforge",
		"pg_dump --username=liveuser")
}

func TestForgejoMariaDB(t *testing.T) {
	testForgejoMySQL(t, recipeDefault(t, "forgejo-mysql", "image"), recipeDefault(t, "forgejo-mysql", "version"))
}

func TestForgejoMariaDBOlder(t *testing.T) {
	testForgejoMySQL(t, recipeDefault(t, "forgejo-mysql", "image"), older("7.0.16"))
}

func TestForgejoMySQL(t *testing.T) {
	testForgejoMySQL(t, recipeDefault(t, "mysql", "image"), recipeDefault(t, "forgejo-mysql", "version"))
}

func testForgejoMySQL(t *testing.T, image, version string) {
	const prepare = "export MYSQL_PWD=" + fakePassword + "; c=mariadb d=mariadb-dump; command -v $c >/dev/null || { c=mysql d=mysqldump; }; "
	testForgejoDatabase(t, "forgejo-mysql", version, image,
		[]string{"--env=MYSQL_DATABASE=liveforge", "--env=MYSQL_USER=liveuser", "--env=MYSQL_PASSWORD=" + fakePassword, "--env=MYSQL_ROOT_PASSWORD=" + fakePassword},
		"mysql", "3306", prepare+"$c --host=127.0.0.1 --user=root liveforge", prepare+"$d --single-transaction --user=root")
}

func testForgejoDatabase(t *testing.T, recipe, version, image string, env []string, kind, port, client, dumper string) {
	l := newLab(t)
	// A folder that only the app's user may enter is an ordinary setup.
	l.asRoot("mkdir -p forgejo dumps; chown 1000:1000 forgejo; chmod 750 forgejo")
	var more []string
	if kind == "postgres" {
		more = []string{"--env=FORGEJO__database__SCHEMA=forge"}
	}
	db := l.start("forgejo-database", append(append([]string{"--publish=127.0.0.1::3000"}, env...), image)...)
	sql := func(text string) error {
		_, err := l.try(text, "podman", "exec", "--interactive", db, "sh", "-ec", client)
		return err
	}
	l.wait("the database starts", func() error { return sql("SELECT 1") })
	if kind == "postgres" {
		l.must(sql("CREATE SCHEMA forge"))
	}
	app := l.start("forgejo", append(more, "--network=container:"+db, "--volume="+l.live+"/forgejo:/data",
		"--env=FORGEJO__security__INSTALL_LOCK=true", "--env=FORGEJO__server__LFS_START_SERVER=true",
		"--env=FORGEJO__database__DB_TYPE="+kind, "--env=FORGEJO__database__HOST=127.0.0.1:"+port, "--env=FORGEJO__database__NAME=liveforge",
		"--env=FORGEJO__database__USER=liveuser", "--env=FORGEJO__database__PASSWD="+fakePassword,
		"codeberg.org/forgejo/forgejo:"+version)...)
	f := &forge{lab: l, url: l.address(db, "3000"), version: version}
	l.wait("forgejo starts", func() error { _, err := request("GET", f.url+"/api/healthz", nil, nil); return err })
	git := func(script string) {
		l.Helper()
		l.sh("", "podman", "exec", "--user=git", app, "sh", "-ec", script)
	}
	dump := func(file, database string) {
		l.Helper()
		l.sh("", "sh", "-ec", `podman exec "$1" sh -ec "$2" > "dumps/$3"`, "sh", db, dumper+" "+database, file)
	}
	dump("no-users.sql", "liveforge")
	for _, name := range []string{"Boss", "someone"} {
		git("forgejo admin user create --username " + name + " --email " + name + "@example.com --password " + fakePassword + " --must-change-password=false")
	}
	dump("no-repositories.sql", "liveforge")
	f.user = "someone"
	f.addRepo("notes")
	dump("only-a-repository.sql", "liveforge")
	f.fill(git)
	dump("older.sql", "liveforge")
	f.commit("Letters", "gran.txt", strings.Repeat("Dear gran\n", 500))
	dump("good.sql", "liveforge")
	l.must(sql("CREATE DATABASE nothing"))
	// This one also holds the live server's own users and their passwords.
	all := strings.Replace(dumper, "$d ", "$d --all-databases --flush-privileges ", 1)
	if kind == "postgres" {
		l.must(sql("CREATE ROLE postgres SUPERUSER LOGIN PASSWORD '" + fakePassword + "'"))
		all = "pg_dumpall --username=liveuser"
	} else {
		// The server prefers these to root@'%' for an app in a network of podman or docker.
		l.must(sql("CREATE USER root@'10.%' IDENTIFIED BY '" + fakePassword + "'; CREATE USER root@'172.%' IDENTIFIED BY '" + fakePassword + "'"))
	}
	l.sh("", "sh", "-ec", `podman exec "$1" sh -ec "$2" > dumps/all.sql`, "sh", db, all)
	dump("empty-database.sql", "nothing")
	l.stop(app)
	const old = " = 1600000000"
	user := map[string]string{"postgres": `"user"`, "mysql": "`user`"}[kind]
	if kind == "postgres" {
		l.must(sql("ALTER DATABASE liveforge SET search_path = forge"))
	}
	l.must(sql("UPDATE repository SET updated_unix" + old + "; UPDATE action SET created_unix" + old + "; UPDATE " + user + " SET last_login_unix" + old))
	dump("stale.sql", "liveforge")
	l.stop(db)
	// The live server's surroundings must not matter to the drill.
	l.asRoot(`sed -i -e 's/^HTTP_PORT .*/HTTP_PORT = 443\nPROTOCOL = https\nCERT_FILE = \/certs\/live.pem/' forgejo/gitea/conf/app.ini
		grep -q live.pem forgejo/gitea/conf/app.ini
		printf '\n[cache]\nADAPTER = redis\nHOST = redis://live-redis.example:6379/0\n' >> forgejo/gitea/conf/app.ini
		cd dumps
		head -c $(($(wc -c < good.sql) / 2)) good.sql > cut.sql
		: > empty.sql
		cp good.sql old.sql
		touch -d '30 days ago' old.sql`)

	l.asRoot(surroundings)
	l.backup("healthy")
	l.backup("repositories-left-out", "--exclude="+l.live+"/forgejo/git")
	l.backup("attachments-left-out", "--exclude=attachments")
	broken := func(tag, damage string) {
		l.Helper()
		l.asRoot("cp -a forgejo good; cd forgejo; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r forgejo; mv good forgejo")
	}
	broken("tags-lost", "cd git/repositories/boss/letters.git; rm -r refs/tags")
	broken("secret-key-lost", "sed -i '/^SECRET_KEY/d' gitea/conf/app.ini")
	broken("one-repository-lost", "rm -r git/repositories/boss/letters.git")
	broken("one-object-lost", `cd git/repositories/boss/letters.git; f=$(find objects -type f -exec ls -S {} + | head -n 1); rm "$f"`)
	broken("dot-repository-emptied", "find git/repositories/boss/.dotfiles.git/objects -type f -delete")
	broken("one-attachment-cut-off", `truncate -s 60000 "$(find gitea/attachments -type f -size +20k)"`)
	broken("lfs-file-lost", "find git/lfs -type f -delete")
	broken("avatars-lost", "rm -r gitea/avatars gitea/repo-avatars")
	broken("package-lost", "find gitea/packages -type f -delete")

	vars := func(dump, min string) map[string]string {
		v := map[string]string{"data": "forgejo", "dump": "dumps/" + dump, "min_users": min, "min_repos": min, "version": version}
		if kind == "mysql" {
			v["image"] = image
		}
		return v
	}
	run := func(name, tag string, want model.Status, dump string, says ...string) {
		l.Helper()
		l.drill(drill{name: name, tag: tag, recipe: recipe, want: want, says: says, vars: vars(dump, "2")})
	}
	run("healthy", "healthy", model.Pass, "good.sql", "All 6 files")
	if version != recipeDefault(t, recipe, "version") {
		run("one-attachment-cut-off", "one-attachment-cut-off", model.Fail, "good.sql", "Every attachment", "1 of 6 files", "wrong size")
		run("dump-older-than-repositories", "healthy", model.Fail, "older.sql", "the latest commit of every branch", "boss/letters branch main")
		upgraded := vars("good.sql", "2")
		delete(upgraded, "version")
		l.drill(drill{name: "healthy-upgraded", tag: "healthy", recipe: recipe, want: model.Pass, vars: upgraded})
		return
	}
	everything := vars("all.sql", "2")
	everything["database"] = "liveforge"
	l.drill(drill{name: "healthy-all-databases", tag: "healthy", recipe: recipe, want: model.Pass, vars: everything})
	run("dump-older-than-repositories", "healthy", model.Fail, "older.sql", "the latest commit of every branch", "boss/letters branch main")
	// With the lowest expectations, only the repositories give it away.
	l.drill(drill{name: "dump-from-before-a-repository", tag: "healthy", recipe: recipe, want: model.Fail, vars: vars("only-a-repository.sql", "1"),
		says: []string{"The database knows every repository", "boss/letters is not in the database"}})
	run("repositories-left-out", "repositories-left-out", model.Fail, "good.sql", "Every repository", "is not in the backup")
	run("attachments-left-out", "attachments-left-out", model.Fail, "good.sql", "Every attachment", "2 of 6 files", "missing")
	run("tags-lost", "tags-lost", model.Fail, "good.sql", "and every tag", "boss/letters tag v1")
	run("secret-key-lost", "secret-key-lost", model.Fail, "good.sql", "encrypts secrets with", "app.ini has no SECRET_KEY")
	run("one-repository-lost", "one-repository-lost", model.Fail, "good.sql", "Every repository", "boss/letters.git", "missing")
	run("dot-repository-emptied", "dot-repository-emptied", model.Fail, "good.sql", "No repository or wiki is damaged", "boss/.dotfiles.git")
	run("one-object-lost", "one-object-lost", model.Fail, "good.sql", "No repository or wiki is damaged", "boss/letters.git")
	run("one-attachment-cut-off", "one-attachment-cut-off", model.Fail, "good.sql", "Every attachment", "1 of 6 files", "wrong size")
	run("lfs-file-lost", "lfs-file-lost", model.Fail, "good.sql", "Every attachment", "1 of 6 files", "git/lfs/")
	run("avatars-lost", "avatars-lost", model.Fail, "good.sql", "Every attachment", "2 of 6 files", "missing", "gitea/avatars/", "gitea/repo-avatars/")
	run("package-lost", "package-lost", model.Fail, "good.sql", "Every attachment", "1 of 6 files", "gitea/packages/")
	run("dump-missing", "healthy", model.Fail, "gone.sql", "does not contain", "gone.sql")
	run("dump-empty", "healthy", model.Fail, "empty.sql", "is empty")
	run("dump-cut-off", "healthy", model.Fail, "cut.sql", "stops before its end")
	run("dump-job-stopped", "healthy", model.Fail, "old.sql", "shortly before the backup", "30 days")
	run("old-data-in-a-new-dump", "healthy", model.Fail, "stale.sql", "Forgejo was in use")
	run("empty-database", "healthy", model.Fail, "empty-database.sql", "has Forgejo's tables in it", "returned 0")
	run("no-users", "healthy", model.Fail, "no-users.sql", "user accounts", "returned 0")
	run("no-repositories", "healthy", model.Fail, "no-repositories.sql", "Every repository", "lists no files")
}
