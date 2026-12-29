package discover

import (
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sqliteDB(t *testing.T, statements ...string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "x.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var (
	giteaTables   = []string{"access", "access_token", "action", "hook_task", "lfs_meta_object", "repository", "version"}
	forgejoTables = []string{"access", "access_token", "action", "forgejo_sem_ver", "forgejo_version", "hook_task", "lfs_meta_object", "repository", "version"}
	bookTables    = []string{"activities", "bookshelves_books", "joint_permissions", "page_revisions", "users"}
)

func pressTables(prefix string) (out []string) {
	for _, t := range []string{"commentmeta", "comments", "options", "postmeta", "posts", "usermeta", "users"} {
		out = append(out, prefix+t)
	}
	return out
}

func created(t *testing.T, tables []string, more ...string) string {
	var out []string
	for _, n := range tables {
		out = append(out, "CREATE TABLE "+n+" (version TEXT)")
	}
	return sqliteDB(t, append(out, more...)...)
}

func maria(database string, tables ...string) string {
	s := "-- MariaDB dump 10.19  Distrib 11.8.2-MariaDB, for debian-linux-gnu (x86_64)\n--\n-- Host: localhost    Database: " + database +
		"\n-- ------------------------------------------------------\n-- Server version\t11.8.2-MariaDB\n\n"
	for _, t := range tables {
		s += "CREATE TABLE `" + t + "` (\n  `id` int\n);\nINSERT INTO `" + t + "` VALUES (1,'x');\n"
	}
	return s + "-- Dump completed on 2026-06-09\n"
}

func appINI(title, engine, name, file string) string {
	return "APP_NAME = " + title + "\n[server]\nLFS_JWT_SECRET = SECRET1\n[database]\nPATH = " + file + "\nDB_TYPE = " + engine +
		"\nHOST = db:5432\nNAME = " + name + "\nUSER = u\nPASSWD = `SECRET2`\n[mailer]\nNAME = SECRET3\nPASSWD = SECRET4\n"
}

const ownFile = "/data/gitea/gitea.db"

func with(tr tree, more tree) tree {
	out := maps.Clone(tr)
	maps.Copy(out, more)
	return out
}

func TestForge(t *testing.T) {
	at := func(ini, db string) tree {
		out := tree{"g/git/repositories/a/b.git/HEAD": "x", "g/gitea/conf/app.ini": ini}
		if db != "" {
			out["g/gitea/gitea.db"] = db
		}
		return out
	}
	forgejoDB := created(t, forgejoTables, "INSERT INTO forgejo_sem_ver VALUES ('16.0.2+gitea-1.22.0')")
	giteaDB := created(t, giteaTables)
	sqlite := func(title string) string { return appINI(title, "sqlite3", "gitea", ownFile) }
	pg := appINI("Our code", "postgres", "gitea", ownFile)
	my := appINI("Our code", "mysql", "gitea", ownFile)
	const isGitea, isForgejo = "Gitea: Git with a cup of tea", "Forgejo: Beyond coding. We forge."
	for name, tc := range map[string]struct {
		tree                   tree
		drill, recipe, include string
		vars, says             string
		silent                 string // must not be said
	}{
		"Forgejo": {at(sqlite(isForgejo), forgejoDB), "forgejo", "forgejo", "/g", "data=g version=16.0.2", "version: 16.0.2 # from the database", "Gitea"},
		// The name stays when a Gitea becomes a Forgejo.
		"Forgejo, once Gitea": {at(sqlite(isGitea), forgejoDB), "forgejo", "forgejo", "/g", "version=16.0.2", "", "Gitea"},
		"Gitea":               {at(sqlite("Our code"), giteaDB), "gitea", "gitea", "/g", "data=g", "version: 28.5.0 # CHECK", "Forgejo"},
		"all in the log":      {at(sqlite(isGitea), sqliteDB(t, "PRAGMA user_version = 1")), "gitea", "gitea", "/g", "", "CHECK: Only the name in its app.ini speaks for Gitea, and a Forgejo that was a Gitea once can still have it. If it is Forgejo, use the recipe forgejo.", ""},
		"by name, Forgejo":    {at(sqlite(isForgejo), "not SQLite"), "forgejo", "forgejo", "/g", "", "CHECK: Only the name in its app.ini speaks for Forgejo. If it is Gitea, use the recipe gitea.", ""},
		"nothing says":        {at(sqlite("Our code"), "cut off"), "forgejo", "forgejo", "/g", "", "CHECK: Nothing that was looked at says which. If it is Gitea, use the recipe gitea.", ""},
		"database left out":   {at(sqlite(isForgejo), ""), "forgejo", "forgejo", "/g", "", "/g/gitea/gitea.db, is not in the backup, so this drill will fail", ""},
		"database elsewhere":  {at(appINI(isGitea, "sqlite3", "", "/db/my.db"), giteaDB), "gitea", "files", "/g", "path=g", "Its SQLite database is /db/my.db", ""},
		"unknown database":    {at(appINI(isGitea, "mssql", "", ""), ""), "gitea", "files", "/g", "", "It uses mssql", ""},

		"Forgejo, PostgreSQL": {with(at(pg, ""), tree{"g.sql": pgDump("17.2", forgejoTables...) + "COPY public.forgejo_sem_ver (version) FROM stdin;\n15.0.1+gitea-1.22.0\n\\.\n"}),
			"forgejo", "forgejo-postgres", "/g /g.sql", "data=g dump=g.sql version=15.0.1 postgres=17", "", "Gitea"},
		"Forgejo, MariaDB": {with(at(my, ""), tree{"d/x.sql.gz": zip(maria("gitea", forgejoTables...) + "INSERT INTO `forgejo_sem_ver` VALUES\n('15.0.1+gitea-1.22.0');\n")}),
			"forgejo", "forgejo-mysql", "/d/x.sql.gz /g", "dump=d/x.sql.gz version=15.0.1 image=docker.io/library/mariadb:11.8", "", "Gitea"},
		// An SQLite file from before the move to a server is not the database.
		"moved to PostgreSQL":  {with(at(pg, giteaDB), tree{"g.sql": pgDump("17.2", forgejoTables...)}), "forgejo", "forgejo-postgres", "/g /g.sql", "dump=g.sql", "", ""},
		"dump of another kind": {with(at(pg, ""), tree{"g.sql": maria("gitea", forgejoTables...)}), "forgejo", "forgejo-postgres", "/g", "dump=" + FillIn, "none was found", ""},
		"no dump":              {at(pg, ""), "forgejo", "forgejo-postgres", "/g", "dump=" + FillIn, "If it is Gitea, use the recipe files", ""},
		"Gitea, PostgreSQL":    {with(at(pg, ""), tree{"g.sql": pgDump("17.2", giteaTables...)}), "gitea", "files", "/g", "path=g", "Gitea with PostgreSQL has no recipe yet", "Forgejo"},
		"perhaps Gitea, MySQL": {at(appINI(isGitea, "mysql", "", ""), ""), "gitea", "files", "/g", "path=g", "If it is Forgejo, use the recipe forgejo-mysql", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, text := tc.tree.propose(t, true, 1<<20, "/")
			want(t, got, tc.drill, tc.recipe, tc.include, strings.Fields(tc.vars)...)
			contains(t, text, tc.says)
			if tc.silent != "" && strings.Contains(text, tc.silent) {
				t.Errorf("%s in\n%s", tc.silent, text)
			}
			if strings.Contains(text, "SECRET") {
				t.Errorf("a password in\n%s", text)
			}
		})
	}

	// The dump of a Gitea without a recipe for it still gets a drill.
	got, text := with(at(pg, ""), tree{"dumps/tea.sql": pgDump("17.2", giteaTables...)}).propose(t, true, 1<<20, "/")
	want(t, got, "tea", "postgres", "/dumps/tea.sql")
	contains(t, text, "It holds Gitea's tables.")
}

