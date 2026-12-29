//go:build e2e

package e2e

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestWordPress(t *testing.T) { testWordPress(t, release{}) }

func TestWordPressOlder(t *testing.T) {
	testWordPress(t, release{map[string]string{"version": "6.1.1-php7.4"}, []string{"healthy", "one-image-lost"}})
}

func testWordPress(t *testing.T, live release) {
	l := newLab(t)
	l.release = live
	l.asRoot("mkdir -p wordpress dumps; chmod 777 dumps")
	db, sql, dump := l.mariaDB(l.version("wordpress", "image"), "80")
	app := l.start("wordpress", "--network=container:"+db, "--volume="+l.live+"/wordpress:/var/www/html",
		"--env=WORDPRESS_DB_HOST=live-db.example", "--env=WORDPRESS_DB_NAME=livedb", "--env=WORDPRESS_DB_USER=liveuser",
		"--env=WORDPRESS_DB_PASSWORD="+fakePassword, "--env=WORDPRESS_TABLE_PREFIX=blog_",
		"docker.io/library/wordpress:"+l.version("wordpress", "version")+"-apache")
	url := l.address(db, "80")
	l.wait("wordpress starts", func() error { _, err := request("GET", url+"/wp-login.php", nil, nil); return err })
	// php runs a script inside WordPress, as its web server's user.
	php := func(script string) {
		l.Helper()
		const load = `<?php error_reporting(E_ERROR); define("WP_ADMIN", true); $_SERVER["HTTP_HOST"] = "blog.example.com"; $_SERVER["HTTPS"] = "on";
			require "/var/www/html/wp-load.php"; require_once ABSPATH . "wp-admin/includes/admin.php";
			register_shutdown_function(function () { if (error_get_last() && error_get_last()["type"] & E_ERROR) exit(1); });
			function ok($x) { if (is_wp_error($x) || !$x) { fwrite(STDERR, "failed: " . print_r($x, true)); exit(1); } return $x; }
			`
		l.sh(load+script, "podman", "exec", "--interactive", "--user=www-data", app, "php")
	}
	l.sh(`<?php define("WP_INSTALLING", true); $_SERVER["HTTP_HOST"] = "blog.example.com"; $_SERVER["HTTPS"] = "on"; define("WP_SITEURL", "https://blog.example.com");
		require "/var/www/html/wp-load.php"; require_once ABSPATH . "wp-admin/includes/upgrade.php";
		wp_install("Blog", "boss", "boss@example.com", true, "", "`+fakePassword+`");`,
		"podman", "exec", "--interactive", "--user=www-data", app, "php")

	dump("dumps/new-site.sql", "livedb")
	// Empty files are normal in there; plugins leave them.
	l.asRoot("mkdir -p wordpress/wp-content/uploads; : > wordpress/wp-content/uploads/index.html; chown -R --reference=wordpress/wp-content wordpress/wp-content/uploads")
	// A theme and a plugin of the owner's, an add-on for a cache server that is not
	// there, and a firewall that starts before WordPress, as Wordfence does.
	l.asRoot(`cd wordpress/wp-content
		mkdir -p themes/mine plugins/teapot plugins/bell plugins/links plugins/soap plugins/soon
		printf '/*\nTheme Name: Mine\nVersion: 1.0\n*/\n' > themes/mine/style.css
		cat > themes/mine/index.php <<'END'
<!DOCTYPE html><html><head><?php wp_head(); ?></head><body><?php while (have_posts()) { the_post(); the_title(); the_content(); } wp_footer(); ?></body></html>
END
		printf '<?php\nfunction gmp_boil() { return str_repeat("hot ", 40 << 20); }\n' > plugins/teapot/kettle.php
		# Needs more memory than the image allows.
		printf '<?php\n/* Plugin Name: Teapot */\n@include __DIR__ . "/kettle.php";\nerror_log("Class \"Redis\" not found, going on without");\nadd_action("wp_footer", function () { echo strlen(gmp_boil()); });\n' > plugins/teapot/teapot.php
		printf '<?php\n/* Plugin Name: Bell */\n' > plugins/bell/bell.php
		printf '<?php\n/* Plugin Name: Soap */\nadd_action("init", function () { new SoapClient(null, ["location" => "http://x/", "uri" => "x"]); });\n' > plugins/soap/soap.php
		printf '<?php\n/* Plugin Name: Links */\nadd_action("template_redirect", function () { if (is_singular()) { wp_redirect("https://shop.example.net/things/"); exit; } });\n' > plugins/links/links.php
		printf '<?php\n/* Plugin Name: Soon */\nadd_action("template_redirect", function () { status_header(503); echo "<!doctype html><html><body>Under construction</body></html>"; exit; });\n' > plugins/soon/soon.php
		chown -R --reference=. themes/mine plugins`)
	php(`switch_theme("mine"); ok(activate_plugin("teapot/teapot.php") === null);
		update_option("permalink_structure", "/%postname%/"); global $wp_rewrite; $wp_rewrite->init(); flush_rewrite_rules();
		ok(wp_insert_user(["user_login" => "someone", "user_email" => "someone@example.com", "user_pass" => "` + fakePassword + `"]));
		ok(wp_insert_post(["post_title" => "Bread é 😀", "post_content" => "Flour, water, salt", "post_status" => "publish"], true));
		wp_version_check(); wp_update_plugins(); wp_update_themes();`)
	for name, content := range map[string][]byte{"bread é.jpg": photo(l, 1), "letter.pdf": letterPDF, "scan.pdf": scanPDF, "notes.txt": []byte(strings.Repeat("Dear gran\n", 500))} {
		l.must(l.writeLive("upload", content))
		l.sh("", "podman", "cp", l.live+"/upload", app+":/tmp/upload")
		php(fmt.Sprintf(`$made = ok(wp_upload_bits(%q, null, file_get_contents("/tmp/upload")));
			ok(empty($made["error"]));
			$id = ok(wp_insert_attachment(["post_title" => "file", "post_mime_type" => $made["type"], "post_status" => "inherit"], $made["file"], 0, true));
			wp_update_attachment_metadata($id, wp_generate_attachment_metadata($id, $made["file"]));`, name))
	}
	l.sh("", "rm", "upload")
	// A club that mostly uploads minutes. WordPress makes previews of a PDF, and a plugin
	// other formats of an image; only their names tell what they belong to.
	php(`foreach (range("a", "l") as $x) {
			$made = ok(wp_upload_bits("minutes-$x.pdf", null, file_get_contents("/tmp/upload")));
			ok(wp_insert_attachment(["post_title" => "file", "post_mime_type" => "application/pdf", "post_status" => "inherit"], $made["file"], 0, true));
			$dir = dirname($made["file"]);
			foreach (["-pdf", "-pdf-212x300", "-300x225-jpg"] as $more) ok(copy(glob("$dir/bread*-150x150.jpg")[0], "$dir/minutes-$x$more.jpg"));
		}`)
	if got := sql("SELECT count(*) FROM blog_postmeta WHERE meta_value LIKE '%medium%' AND meta_value LIKE '%\"filesize\"%'"); got != "1" {
		l.Fatalf("%s images have smaller copies, want 1", got)
	}

	dump("dumps/good.sql", "livedb")
	dump("dumps/all.sql", "--all-databases")
	sql("CREATE DATABASE nothing")
	dump("dumps/empty-database.sql", "nothing")
	// variant dumps the live database with a change made to it.
	variant := func(file, change string) {
		l.Helper()
		sql("DROP DATABASE IF EXISTS variant; CREATE DATABASE variant")
		l.sh("", "sh", "-ec", `podman exec --interactive --env=MYSQL_PWD="$1" "$2" mariadb --user=root variant < dumps/good.sql`, "sh", fakePassword, db)
		sql("USE variant; " + change)
		dump("dumps/"+file, "variant")
	}
	const address = " WHERE option_name IN ('home', 'siteurl')"
	const noNotes = `DELETE FROM blog_options WHERE option_name LIKE '\_site\_transient\_%'; `
	const longAgo = `UPDATE blog_posts SET post_modified_gmt = post_modified_gmt - INTERVAL 60 DAY;
		UPDATE blog_comments SET comment_date_gmt = comment_date_gmt - INTERVAL 60 DAY; `
	const oldPlan = `UPDATE blog_options SET option_value = regexp_replace(option_value, 'i:1[0-9]{9};', concat('i:', unix_timestamp() - 60 * 86400, ';')) WHERE option_name = 'cron'; `
	variant("subfolder.sql", "UPDATE blog_options SET option_value = 'https://blog.example.com/blog'"+address)
	variant("other-address.sql", "UPDATE blog_options SET option_value = 'http://old.example.com'"+address)
	variant("cache-server.sql", noNotes+longAgo)
	variant("cache-server-stale.sql", noNotes+longAgo+oldPlan)
	variant("plugin-deleted.sql", `UPDATE blog_options SET option_value = 'a:2:{i:0;s:17:"teapot/teapot.php";i:1;s:19:"hello-old/hello.php";}' WHERE option_name = 'active_plugins'`)
	variant("links.sql", `UPDATE blog_options SET option_value = 'a:1:{i:0;s:15:"links/links.php";}' WHERE option_name = 'active_plugins'`)
	variant("soap.sql", `UPDATE blog_options SET option_value = 'a:1:{i:0;s:13:"soap/soap.php";}' WHERE option_name = 'active_plugins'`)
	variant("soon.sql", `UPDATE blog_options SET option_value = 'a:1:{i:0;s:13:"soon/soon.php";}' WHERE option_name = 'active_plugins'`)
	// A plugin that uses pictures on other servers, and an entry as very old versions wrote them.
	variant("odd-uploads.sql", `CREATE TEMPORARY TABLE one AS SELECT * FROM blog_posts WHERE post_type = 'attachment' LIMIT 1; UPDATE one SET ID = 77777;
		INSERT INTO blog_posts SELECT * FROM one;
		INSERT INTO blog_postmeta (post_id, meta_key, meta_value) VALUES (77777, '_wp_attached_file', 'https://cdn.example.net/a.jpg');
		UPDATE blog_postmeta SET meta_value = concat('/home/me/public_html/wp-content/uploads/', meta_value)
		WHERE meta_key = '_wp_attached_file' AND (meta_value LIKE '%letter.pdf' OR meta_value LIKE '%bread%')`)
	variant("table-lost.sql", "DROP TABLE blog_terms")
	variant("table-emptied.sql", "TRUNCATE blog_term_taxonomy")
	variant("no-administrator.sql", "TRUNCATE blog_usermeta")
	variant("upload-path.sql", "UPDATE blog_options SET option_value = 'files' WHERE option_name = 'upload_path'")
	// The tables have hardly changed since, and an older WordPress refuses newer ones.
	variant("older-php.sql", "UPDATE blog_options SET option_value = '53496' WHERE option_name = 'db_version'")
	// Makes it a network of sites, as "Network Setup" does.
	php(`require_once ABSPATH . "wp-admin/includes/upgrade.php"; require_once ABSPATH . "wp-admin/includes/network.php";
		foreach ($wpdb->tables("ms_global") as $short => $name) $wpdb->$short = $name;
		install_network();
		populate_network(1, "blog.example.com", "boss@example.com", "Net", "/", false);
		$wpdb->query("DELETE FROM blog_sitemeta WHERE meta_key = 'active_sitewide_plugins'");
		ok($wpdb->insert("blog_sitemeta", ["site_id" => 1, "meta_key" => "active_sitewide_plugins", "meta_value" => serialize(["bell/bell.php" => time()])]));
		ok($wpdb->insert("blog_sitemeta", ["site_id" => 1, "meta_key" => "_site_transient_update_core", "meta_value" => serialize((object) ["last_checked" => time() + 60])]));`)
	dump("dumps/network.sql", "livedb")
	sql("UPDATE blog_usermeta SET meta_key = 'kept' WHERE meta_key = 'blog_capabilities'")
	dump("dumps/super-admin.sql", "livedb")
	sql("UPDATE blog_usermeta SET meta_key = 'blog_capabilities' WHERE meta_key = 'kept'")
	sql("UPDATE blog_sitemeta SET meta_value = replace(meta_value, 'last_checked\";i:1', 'last_checked\";i:') WHERE meta_key = '_site_transient_update_core'")
	dump("dumps/once-network.sql", "livedb")
	sql("RENAME TABLE blog_blogs TO kept")
	dump("dumps/no-list-of-sites.sql", "livedb")
	sql("RENAME TABLE kept TO blog_blogs")
	sql(`CREATE TABLE keep AS SELECT * FROM blog_posts; UPDATE blog_posts SET post_status = 'draft'`)
	dump("dumps/no-posts.sql", "livedb")
	sql("DROP TABLE blog_posts; RENAME TABLE keep TO blog_posts; " + longAgo + oldPlan + `
		UPDATE blog_options SET option_value = regexp_replace(option_value, '"last_checked";i:[0-9]+', concat('"last_checked";i:', unix_timestamp() - 60 * 86400))
		WHERE option_name LIKE '\_site\_transient\_update\_%'`)
	dump("dumps/stale.sql", "livedb")
	sql("DELETE FROM blog_users")
	dump("dumps/no-users.sql", "livedb")
	l.stop(app)
	l.stop(db)
	// Things that only work on the live server.
	l.asRoot(`cd wordpress
		echo '<?php throw new Exception("the cache server is not there");' | tee wp-content/object-cache.php > wp-content/advanced-cache.php
		echo '<?php define("DB_HOST", "live-db.example");' > firewall.php
		echo "php_value auto_prepend_file /var/www/html/firewall.php" >> .htaccess
		grep -q postname .htaccess || grep -q RewriteRule .htaccess
		echo 'Header always set X-Frame-Options "SAMEORIGIN"' >> .htaccess
		printf 'AuthType Basic\nAuthName Members\nAuthUserFile /home/live/.htpasswd\nRequire valid-user\n' >> .htaccess
		# A sound file that was written without going back to note its length.
		{ printf 'RIFF\377\377\377\377WAVEfmt \020\0\0\0\001\0\001\0\100\037\0\0\200\076\0\0\002\0\020\0data\377\377\377\377'; head -c 20000 /dev/urandom; } > wp-content/uploads/talk.wav
		sed -i "s/^<?php/&\ndefine('WP_CACHE', true);\ndefine('MYSQL_CLIENT_FLAGS', MYSQLI_CLIENT_SSL);/" wp-config.php
		cd ../dumps
		head -c $(($(wc -c < good.sql) / 2)) good.sql > cut.sql
		: > empty.sql
		cp good.sql old.sql
		touch -d '30 days ago' old.sql`)

	// The program files come from the image. Leaving them out is a common way to back up.
	program := []string{"--exclude=" + l.live + "/wordpress/wp-admin", "--exclude=" + l.live + "/wordpress/wp-includes", "--exclude=" + l.live + "/wordpress/index.php"}
	content := l.live + "/wordpress/wp-content/"
	l.backup("healthy")
	l.backup("program-left-out", program...)
	l.backup("uploads-left-out", "--exclude="+content+"uploads")
	l.backup("settings-left-out", "--exclude=wp-config.php")
	l.backup("themes-left-out", append(program, "--exclude="+content+"themes")...)
	l.backup("plugins-left-out", append(program, "--exclude="+content+"plugins")...)
	broken := func(tag, damage string) {
		l.asRoot("cp -a wordpress good; cd wordpress/wp-content/uploads; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r wordpress; mv good wordpress")
	}
	image := `f=$(find . -name 'bread*.jpg' -not -name '*x*.jpg'); [ -f "$f" ]; `
	letter := `f=$(find . -name letter.pdf); [ -f "$f" ]; `
	notes := `f=$(find . -name notes.txt); [ -f "$f" ]; `
	broken("one-image-lost", image+`rm "$f"`)
	broken("one-image-cut-off", image+`truncate -s $(($(wc -c < "$f") - 100)) "$f"`)
	broken("small-images-lost", "find . -name 'bread*x*.jpg' -delete")
	broken("one-document-lost", letter+`rm "$f"`)
	broken("one-document-cut-off", letter+`truncate -s 3000 "$f"`)
	broken("one-text-cut-off", notes+`truncate -s 3000 "$f"`)
	broken("one-drawing-emptied", ": > logo.svg")
	broken("one-image-scrambled", image+`head -c 5000 /dev/urandom > "$f"`)
	broken("one-image-shrunk-by-a-plugin", image+`cp "$(find . -name 'bread*x*.jpg' | head -n 1)" "$f"`)
	broken("images-are-error-pages", `find . -name '*.jpg' -exec sh -c 'echo "<!DOCTYPE html><html><body>502 Bad Gateway</body></html>" > "$1"' sh {} ';'`)
	broken("subfolder", `cat > ../../.htaccess <<'END'
RewriteEngine On
RewriteBase /blog/
RewriteRule ^index\.php$ - [L]
RewriteCond %{REQUEST_FILENAME} !-f
RewriteCond %{REQUEST_FILENAME} !-d
RewriteRule . /blog/index.php [L]
END`)
	broken("address-in-settings", `sed -i "s/^<?php/&\ndefine('WP_HOME', 'https:\/\/www.example.com:8443');\ndefine('WP_SITEURL', WP_HOME);/" ../../wp-config.php; grep -q 8443 ../../wp-config.php`)
	broken("https-forced", `printf 'RewriteEngine On\nRewriteCond %%{HTTPS} off\nRewriteRule ^(.*)$ https://%%{HTTP_HOST}%%{REQUEST_URI} [L,R=301]\n' | cat - ../../.htaccess > ../../new; mv ../../new ../../.htaccess`)
	broken("nginx", "rm ../../.htaccess")
	const network = `sed -i "s/^<?php/&\ndefine('MULTISITE', true); define('SUBDOMAIN_INSTALL', false); define('DOMAIN_CURRENT_SITE', 'blog.example.com'); define('PATH_CURRENT_SITE', '\/'); define('SITE_ID_CURRENT_SITE', 1); define('BLOG_ID_CURRENT_SITE', 1);/" ../../wp-config.php; grep -q MULTISITE ../../wp-config.php; `
	broken("network", network)
	broken("network-in-environment-plugin-lost", "rm -r ../plugins/bell; grep -q WORDPRESS_CONFIG_EXTRA ../../wp-config.php")
	broken("network-plugin-lost", network+"rm -r ../plugins/bell")
	broken("plugin-file-lost", "rm ../plugins/teapot/kettle.php")
	broken("file-outside", `sed -i "s/^<?php/&\nrequire '\/home\/live\/passwords.php';/" ../../wp-config.php; grep -q passwords.php ../../wp-config.php`)
	broken("unknown-module", "echo PagespeedEnabled on >> ../../.htaccess")
	broken("upload-path", "mv ../uploads ../../files")
	broken("theme-damaged", "echo '<?php }' > ../themes/mine/index.php")

	run := func(name, tag string, want model.Status, dump string, says ...string) {
		l.Helper()
		l.drill(drill{name: name, tag: tag, recipe: "wordpress", want: want, says: says, vars: map[string]string{
			"html": "wordpress", "dump": "dumps/" + dump, "table_prefix": "blog_", "min_users": "2", "min_posts": "1"}})
	}
	with := func(name, tag string, want model.Status, dump string, more map[string]string, says ...string) {
		l.Helper()
		vars := map[string]string{"html": "wordpress", "dump": "dumps/" + dump, "table_prefix": "blog_"}
		maps.Copy(vars, more)
		l.drill(drill{name: name, tag: tag, recipe: "wordpress", want: want, says: says, vars: vars})
	}
	run("healthy", "healthy", model.Pass, "good.sql", "Every upload", "All 16 files")
	with("healthy-all-databases", "healthy", model.Pass, "all.sql", map[string]string{"database": "livedb"}, "Visitors see the site")
	run("program-left-out", "program-left-out", model.Pass, "good.sql", "Visitors see the site")
	run("one-image-shrunk-by-a-plugin", "one-image-shrunk-by-a-plugin", model.Pass, "good.sql", "Every upload")
	run("subfolder", "subfolder", model.Pass, "subfolder.sql", "Visitors see the site")
	run("address-in-settings", "address-in-settings", model.Pass, "other-address.sql", "Visitors see the site")
	run("https-forced", "https-forced", model.Pass, "good.sql", "Visitors see the site")
	run("nginx", "nginx", model.Pass, "good.sql", "Visitors see the site")
	run("newest-page-elsewhere", "healthy", model.Pass, "links.sql", "Visitors see the site")
	run("php-extension-missing", "healthy", model.Error, "soap.sql", "could not be tested", "SoapClient")
	run("under-construction", "healthy", model.Error, "soon.sql", "could not be tested", "closed for now")
	run("odd-uploads", "healthy", model.Pass, "odd-uploads.sql", "Every upload", "All 16 files")
	with("another-prefix", "healthy", model.Error, "good.sql", map[string]string{"table_prefix": "wp_"}, "could not be tested", "begin with blog_")
	run("plugin-file-lost", "plugin-file-lost", model.Fail, "good.sql", "Visitors see the site", "the front page")
	run("network", "network", model.Pass, "network.sql", "all active plugins")
	run("network-without-its-sites", "healthy", model.Fail, "no-list-of-sites.sql", "all tables of WordPress", "blog_blogs is missing")
	run("network-super-admin", "network", model.Pass, "super-admin.sql", "administer the site")
	run("network-in-environment-plugin-lost", "network-in-environment-plugin-lost", model.Fail, "network.sql", "all active plugins", "bell/bell.php is missing")
	run("once-network-in-environment", "network-in-environment-plugin-lost", model.Pass, "once-network.sql", "all active plugins")
	run("network-plugin-lost", "network-plugin-lost", model.Fail, "network.sql", "all active plugins", "bell/bell.php is missing")
	run("cache-server", "healthy", model.Pass, "cache-server.sql", "site was in use")
	run("cache-server-stale", "healthy", model.Fail, "cache-server-stale.sql", "site was in use", "60 days")
	with("older-php", "program-left-out", model.Pass, "older-php.sql", map[string]string{"version": "6.1.1-php7.4"})
	with("upload-path", "upload-path", model.Pass, "upload-path.sql", map[string]string{"uploads": "files"}, "All 16 files")
	run("plugin-deleted", "healthy", model.Fail, "plugin-deleted.sql", "all active plugins", "hello-old/hello.php is missing")
	with("plugin-deleted-long-ago", "healthy", model.Pass, "plugin-deleted.sql", map[string]string{"max_plugins_missing": "1"})
	run("file-outside", "file-outside", model.Error, "good.sql", "could not be tested", "outside its folder: /home/live/passwords.php")
	run("unknown-module", "unknown-module", model.Error, "good.sql", "could not be tested", "PagespeedEnabled")
	run("table-lost", "healthy", model.Fail, "table-lost.sql", "all tables of WordPress", "blog_terms is missing")
	run("table-emptied", "healthy", model.Fail, "table-emptied.sql", "all tables of WordPress", "blog_term_taxonomy is empty")
	run("no-administrator", "healthy", model.Fail, "no-administrator.sql", "administer the site", "no account is an administrator")
	run("images-are-error-pages", "images-are-error-pages", model.Fail, "good.sql", "cut off or scrambled", ".jpg")
	with("new-site", "healthy", model.Fail, "new-site.sql", nil, "published posts and pages", "returned 0")
	with("uploads-of-another-site", "healthy", model.Fail, "new-site.sql", map[string]string{"min_posts": "0"}, "database knows the files", "are not in the database")
	run("uploads-left-out", "uploads-left-out", model.Fail, "good.sql", "Every upload", "is not in the backup")
	run("settings-left-out", "settings-left-out", model.Fail, "good.sql", "does not contain", "wp-config.php")
	run("themes-left-out", "themes-left-out", model.Fail, "good.sql", "theme and all active plugins", "themes/mine/style.css is missing")
	run("plugins-left-out", "plugins-left-out", model.Fail, "good.sql", "theme and all active plugins", "plugins/teapot/teapot.php is missing")
	run("theme-damaged", "theme-damaged", model.Fail, "good.sql", "Visitors see the site", "HTTP status 500")
	run("one-image-lost", "one-image-lost", model.Fail, "good.sql", "Every upload", "1 of 16 files", "missing", ".jpg")
	run("one-image-cut-off", "one-image-cut-off", model.Fail, "good.sql", "is cut off", ".jpg")
	run("one-drawing-emptied", "one-drawing-emptied", model.Fail, "good.sql", "cut off or scrambled", "logo.svg")
	run("one-image-scrambled", "one-image-scrambled", model.Fail, "good.sql", "cut off or scrambled", ".jpg")
	run("small-images-lost", "small-images-lost", model.Fail, "good.sql", "other sizes of every image", ".jpg")
	run("one-document-lost", "one-document-lost", model.Fail, "good.sql", "Every upload", "missing", "letter.pdf")
	run("one-document-cut-off", "one-document-cut-off", model.Fail, "good.sql", "is cut off", "letter.pdf")
	run("one-text-cut-off", "one-text-cut-off", model.Fail, "good.sql", "Every upload", "wrong size", "notes.txt")
	run("dump-missing", "healthy", model.Fail, "gone.sql", "does not contain", "gone.sql")
	run("dump-empty", "healthy", model.Fail, "empty.sql", "is empty")
	run("dump-cut-off", "healthy", model.Fail, "cut.sql", "stops before its end")
	run("dump-job-stopped", "healthy", model.Fail, "old.sql", "shortly before the backup", "30 days")
	run("old-data-in-a-new-dump", "healthy", model.Fail, "stale.sql", "site was in use", "60 days")
	run("no-posts", "healthy", model.Fail, "no-posts.sql", "published posts and pages", "returned 0")
	run("no-users", "healthy", model.Fail, "no-users.sql", "user accounts", "returned 0")
	run("empty-database", "healthy", model.Fail, "empty-database.sql", "has WordPress's tables in it", "returned 0")
}
