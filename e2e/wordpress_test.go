//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestWordPress(t *testing.T) {
	l := newLab(t)
	l.asRoot("mkdir -p wordpress dumps; chmod 777 dumps")
	db, sql, dump := l.mariaDB(recipeDefault(t, "wordpress", "image"), "80")
	app := l.start("wordpress", "--network=container:"+db, "--volume="+l.live+"/wordpress:/var/www/html",
		"--env=WORDPRESS_DB_HOST=live-db.example", "--env=WORDPRESS_DB_NAME=livedb", "--env=WORDPRESS_DB_USER=liveuser",
		"--env=WORDPRESS_DB_PASSWORD="+fakePassword, "--env=WORDPRESS_TABLE_PREFIX=blog_",
		"docker.io/library/wordpress:"+recipeDefault(t, "wordpress", "version")+"-apache")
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

	// Empty files are normal in there; plugins leave them.
	l.asRoot("mkdir -p wordpress/wp-content/uploads; : > wordpress/wp-content/uploads/index.html; chown -R --reference=wordpress/wp-content wordpress/wp-content/uploads")
	// A theme and a plugin of the owner's, an add-on for a cache server that is not
	// there, and a firewall that starts before WordPress, as Wordfence does.
	l.asRoot(`cd wordpress/wp-content
		mkdir -p themes/mine plugins/teapot
		printf '/*\nTheme Name: Mine\nVersion: 1.0\n*/\n' > themes/mine/style.css
		cat > themes/mine/index.php <<'END'
<!DOCTYPE html><html><head><?php wp_head(); ?></head><body><?php while (have_posts()) { the_post(); the_title(); the_content(); } wp_footer(); ?></body></html>
END
		printf '<?php\n/* Plugin Name: Teapot */\nadd_action("wp_footer", function () { echo "short and stout"; });\n' > plugins/teapot/teapot.php
		chown -R --reference=. themes/mine plugins/teapot`)
	php(`switch_theme("mine"); ok(activate_plugin("teapot/teapot.php") === null);
		update_option("permalink_structure", "/%postname%/"); global $wp_rewrite; $wp_rewrite->init(); flush_rewrite_rules();
		ok(wp_insert_user(["user_login" => "someone", "user_email" => "someone@example.com", "user_pass" => "` + fakePassword + `"]));
		ok(wp_insert_post(["post_title" => "Bread é 😀", "post_content" => "Flour, water, salt", "post_status" => "publish"], true));
		wp_version_check(); wp_update_plugins(); wp_update_themes();`)
	for name, content := range map[string][]byte{"bread é.jpg": photo(l, 1), "letter.pdf": letterPDF, "notes.txt": []byte(strings.Repeat("Dear gran\n", 500))} {
		l.must(l.writeLive("upload", content))
		l.sh("", "podman", "cp", l.live+"/upload", app+":/tmp/upload")
		php(fmt.Sprintf(`$made = ok(wp_upload_bits(%q, null, file_get_contents("/tmp/upload")));
			ok(empty($made["error"]));
			$id = ok(wp_insert_attachment(["post_title" => "file", "post_mime_type" => $made["type"], "post_status" => "inherit"], $made["file"], 0, true));
			wp_update_attachment_metadata($id, wp_generate_attachment_metadata($id, $made["file"]));`, name))
	}
	l.sh("", "rm", "upload")
	if got := sql("SELECT count(*) FROM blog_postmeta WHERE meta_value LIKE '%medium%' AND meta_value LIKE '%\"filesize\"%'"); got != "1" {
		l.Fatalf("%s images have smaller copies, want 1", got)
	}

	dump("dumps/good.sql", "livedb")
	sql("CREATE DATABASE nothing")
	dump("dumps/empty-database.sql", "nothing")
	sql(`CREATE TABLE keep AS SELECT * FROM blog_posts; UPDATE blog_posts SET post_status = 'draft'`)
	dump("dumps/no-posts.sql", "livedb")
	sql(`DROP TABLE blog_posts; RENAME TABLE keep TO blog_posts;
		UPDATE blog_posts SET post_modified_gmt = post_modified_gmt - INTERVAL 60 DAY;
		UPDATE blog_comments SET comment_date_gmt = comment_date_gmt - INTERVAL 60 DAY;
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
	broken("one-image-scrambled", image+`head -c 5000 /dev/urandom > "$f"`)
	broken("one-image-shrunk-by-a-plugin", image+`cp "$(find . -name 'bread*x*.jpg' | head -n 1)" "$f"`)
	broken("theme-damaged", "echo '<?php }' > ../themes/mine/index.php")

	run := func(name, tag string, want model.Status, dump string, says ...string) {
		l.Helper()
		l.drill(drill{name: name, tag: tag, recipe: "wordpress", want: want, says: says, vars: map[string]string{
			"html": "wordpress", "dump": "dumps/" + dump, "table_prefix": "blog_", "min_users": "2", "min_posts": "3"}})
	}
	run("healthy", "healthy", model.Pass, "good.sql", "Every upload", "All 3 files")
	run("program-left-out", "program-left-out", model.Pass, "good.sql", "Visitors see the site")
	run("one-image-shrunk-by-a-plugin", "one-image-shrunk-by-a-plugin", model.Pass, "good.sql", "Every upload")
	run("uploads-left-out", "uploads-left-out", model.Fail, "good.sql", "Every upload", "is not in the backup")
	run("settings-left-out", "settings-left-out", model.Fail, "good.sql", "does not contain", "wp-config.php")
	run("themes-left-out", "themes-left-out", model.Fail, "good.sql", "theme and all active plugins", "themes/mine/style.css is missing")
	run("plugins-left-out", "plugins-left-out", model.Fail, "good.sql", "theme and all active plugins", "plugins/teapot/teapot.php is missing")
	run("theme-damaged", "theme-damaged", model.Fail, "good.sql", "Visitors see the site", "HTTP status 500")
	run("one-image-lost", "one-image-lost", model.Fail, "good.sql", "Every upload", "1 of 3 files", "missing", ".jpg")
	run("one-image-cut-off", "one-image-cut-off", model.Fail, "good.sql", "is cut off", ".jpg")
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