func TestForgesSideBySide(t *testing.T) {
	tr := tree{}
	for app, name := range map[string]string{"a": "code_a", "b": "code_b"} {
		tr["srv/"+app+"/git/repositories/x/"] = ""
		tr["srv/"+app+"/gitea/conf/app.ini"] = appINI("x", "mysql", name, "")
		tr["dumps/"+name+"_all.sql"] = maria(name, forgejoTables...)
	}
	got, text := tr.propose(t, true, 1<<20, "/")
	want(t, got, "forgejo", "forgejo-mysql", "/dumps/code_a_all.sql /srv/a", "dump=dumps/code_a_all.sql")
	want(t, got, "forgejo-2", "forgejo-mysql", "/dumps/code_b_all.sql /srv/b", "dump=dumps/code_b_all.sql")
	contains(t, text, "from the database that its settings name")

	// The same name in both proves nothing.
	tr["srv/b/gitea/conf/app.ini"] = tr["srv/a/gitea/conf/app.ini"]
	got, text = tr.propose(t, true, 1<<20, "/")
	want(t, got, "forgejo", "forgejo-mysql", "/srv/a", "dump="+FillIn)
	want(t, got, "forgejo-2", "forgejo-mysql", "/srv/b", "dump="+FillIn)
	contains(t, text, "perhaps dumps/code_a_all.sql or dumps/code_b_all.sql")
}

func TestPaperlessDatabases(t *testing.T) {
	media := func(at string) tree {
		return tree{at + "/documents/originals/1": "x", at + "/documents/thumbnails/1": "x"}
	}
	own := created(t, []string{"documents_document"})
	other := created(t, []string{"cats"})

	got, text := with(media("p/media"), tree{"p/data/db.sqlite3": own}).propose(t, true, 1<<20, "/p")
	want(t, got, "paperless", "paperless-sqlite", "/p/data /p/media", "media=p/media", "data=p/data")
	contains(t, text, "data: p/data # its database holds Paperless's tables")
	_, text = with(media("p/media"), tree{"p/data/db.sqlite3": own}).propose(t, true, 1, "/p")
	contains(t, text, "data: p/data # CHECK: taken because it is next to the documents")
	got, _ = with(media("p/media"), tree{"p/data/db.sqlite3": other}).propose(t, true, 1<<20, "/p")
	want(t, got, "paperless", "paperless", "/p/media", "dump="+FillIn)
	got, _ = with(media("p/media"), tree{"ssd/paper/db.sqlite3": own, "ssd/cats/db.sqlite3": other}).propose(t, true, 1<<20, "/")
	want(t, got, "paperless", "paperless-sqlite", "/p/media /ssd/paper", "data=ssd/paper")
	got, text = with(media("p/media"), tree{"p/data/db.sqlite3": own, "p/db.sql": pgDump("17.1", "documents_document")}).propose(t, true, 1<<20, "/p")
	want(t, got, "paperless", "paperless", "/p/db.sql /p/media", "dump=p/db.sql")
	contains(t, text, "CHECK: there is also an SQLite database, /p/data/db.sqlite3")

	two := with(with(media("a/media"), media("b/media")), tree{"a/data/db.sqlite3": own, "b/data/db.sqlite3": own})
	got, _ = two.propose(t, true, 1<<20, "/")
	want(t, got, "paperless", "paperless-sqlite", "/a/data /a/media", "data=a/data")
	want(t, got, "paperless-2", "paperless-sqlite", "/b/data /b/media", "data=b/data")
}

func TestBookStack(t *testing.T) {
	const env = "# the root of your BookStack install\nAPP_KEY=base64:SECRET1\nDB_DATABASE=wiki\nDB_PASSWORD='SECRET2'\nSTORAGE_TYPE=%s\nMAIL_PASSWORD=SECRET3\n"
	app := func(storage string, more tree) tree {
		return with(tree{"b/www/.env": fmt.Sprintf(env, storage), "b/www/files/": "", "b/www/uploads/": "", "b/log/bookstack/": "", "d/x.sql": maria("wiki", bookTables...)}, more)
	}
	got, text := app("local", tree{"b/www/uploads/images/gallery/2026-06/a.jpg": "x"}).propose(t, true, 1<<20, "/")
	want(t, got, "bookstack", "bookstack", "/b /d/x.sql", "data=b", "dump=d/x.sql", "image=docker.io/library/mariadb:11.8", "images=")
	contains(t, text, "version: 26.12.1 # CHECK")
	if strings.Contains(text, "SECRET") || len(got) != 1 {
		t.Errorf("%d drills:\n%s", len(got), text)
	}
	got, _ = app("local_secure_restricted", nil).propose(t, true, 1<<20, "/")
	want(t, got, "bookstack", "bookstack", "/b /d/x.sql", "images=www/images")
	got, _ = app("local", tree{"b/www/images/gallery/2026-06/a.jpg": "x"}).propose(t, true, 1<<20, "/")
	want(t, got, "bookstack", "bookstack", "/b /d/x.sql", "images=www/images")
	_, text = app("local", tree{"b/www/images/gallery/a": "x", "b/www/uploads/images/gallery/a": "x"}).propose(t, true, 1<<20, "/")
	contains(t, text, "images: www/uploads/images # CHECK: there are images in www/images too")
	_, text = app("s3", nil).propose(t, true, 1<<20, "/")
	contains(t, text, "CHECK: by its .env, BookStack keeps images with a storage provider")

	// Other apps in images of the same maker have such folders too.
	got, _ = tree{"h/www/.env": "APP_NAME=Heimdall\n", "h/www/uploads/a": "x", "h/log/x": "x"}.propose(t, true, 1<<20, "/h")
	want(t, got, "h", "files", "/h")
	_, text = tree{"b/app-2026-06-01.tar.gz": "x"}.propose(t, false, 0, "")
	contains(t, text, "use a source of type archive")
	_, text = tree{"b/app.tgz": "x"}.propose(t, true, 1<<20, "/b")
	contains(t, text, "does not open")
	got, _ = tree{"www/files/a": "x", "www/framework/purifier/": ""}.propose(t, false, 0, "")
	want(t, got, "bookstack", "bookstack", "", "data=.", "dump="+FillIn)
}

const pressPHP = "<?php\ndefine( 'DB_NAME', '%s' );\ndefine( 'DB_PASSWORD', 'SECRET1' );\ndefine( 'AUTH_KEY', 'SECRET2 /* $table_prefix' );\n// $table_prefix = 'old_';\n$table_prefix = '%s';\n"

const pressDocker = "<?php\ndefine( 'DB_NAME', getenv_docker('WORDPRESS_DB_NAME', 'wordpress') );\n$table_prefix = getenv_docker('WORDPRESS_TABLE_PREFIX', 'wp_');\n"

func TestWordPress(t *testing.T) {
	got, text := with(site("w", fmt.Sprintf(pressPHP, "blog", "my_"), "7.2"), tree{"w/wp-content/backup/x.sql": maria("blog", pressTables("my_")...)}).propose(t, true, 1<<20, "/w")
	want(t, got, "wordpress", "wordpress", "/w", "html=w", "dump=w/wp-content/backup/x.sql", "version=7.2.0", "table_prefix=my_", "image=docker.io/library/mariadb:11.8")
	if strings.Contains(text, "SECRET") || strings.Contains(text, "CHECK: must") {
		t.Errorf("a password, or a needless check:\n%s", text)
	}

	// With Docker, the settings are in the container's environment.
	got, text = with(site("w", pressDocker, "7.1.4"), tree{"d.sql": maria("x", pressTables("blog_")...)}).propose(t, true, 1<<20, "/")
	want(t, got, "wordpress", "wordpress", "/d.sql /w", "version=7.1.4", "table_prefix=blog_")
	contains(t, text, "table_prefix: blog_ # from the dump")
	_, text = site("w", pressDocker, "7.3-alpha-1").propose(t, true, 1<<20, "/")
	contains(t, text, "table_prefix: wp_ # CHECK", "version: 7.2.0 # CHECK", "none was found")
	got, text = with(site("w", pressDocker, "7.2"), tree{"d.sql": maria("x", append(pressTables("a_"), pressTables("b_")...)...)}).propose(t, true, 1<<20, "/")
	want(t, got, "wordpress", "wordpress", "/d.sql /w", "table_prefix="+FillIn)
	contains(t, text, "their prefixes are a_ or b_")
	// A network of sites has one prefix.
	got, _ = with(site("w", pressDocker, "7.2"), tree{"d.sql": maria("x", append([]string{"wp_2_commentmeta", "wp_2_options", "wp_2_posts"}, pressTables("wp_")...)...)}).propose(t, true, 1<<20, "/")
	want(t, got, "wordpress", "wordpress", "/d.sql /w", "table_prefix=wp_")

	// Another site's dump is not taken, by its prefix or by its name.
	got, text = with(site("w", fmt.Sprintf(pressPHP, "blog", "my_"), "7.2"), tree{"d/x.sql": maria("shop", pressTables("shop_")...)}).propose(t, true, 1<<20, "/")
	want(t, got, "wordpress", "wordpress", "/w", "dump="+FillIn)
	want(t, got, "x", "mysql", "/d/x.sql")
	contains(t, text, "It holds WordPress's tables.")
	two := with(with(site("w/a", fmt.Sprintf(pressPHP, "one", "wp_"), "7.2"), site("w/a/blog", fmt.Sprintf(pressPHP, "two", "wp_"), "7.1.1")),
		tree{"d/1.sql": maria("one", pressTables("wp_")...), "d/2.sql": maria("two", pressTables("wp_")...)})
	got, _ = two.propose(t, true, 1<<20, "/")
	want(t, got, "wordpress", "wordpress", "/d/1.sql /w/a", "dump=d/1.sql")
	want(t, got, "wordpress-2", "wordpress", "/d/2.sql /w/a/blog", "dump=d/2.sql", "version=7.1.1")

	_, text = with(site("w", pressDocker, "7.2"), tree{"d.sql": strings.Replace(maria("", pressTables("wp_")...), "CREATE", "USE `blog`;\nCREATE", 1)}).propose(t, true, 1<<20, "/")
	contains(t, text, "dump: d.sql # holds", "database: blog # the dump creates it by this name")
	got, text = tree{"w/wp-content/uploads/a.jpg": "x"}.propose(t, true, 0, "/w")
	want(t, got, "w", "files", "/w")
	contains(t, text, "but no wp-config.php next to it")
	got, _ = tree{"wp-config.php": pressDocker, "wp-content/": ""}.propose(t, false, 0, "")
	want(t, got, "wordpress", "wordpress", "", "html=.")
}

// mysqldump writes a table's rows right behind it, so the telling tables can come late.
func TestTablesBehindManyRows(t *testing.T) {
	rows := strings.Repeat("INSERT INTO `a` VALUES (1,'"+strings.Repeat("x", 100_000)+"\\nCREATE TABLE `nc_filecache` (');\n", 30)
	dump := strings.Replace(maria("blog", pressTables("wp_")...), "CREATE", "CREATE TABLE `a` (\n);\n"+rows+"CREATE", 1)
	for _, d := range []string{dump, zip(dump)} {
		h := readHeader(t.Context(), strings.NewReader(d))
		if h.app != "wordpress" || h.cut || len(h.tables) != 8 {
			t.Errorf("%q, cut %v, %q", h.app, h.cut, h.tables)
		}
	}
}

func TestHomeAssistant(t *testing.T) {
	home := tree{"h/.HA_VERSION": "2026.6.1\n", "h/configuration.yaml": "x", "h/.storage/auth": "x", "h/home-assistant_v2.db": "x",
		"h/backups/Automatic_backup_2026.6.1_2026-06-09_04.45_00012345.tar": "x"}
	got, text := home.propose(t, true, 1<<20, "/h")
	want(t, got, "homeassistant", "homeassistant", "/h", "config=h", "version=2026.6.1")
	if strings.Contains(text, "tar files") || strings.Contains(text, "# CHECK: ") {
		t.Errorf("needless notes:\n%s", text)
	}
	odd := maps.Clone(home)
	odd["h/.HA_VERSION"] = "2026.6.1\nevil: ${x}"
	delete(odd, "h/.storage/auth")
	_, text = odd.propose(t, true, 1<<20, "/h")
	contains(t, text, "version: 2026.12.3 # CHECK", "/h/.storage is not in the backup, so this drill will fail")
	delete(odd, "h/home-assistant_v2.db")
	got, text = odd.propose(t, true, 1<<20, "/h")
	want(t, got, "homeassistant", "files", "/h")
	contains(t, text, "home-assistant_v2.db, which holds the history, is not in the backup")

	got, text = tree{"backup/Automatic_backup_2026.6.1_2026-06-09_04.45_00012345.tar": "x"}.propose(t, true, 0, "/backup")
	want(t, got, "backup", "files", "/backup")
	contains(t, text, "/backup holds backups that Home Assistant made itself, as tar files")
	got, _ = tree{"z/configuration.yaml": "x", "z/state.json": "x"}.propose(t, true, 0, "/z")
	want(t, got, "z", "files", "/z")
	got, _ = tree{".storage/a": "x", "configuration.yaml": "x", "home-assistant_v2.db": "x"}.propose(t, false, 0, "")
	want(t, got, "homeassistant", "homeassistant", "", "config=.")
}

// Names and contents of a backup can be made up to do harm.
func TestOddApps(t *testing.T) {
	odd := "a\n  evil: \"x\"\x1b[31m # ${data}"
	tr := tree{
		"1" + odd + "/git/repositories/x/": "", "1" + odd + "/gitea/conf/app.ini": appINI("x\x1b[31m", "or${x}acle\x1b[31m", "x", ""),
		"2" + odd + "/git/repositories/x/": "", "2" + odd + "/gitea/conf/app.ini": appINI("x", "sqlite3", "x", "/x\x1b[31m\u202e"),
		"3" + odd + "/wp-content/": "", "3" + odd + "/wp-config.php": fmt.Sprintf(pressPHP, odd, "x; DROP TABLE x"),
		"4" + odd + "/www/files/": "", "4" + odd + "/www/.env": "BookStack\nSTORAGE_TYPE=" + odd,
		"5" + odd + "/.HA_VERSION": odd, "5" + odd + "/home-assistant_v2.db": "x",
		"6" + odd + "/documents/originals/x": "x", "6" + odd + "/documents/archive/x": "x", "6data/db.sqlite3": "x",
	}
	got, text := tr.propose(t, true, 1<<20, "/")
	if len(got) != 6 {
		t.Errorf("%d drills", len(got))
	}
	want(t, got, "wordpress", "wordpress", "/3"+odd, "table_prefix=wp_")
	want(t, got, "homeassistant", "homeassistant", "/5"+odd, "version=2026.12.3")
	if strings.ContainsAny(text, "\x1b\u202e") || strings.Contains(text, "\n  evil") {
		t.Errorf("a name broke out:\n%q", text)
	}
}

func site(at, php, version string) tree {
	return tree{at + "/wp-config.php": php, at + "/wp-content/themes/a/style.css": "x", at + "/wp-includes/version.php": "<?php\n/**\n * @global string $wp_version\n */\n$wp_version = '" + version + "';\n"}
}
