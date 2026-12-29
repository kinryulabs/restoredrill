# Recipes

A recipe is one YAML file. It says which containers bring an app back, and which checks prove that it is really back.

- [Built-in recipes](#built-in-recipes): what each one needs, and what it cannot see
- [Write your own](#write-your-own): a worked example
- [Reference](#reference): every setting
- [Test it](#test-it): a recipe that passes on a broken backup is worse than none

`undisaster recipes` lists the built-in ones, `undisaster recipes NAME` shows the settings of one.

## Built-in recipes

Paths are the ones inside the backup. A folder backed up as `/srv/cloud` is `srv/cloud` in a recipe.

**Versions must match your live server.** The defaults are only a starting point. An older database server may refuse a newer dump, and an app may refuse data from a newer version. Then the drill does not pass although the backup is fine. When you upgrade the live app, change the drill too.

**Dump the whole database.** A dump that stops early fails. But if you left out the rows of a table, as with `--exclude-table-data` or `--ignore-table-data`, a recipe only notices when it counts that table or compares it with files.

**Copy empty folders too.** Git does not open a repository without its empty folders, and Jellyfin and Home Assistant want some of theirs. `rclone` leaves them out unless told `--create-empty-src-dirs`.

### vaultwarden

```yaml
recipe: vaultwarden
vars:
  data: srv/vaultwarden/data   # holds db.sqlite3
  version: 1.38.0
```

Checks that the database is undamaged, has users and saved items, and was in use shortly before the backup; that every attachment and every file in a Send is on disk with the right size; and that Vaultwarden runs on the data.

- For the default SQLite database only. The drill reads `db.sqlite3`, not the copies that `/vaultwarden backup` writes. To test one of those, have your backup job put it in a folder of its own, named `db.sqlite3`, next to `attachments`, `sends` and `config.json`. Set `copy_age: 2d` too: without it, a job that stopped is only noticed after `used_within`, 30 days.
- If you copy the folder while Vaultwarden runs, include `db.sqlite3-wal`. The newest changes are in there, which can be those of days in a small vault, and the drill cannot tell that it is missing. So do not copy `db.sqlite3` alone with `cp`: stop Vaultwarden during the backup, or use SQLite's own `.backup`.
- `used_within` looks at the last time any device logged in or synced. Raise it for a vault that is rarely opened.
- An upload that was broken off can leave an attachment or a Send in the database without a file. If the drill reports one that is also missing on the live server, delete it there, or raise `max_missing`.
- Not checked: whether `config.json` is there and whole, which holds what you set in the admin panel, and `rsa_key.pem`. Without that key everybody has to log in again, but nothing is lost.

### nextcloud

```yaml
recipe: nextcloud
vars:
  html: srv/nextcloud/html        # holds config/config.php
  data: srv/nextcloud/html/data   # holds one folder per user
  dump: srv/nextcloud/dump-*.sql
  version: 34.0.7
  postgres: "17.12"
```

Checks that the dump loads, is recent and holds accounts; that every file the database lists for a user or a group folder is on disk with the right size; that every app that is switched on is there; and that Nextcloud starts, is installed, and needs no upgrade.

- For PostgreSQL only. Make the dump with `pg_dump`, in plain SQL or with `--format=custom`. For one by `pg_dumpall`, set `database` to the name of the live database.
- `version` must be the live server's. If Nextcloud does not work because it is another one, the drill is an `ERROR` that names the right one. Tested with Nextcloud 28 to 34.
- Best made the way Nextcloud's manual says: maintenance mode on, dump, copy the files, maintenance mode off. For a backup made while people work, raise `max_missing` a little.
- `html` can be the whole folder, or only `config`, `custom_apps`, `themes` and any other folder with apps you added. Program files that are missing come from the image.
- `config.php` still names your live database, Redis and domain. The drill does not edit it. It adds `config/zz-undisaster.config.php` to the throwaway copy, which Nextcloud reads last. That file points at the drill's own database, looks for apps in the folders of `html`, turns caches off, and turns maintenance mode off.
- The drill gives the restored copy to the web server's user, because restored files belong to whoever ran the restore.
- `dump_age` is used twice: for the time the dump was written, and for the last background job recorded in it. That second one finds a fresh dump of an old database. If your background jobs only run when somebody opens a page (the AJAX setting), raise it.
- With LDAP, folders named by a "home folder naming rule" are found if they are inside the data folder.
- With a single sign-on, the login page is opened with `?direct=1`, which shows Nextcloud's own.
- An app that is switched on and missing from `html` fails the drill. If it is missing on the live server too, switch it off there with `occ app:disable`, or raise `max_apps_missing`.
- A file of the right size that holds only zeros counts as damaged, as after a power cut. If one is like that on the live server too, raise `max_missing`.
- What `config.php` names outside the backup does not matter: log files, temporary folders, caches, certificates, a proxy.
- Of Nextcloud's own program files, only those that the login page needs are tested. The same version has them all.
- With more than one user, set `min_users`. It is what notices a dump of another Nextcloud.
- Not checked: whether tables are missing from the dump, such as those with contacts and calendars; files in the trash, old versions, users' pictures and other files in `appdata_*`, a theme of your own, external storage, and group folders if the path of the live data folder is very long. With object storage as the main storage the drill fails. With server-side encryption, the keys must be in the backup too: `data/files_encryption` and the folder of the same name in each user's folder. Then it is not noticed if a file lost less than 8 KB at its end, or if the keys of encrypted group folders are gone.

### nextcloud-mysql

As `nextcloud`, for MariaDB and MySQL:

```yaml
recipe: nextcloud-mysql
vars:
  html: srv/nextcloud/html
  data: srv/nextcloud/html/data
  dump: srv/nextcloud/dump-*.sql
  version: 34.0.7
  image: docker.io/library/mariadb:11.8.10
```

- Make the dump with `mariadb-dump` or `mysqldump`, with `--single-transaction --default-character-set=utf8mb4`, as the manual says. Without the second, file names with emoji can get lost.
- For MySQL, set `image`: dumps of one are not made for the other.

### immich

```yaml
recipe: immich
vars:
  upload: srv/immich/library      # UPLOAD_LOCATION; holds upload and library
  dump: srv/immich/library/backups/immich-db-backup-*.sql.gz
  version: v4.0.1
  postgres: 19-vectorchord1.5.0   # the tag in your compose file
```

Checks that the dump loads with its extensions, is recent and holds accounts; that every original the database lists is on disk with the right size and the checksum Immich stored for it; that profile pictures and `.xmp` files are there; that no table is missing; and that the server starts and finds its administrator.

- Immich writes a dump into `backups` every night by itself, and the example uses those. One made with `pg_dump` or `pg_dumpall` works too. If your `DB_DATABASE_NAME` is not `immich`, set `database` for one made with `pg_dumpall`. Before version 2.5, Immich made its own that way.
- For Immich 1.136 or newer. If the drill says that Immich did not start, look at `postgres` first: Immich stops when the VectorChord version in it is too old or too new.
- Back up the dump first and the files after it, or both at a quiet time. A photo deleted for good in between counts as missing: raise `max_missing` a little if that happens.
- `thumbs` and `encoded-video` may be left out of the backup, but not `profile`, with the pictures of the users. Immich can make them again. The videos in Android's motion photos are in `encoded-video` too, and are not checked: they are also in the photos.
- Photos in the trash are checked too, as they are still on disk. External libraries are not: they are somewhere else, so give them a drill of their own with the `files` recipe.
- Every original is read once to compute its checksum. For a large library, raise `timeout` in the drill.
- `used_within` looks at the last use by a logged-in device and the last photo added.
- Machine learning is not started, and neither are Immich's background jobs.
- Immich writes changed descriptions and dates into `.xmp` files beside the photos. They are in the database as well, so if you leave them out on purpose, raise `max_missing`.

### forgejo

```yaml
recipe: forgejo
vars:
  data: srv/forgejo        # mounted at /data; holds git and gitea
  version: 17.0.5
```

Checks that the database is undamaged, has users and was in use shortly before the backup; that the key for stored secrets is there; that every repository is there, undamaged by `git fsck`, and at the commits the database knows; that every tag is there; that the database knows every repository on disk; that attachments, LFS files and packages are there with the right size, and uploaded avatars at all; and that Forgejo runs on the data.

- For the default SQLite database; for others see below. And for the normal image only, not the rootless one, whose folders are laid out differently.
- Tested with Forgejo 7 to 17. A `version` newer than the live server is fine: Forgejo then brings the copy up to date.
- Stopping Forgejo during the backup is safest. If you copy the folder while it runs, include `gitea.db-wal`: the newest changes are in there, and the drill cannot tell that it is missing. For a backup made while people push, raise `max_branches_off` a little.
- If the drill reports branches that disagree although nobody pushed, Forgejo's own list may be out of date. Under *Site administration*, run "Sync missed branches from Git data to database". If it reports a repository that is not in the database, look for it there under "Unadopted repositories", and adopt or delete it.
- `SECRET_KEY` must be in `app.ini`, or in the data folder if `SECRET_KEY_URI` names a file: without it, two-factor logins and stored passwords are lost. If you keep it elsewhere, make sure you have a copy and set `secret_key_elsewhere: "yes"`. An empty one is accepted: then the live server uses its built-in key too.
- `git fsck` reads every object. With many large repositories, raise `timeout` in the drill.
- Commits that `git fsck` finds oddly written are accepted, as old projects have them.
- Paths, key files, S3, Redis and search servers that `app.ini` names do not matter: the drill leaves those settings out of its copy. But repositories, attachments, LFS files, packages and avatars must be in the data folder, in the places the image gives them. If you keep some elsewhere, the drill fails.
- Not checked: whether a wiki that is gone was ever there, whether the database lacks a branch or tag that a repository has, the logs and artifacts of Actions, the `hooks` in the repositories, and the keys that Forgejo makes anew if they are gone. Without the `ssh` folder, everyone who uses SSH gets a warning about a changed host key.

### forgejo-postgres, forgejo-mysql

As `forgejo`, for PostgreSQL, and for MariaDB and MySQL:

```yaml
recipe: forgejo-postgres
vars:
  data: srv/forgejo
  dump: srv/dumps/forgejo-*.sql
  version: 17.0.5
  postgres: "18.7"         # forgejo-mysql has image: docker.io/library/mariadb:11.8.10
```

- Make the dump with `pg_dump`, `mariadb-dump` or `mysqldump`. For one of all databases, set `database` to the name of the live one. The archive that `forgejo dump` writes does not work.
- Best with Forgejo stopped. Otherwise dump and copy at a quiet time, or raise `max_branches_off` a little: a push in between counts as a branch that disagrees.
- `app.ini` still names your live database. The drill replaces those settings by its own.

### gitea

```yaml
recipe: gitea
vars:
  data: srv/gitea        # mounted at /data; holds git and gitea
  version: 28.5.0
```

Checks the same as `forgejo`, and also that uploaded avatars and the files and logs of Actions are there, and that Gitea lists the repositories for an administrator.

- For Gitea 1.21 or newer with the default SQLite database, and the normal image only, not the rootless one, whose folders are laid out differently.
- Stopping Gitea during the backup is safest. If you copy the folder while it runs, include `gitea.db-wal` or `gitea.db-journal` when there is one: changes are in there. For a backup made while people push, raise `max_branches_off` a little.
- If the drill reports branches that disagree although nobody pushed, run "Sync missed branches from git data to databases" under *Site administration*. If it reports a repository that is not in the database, look for it there under "Unadopted Repositories", and adopt or delete it.
- Without `SECRET_KEY`, nobody with a second factor can log in, and stored passwords of mirrors are lost. If you give it to Gitea in the environment or, with `SECRET_KEY_URI`, in a file outside the data folder, keep it safe yourself and set `secret_key_elsewhere` to `"yes"`. A line without a value is fine: that is how the image sets Gitea up without the web page.
- `git fsck` reads every object. With many large repositories, raise `timeout` in the drill.
- For attachments, LFS files, packages, avatars or files of Actions kept elsewhere, such as in S3, the check fails.
- Not checked: whether a wiki that is gone was ever there; the references to pull requests; the `hooks` in the repositories and `git/.ssh/authorized_keys`, which Gitea writes anew when asked to under *Site administration*; and the SSH host keys in `ssh`. Without those keys, `git` warns that the server has changed, but nothing is lost.

### paperless

```yaml
recipe: paperless
vars:
  media: srv/paperless/media      # holds documents
  dump: srv/paperless/dump-*.sql
  version: 3.6.3
  postgres: "18.7"
```

Checks that the dump loads, is recent and holds accounts and documents; that the original and the archived PDF of every document are on disk; that every file matches the checksum Paperless stored for it, or is named; that the thumbnails are there, and the logo if you gave Paperless one; and that Paperless starts.

- For PostgreSQL, the choice Paperless's installer suggests; for SQLite see below. Make the dump with `pg_dump`, in plain SQL or with `--format=custom`. For one by `pg_dumpall`, set `database` to the name of the live database.
- A backup without the thumbnails fails, although Paperless can make them again.
- Tested with Paperless-ngx 2.7 to 3.6. Version 3 only takes over the data of 2.20.15, so with an older server a drill with version 3 is an `ERROR`: set `version` to the live server's.
- The checksums are read before Paperless starts, since version 3 replaces those of version 2 by new ones.
- Files that a very old version encrypted (`.gpg`) are only checked for being there.
- The `data` folder is not needed: with PostgreSQL it holds the search index, which Paperless builds again, and logs.
- Keep `PAPERLESS_SECRET_KEY` and your other settings too. They are in your compose files, not in these folders, and the drill cannot check them.
- Not checked: files that the database does not know, as when the dump is a little older than they are, and shared links to several documents, which Paperless can make again.
- Not for the folder that `document_exporter` writes.

### paperless-sqlite

As `paperless`, for SQLite:

```yaml
recipe: paperless-sqlite
vars:
  data: srv/paperless/data        # holds db.sqlite3
  media: srv/paperless/media      # holds documents
  version: 3.6.3
```

- Stopping Paperless during the backup is safest. If you copy the folder while it runs and there is a `db.sqlite3-wal`, include it: the drill cannot tell that it is missing.
- MariaDB is not covered.

### bookstack

```yaml
recipe: bookstack
vars:
  data: srv/bookstack        # mounted at /config; holds www
  dump: srv/bookstack/dump-*.sql
  version: 26.12.1
  image: docker.io/library/mariadb:11.8.10
```

Checks that the dump loads, is recent and holds accounts and pages; that every image and attachment the database lists is on disk, and not cut off; that no table is missing; and that BookStack starts and opens its newest page.

- For the linuxserver.io image and BookStack 24.02 or newer. Make the dump with `mariadb-dump` or `mysqldump`, with `--single-transaction`.
- Add `--default-character-set=utf8mb4` to a `mysqldump` of MySQL 5.7 or older. Without it, each emoji becomes a `?` in the dump, and the drill cannot see that.
- With `STORAGE_TYPE` set to `local_secure` or `local_secure_restricted`, set `images` to `www/images`. The logo and icons are always looked for in `www/uploads/images`. For files kept in S3 the check fails.
- BookStack does not store file sizes. A cut-off file is noticed if it is a JPEG, PNG or WebP image, a PDF, or a zip or office file. An empty file is noticed unless its name says that it is text, or says nothing, as BookStack takes empty files too. Smaller copies of images may be missing, as BookStack makes them again.
- `used_within` looks at the last login or change. Raise it for a wiki that is rarely used. BookStack stores these times without their time zone, so a result close to the limit is an error.
- A lost theme is noticed if `APP_THEME` is in `www/.env`. Not checked: what you changed in `nginx` and `php`, and the certificate in `keys`, which the image makes anew.
- Keep `APP_KEY` too. It is often only in your compose file, and the drill cannot check it. Without it, people who log in with a second factor have to set that up again.

### wordpress

```yaml
recipe: wordpress
vars:
  html: srv/blog/html        # holds wp-config.php and wp-content
  dump: srv/blog/dump-*.sql
  version: 7.2.0             # or with the PHP version: 7.2.0-php8.3
  image: docker.io/library/mariadb:11.8.10
  table_prefix: wp_
```

Checks that the dump loads, is recent and holds accounts, an administrator and published pages; that every upload is on disk, with the other sizes of each image, and not empty or, for JPEG, PNG, WebP, PDF, zip and new office files, cut off; that no table of WordPress itself is missing; that the dump and the uploads belong together; that the theme and all active plugins are in the backup; and that the front page and the newest page open.

- `html` can be the whole folder, or only `wp-config.php`, `.htaccess` and `wp-content`. Program files that are missing come from the image.
- Add `--default-character-set=utf8mb4` to a `mysqldump` of MySQL 5.7 or older. Without it, each emoji becomes a `?` in the dump, and the drill cannot see that.
- `wp-config.php` is not edited. The drill defines its own database in a file that PHP runs first. It also deletes `object-cache.php` and `advanced-cache.php` from the throwaway copy: they need a cache server, or answer with saved pages.
- The site is asked for under its own address, with `https` if that has it. A password in `.htaccess` is lifted. It is an error, and not a failure, if the site needs an Apache module or a PHP extension that the image does not have, more than 512 MB of memory or a file from outside `html`, or if it answers that it is under construction.
- A site served by nginx has no `.htaccess`, so the drill uses WordPress's own when there is none, and does not report a lost one.
- If the newest page only leads to another site, that counts as an answer.
- The two examples of a new site, "Hello world!" and "Sample Page", only count as pages once somebody has edited them.
- `used_within` looks at the last time WordPress checked for updates, which visits set off twice a day, and at the last post or comment. With a cache server such as Redis it goes by WordPress's list of planned tasks.
- If the database does not know most of the images and documents in the uploads folders of each month, like `2026/12`, the drill fails, as the dump is then of another site. It takes at least ten such files. If other programs put files there, raise `max_unknown`.
- If it reports a plugin whose files somebody deleted by hand on the live server, open the *Plugins* page there, which drops it from the list, or raise `max_plugins_missing`.
- If the drill reports files that are also missing or broken on the live server, raise `max_missing` or `max_cut_off`.
- Plugins that shrink images do not tell WordPress the new size. So a cut-off image or PDF is recognised by its missing end, and only other files by their size.
- Not checked: must-use plugins (`mu-plugins`), of which the database has no list; plugins and themes that are not active; translations in `languages`, which WordPress can fetch again; files in the uploads folder that the media library does not list; the tables and files of single plugins, single files of the theme, the other sites of a multisite network, and a `wp-content` moved with `WP_CONTENT_DIR`. If the option `upload_path`, as on some old sites, or the constant `UPLOADS` names another folder for uploads, set `uploads`. If uploads are kept elsewhere, such as in S3, the check fails.

### jellyfin

```yaml
recipe: jellyfin
vars:
  config: srv/jellyfin/config    # mounted at /config; holds config, data and metadata
  version: 12.4
  media: srv/media               # leave out if your films are not in this backup
  media_path: /media             # where Jellyfin sees that folder
```

Checks that the database is undamaged, has accounts and library items, and was in use shortly before the backup; that the libraries' settings, collections, playlists, and the pictures and subtitles Jellyfin keeps are there; and that Jellyfin starts and shows its accounts and items. With `media`, also that every film, episode and song is there with the right size.

- For the official image and Jellyfin 10.11 or newer, which keeps everything in `jellyfin.db`. The linuxserver.io image lays out its folders differently.
- Stopping Jellyfin during the backup is safest. If you copy the folder while it runs, include `jellyfin.db-wal`: the newest changes are in there. A few lost hours are not noticed.
- **Without `media`, nothing is said about the films and songs themselves.** The database, with what everybody watched, does come back without them.
- Jellyfin can fetch most pictures again. If you leave out `metadata` on purpose, raise `max_missing`. If you have set another folder for metadata in Jellyfin, the check fails.
- `config/network.xml` is deleted from the throwaway copy, as the live server's address and certificate are of no use in a drill.
- `media` is one folder. If Jellyfin sees several, such as `/films` and `/tv`, and they lie next to each other under the same names in the backup, set `media` to the folder that holds them and `media_path` to `/`. Otherwise name the others in `media_elsewhere`; they are not checked then.
- Films and songs are compared by size only, not opened, and may be larger than Jellyfin noted. Of a disc kept as a folder, with `VIDEO_TS` or `BDMV`, only the folder is looked for.
- Not checked: plugins and their settings, of which the database has no list, and preview images for seeking, which Jellyfin makes again.

### homeassistant

```yaml
recipe: homeassistant
vars:
  config: srv/homeassistant    # mounted at /config; holds configuration.yaml and .storage
  version: 2026.12.3
  min_entities: "50"
```

Checks that the history is undamaged and recent; that the files in `.storage` with accounts, devices and integrations are there and whole; that Home Assistant starts with its own settings and not in recovery mode; that no automation, script, scene, helper or template sensor got lost, nor a blueprint that they use; that the pictures, cards and YAML files of dashboards are there, and the database of Zigbee devices (ZHA); and that integrations added by hand, as with HACS, are in the backup.

- For the container image and the default SQLite history. Not for the `.tar` files that Home Assistant's own backup writes, and not for a history kept in MariaDB or PostgreSQL.
- `.storage` starts with a dot. Backup jobs that copy `*` leave it out, and with it every account and device.
- Stopping Home Assistant during the backup is safest. If you copy the folder while it runs, include `home-assistant_v2.db-wal`: the newest history is in there. Without it, the drill only fails if more than `used_within` is lost.
- The restored copy cannot reach your devices, so they show up as unavailable. That is expected and not a failure.
- Only template sensors with a unique ID are looked for.
- An automation counts as lost if it last worked according to the history, and is gone after the restore. If your history leaves out automations, this is not noticed.
- A missing integration that is only set up in `configuration.yaml` is noticed if one of its entities still worked when the backup was made. If its entities have no unique ID, that takes `home-assistant.log` in the backup. Whether single files of an integration are missing is not checked.
- An integration does not count as lost if nothing of it worked any more when the backup was made, such as one that Home Assistant has dropped. One that you added yourself still counts if `home-assistant.log` in the backup names it, so do not leave out `*.log`.
- If it reports an integration that you deleted from `custom_components` long ago, remove its entry on the live server, or raise `max_missing`.
- The live server's port, address and certificate, under `http`, are taken out of the throwaway copy, also in packages and included files.
- Folders outside `/config` that the settings name, as in `allowlist_external_dirs` and `media_dirs`, are made for the drill, and stay empty. If the settings include a file from outside `/config`, or an `!env_var` without a default, Home Assistant cannot start normally, and the drill ends in an error that names it. Give the variable a default: `!env_var NAME something`.
- Pictures and cards count as lost if `www` or `image` is gone, or if at least two and more than half of those that the dashboards name are missing from it.
- Not checked: folders outside `/config`, such as `/media` and `/ssl`; themes; single files in `.storage` that only hold settings, such as one dashboard; and add-ons, which only exist in Home Assistant OS.

### mongodb

```yaml
recipe: mongodb
vars:
  folder: srv/dumps
  dump: shop-*.archive.gz    # from mongodump --archive=FILE --gzip
  database: shop
  collection: orders
  min: "1000"
  version: 8.0.40
```

Checks that the dump is recent and loads in full, and that the collection holds enough documents.

- Only for `mongodump --archive`, not for the folder that `mongodump` writes without it.
- `version` must be 5.0 or newer, which also loads older dumps, and needs a processor with AVX. Without it the drill is an `ERROR`.
- Documents that expire by a TTL index are kept in the drill.
- Not checked: how old the newest document is. An old dump copied into a new file is only noticed if it holds fewer documents than `min`.

### postgres

```yaml
recipe: postgres
vars:
  dump: srv/shop/dumps/shop-*.sql.gz
  image: docker.io/library/postgres:17.12
  query: SELECT count(*) FROM orders WHERE created_at > now() - interval '7 days'
  min: "20"
```

Checks that the dump is complete, recent and loads without errors, that the database has tables, and that your query returns at least `min`.

- **The query decides how much is proven.** Count something that grows, and only the recent part of it, as above. `SELECT 1` proves next to nothing.
- `--format=custom` is the better choice: a piece that went missing from the middle is noticed, as long as the archive is compressed, which is the default. In plain SQL that is certain only for compressed files.
- Plain SQL from `pg_dump` or `pg_dumpall` and `pg_dump --format=custom` work; plain SQL may be compressed with gzip, bzip2, zstd or xz. The directory and tar formats do not work: `pg_restore` can load half of a cut-off tar file without complaint.
- For a `pg_dumpall` or `pg_dump --create` dump, set `database` to the name of the database inside it.
- For extensions such as PostGIS, pgvector or TimescaleDB, set `image` to one that has them. For TimescaleDB, the image must have the version of the extension that the database uses. Those that the server must load at its start, such as pg_cron, need an image that does so without extra options; else the drill is an `ERROR`.
- Missing roles do not matter, unless the dump was made with `--use-set-session-authorization`: ownership, grants and row security policies are not part of the claim.
- Use an image at least as new as the `pg_dump` that wrote the dump, down to the last number. Newer dumps can hold commands that an older `psql` does not know.

### postgres-data

For backups of the data directory itself, as made by `pg_basebackup`, pgBackRest and WAL-G, or by copying the folder of a stopped server:

```yaml
recipe: postgres-data
vars:
  data: srv/pg/base                # holds PG_VERSION, and the WAL in pg_wal
  image: docker.io/library/postgres:17.12
  database: shop
  query: SELECT count(*) FROM orders WHERE created_at > now() - interval '7 days'
  min: "20"
```

Checks that the files match the list `pg_basebackup` made, if there is one; that PostgreSQL recovers on the directory with the WAL in it; that no table or index has lost its file or its end, by `pg_amcheck` and, if the server uses them, the checksums of every page; and that your query returns at least `min`.

- [Sources](sources.md#command) shows how to restore from pgBackRest and WAL-G. `pg_basebackup` must write a folder, its default, and not tar files.
- **The WAL the backup needs must be in `pg_wal`.** `pg_basebackup` puts it there. The restored settings for fetching WAL are not used, as the drill has no way to your archive. Missing WAL is a `FAIL`.
- `image` must have the same major version, or the drill is an `ERROR`. Use the variant the live server runs, such as `17.12-alpine`: another C library sorts text differently, and its indexes then look damaged. It also needs your extensions.
- Do not copy over an older copy: if that breaks off, some files stay old. The drill notices this as far back as the WAL still in `pg_wal` goes. If that does not say how the last transaction ended, and `pg_xact` does not either, it is an `ERROR`. That also happens right after a crash, until the server has written something new.
- A copy of a running server without `backup_label` is an `ERROR`. It can be damaged in ways nobody sees. If it is an atomic filesystem snapshot, set `snapshot: "yes"`.
- For tablespaces, put each folder in the place of the link to it in `pg_tblspc`.
- Without checksums (`SHOW data_checksums`), a changed letter inside a row goes unnoticed. PostgreSQL 18 uses them unless told not to.
- If a table was cut short in a copy of a running server, and has no B-tree index, the drill may only be able to say that rows may be missing: an `ERROR`.
- Empty pages inside a table, as after a power cut or a read error, are a `FAIL` if a B-tree index points to them. In a table without one they go unnoticed, even with checksums: a crash can leave such pages in a healthy table too.
- Indexes other than B-trees are only covered by the checksums. A table without a B-tree index that lost its end is noticed up to PostgreSQL 17, and only if it was vacuumed or analysed since it grew.
- The server runs with settings of its own, so files or servers that yours name do not matter. Whether `postgresql.conf` and `pg_hba.conf` are in the backup is not checked: on Debian they are in `/etc/postgresql`. Keep them too. If the query needs a library loaded at the start, name it in `preload`. An index on a function of yours that finds others only through the `search_path`, such as `lower(unaccent(…))`, cannot be checked and is an `ERROR`; write `public.unaccent` in it.
- Everything is read several times. For a large database, raise `timeout` in the drill.
- Not checked: `pg_commit_ts`, the times of commits, which few servers record.
- An emptied table without a B-tree index is an `ERROR` if it had rows when it was last analysed: nothing tells whether somebody emptied it.
- For PostgreSQL 14 and newer.

### mysql

As `postgres`, for MySQL and MariaDB:

```yaml
recipe: mysql
vars:
  dump: srv/shop/shop.sql
  image: docker.io/library/mariadb:11.8.10
  query: SELECT count(*) FROM orders WHERE created_at > now() - INTERVAL 7 DAY
```

- The default image is MySQL. For MariaDB, set `image`: dumps of one are not made for the other.
- Add `--default-character-set=utf8mb4` to a `mysqldump` of MySQL 5.7 or older. Without it, each emoji becomes a `?` in the dump, and the drill cannot see that.
- `mysqldump` and `mariadb-dump` leave out stored procedures and events unless told `--routines --events`. The drill cannot see that.
- For a dump made with `--databases` or `--all-databases`, set `database` to the name inside it.
- Do not use `--skip-comments` or `--compact`. They leave out the last line of the dump, by which a cut-off one is recognised.
- Use the official images, `mysql` and `mariadb`, of the version that your live server has; others may set up their users differently.
- Leave out `--system=all` and `--system=users` of `mariadb-dump`: such a dump does not load on a new server.

### files

A folder with enough files, the newest of them recent enough. It starts no app. Set `min_files` and `newest`: without them, one file is enough.

## Write your own

Start from the question: what would make you say "it is all back"? Usually:

1. The database is intact and holds what you expect.
2. The files it mentions are there.
3. The app starts on both.

This is a shortened version of the built-in `vaultwarden` recipe:

```yaml
name: vault
description: My Vaultwarden

vars:                       # settings the drill can give; ${name} fills them in below
  data: {help: "folder that holds db.sqlite3", required: true}
  version: {help: "must match the live server", default: "1.38.0"}

services:                   # throwaway containers, started in this order
  - name: vaultwarden       # also its address on the drill's network
    image: "docker.io/vaultwarden/server:${version}"
    mounts:
      - {from: "${data}", to: /data}     # the restored copy; the app may write to it
    ready:                  # wait for this before going on
      http: {url: "http://vaultwarden/alive"}
      timeout: 3m

checks:                     # each name is a claim, and shows up in the report
  - type: sqlite
    name: The database is undamaged and has user accounts
    path: "${data}/db.sqlite3"
    query: SELECT count(*) FROM users
    min: 1
  - type: files_match
    name: Every attachment is there in full
    path: "${data}/db.sqlite3"
    query: SELECT cipher_uuid || '/' || id, file_size FROM attachments
    root: "${data}/attachments"
    min: 0                  # no attachments at all is fine
  - type: http
    name: Vaultwarden runs on the restored data
    http: {url: "http://vaultwarden/alive"}
```

Use it by its path, relative to the config file:

```yaml
recipe: ./vault.yaml
vars:
  data: srv/vaultwarden/data
```

Things that often go wrong:

- **The app creates what is missing.** Vaultwarden starts happily on an empty folder and makes a new database. "It starts" proves little without a check on the data.
- **The restored settings point at the live server.** They cannot reach it, as the network has no way out, so the app hangs or stops. Override them with `env`, or with an extra settings file as the nextcloud recipe does.
- **Restored files belong to the wrong user.** With rootless podman they belong to root inside the container. Apps that run as another user need a `chown` in `command`.
- **A database image starts twice.** The official ones first run a private server to set themselves up. Test readiness over TCP, as in `pg_isready --host=127.0.0.1`: that server does not listen there.

## Reference

Unknown settings are refused, so a typing error cannot switch off a check. Times are written like `10m`, `36h` or `7d`.

### Top level

| Setting | Meaning |
|---|---|
| `name` | the file's name if left out |
| `description` | one line for `undisaster recipes` |
| `vars` | settings by name, each with `help`, and `default` or `required: true` |
| `services` | containers, started in order. Leave out to check files only |
| `checks` | at least one |
| `sample` | what a drill may restore in part, see below |

`${name}` works in every text and number outside `vars`. Write `$${` for a literal `${`. A drill can only set vars that the recipe declares.

### sample

Lets a drill with [`sample`](config.md#large-backups) restore only some of the files:

| Setting | Meaning |
|---|---|
| `paths` | folders from which files are picked at random |
| `keep` | names of files and folders in them that are always restored, such as keys |
| `listed` | folders from which none is picked, such as previews |

A file that was not picked is still there, with the right name, size and date, but holds only zeros. `files`, `file_types` and `files_match` know that. A command in an `exec` check has to leave such files out: they have the sticky bit (`[ -k FILE ]`). Never list a folder with a database or a dump.

### services

| Setting | Meaning |
|---|---|
| `name` | small letters, digits and `-`; the address for other services |
| `image` | downloaded before the drill's network exists |
| `command` | list; replaces the image's command, not its entrypoint |
| `env` | environment |
| `user` | user inside the container, if not the image's own |
| `mounts` | list of `from`, a path in the backup, and `to`, a folder in the container. A service may not mount a folder inside, or around, one that another service mounts; the same folder is fine |
| `ready` | required. Repeated until it works: `exec`, a command that must succeed, or `http`, as in the http check. `timeout` is 3m if left out |
| `memory` | limit such as `4g`; `2g` if left out |
| `prepare` | list of commands to run in the container before the dump is loaded, for example to create an extension |
| `load` | loads a database dump once the service is ready |
| `setup` | list of commands to run in the container after that; each must succeed |

`load` has `engine` (`postgres`, or `mysql` also for MariaDB), `dump`, `database`, `user` and `password`. An empty or cut-off dump, or one that loads with errors, fails the drill.

Paths in the backup may hold `*`, `?` and `[...]` within one folder level. If several match, the newest is used.

### checks

Every check has a `type` and a `name`. Write the name as a claim that somebody who did not set this up understands.

| Type | Passes when | Settings |
|---|---|---|
| `files` | `path` exists and is not an empty folder | `min_files`, `min_bytes`; `newest`: the newest file was changed at most this long before the backup; `sha256`: the checksum of the one file at `path`, for a file that never changes |
| `file_types` | files under `path` with an ending like `.jpg`, `.pdf` or `.zip` hold something of the kind, and not scrambled data as after ransomware, nor many of them an error page | `max_damaged`: percent that may not, 0 if left out; `min`: fewest such files |
| `sqlite` | the SQLite file at `path` is undamaged and has tables | `query`, `min`, `newest` |
| `sql` | `query` finds something in the database of `service`, which needs a `load` section | `min`, `newest` |
| `files_match` | every file the database lists is in the backup | see below |
| `http` | the app answers | `http` with `url`; `status`, 200 if left out; `contains`, a text the page must hold in its first megabyte; `headers` |
| `exec` | `command`, a list, succeeds inside `service` | `show: true` puts the first three lines it prints into the result when it fails. Results are stored and sent out, so print names only, never contents. Exit status 126 means that nothing could be tested, and 137 that the command was killed; both are an `ERROR` |

For `sqlite` and `sql`, the query returns one row with one column. With `min` it must be at least that number. With `newest` it must be a time, at most this long before the backup. Return it in UTC with a time zone, or as seconds since 1970; without a zone, a borderline result is an error.

`files_match` compares database and files:

| Setting | Meaning |
|---|---|
| `query` | returns one file per row. An optional second column is its size in bytes, with `>=` in front if the file may be larger, or NULL if not known: then a file that was cut off is found too. A file that holds only zeros counts as damaged |
| `service` or `path` | where the query runs: a database service, or an SQLite file |
| `root` | the folder in the backup that the files are in |
| `strip_prefix` | removed from the start of each path first |
| `min` | fewest files the query must list; 1 if left out |
| `max_missing` | how many may be missing or have the wrong size; 0 if left out |

### When checks run

As early as possible: `files`, `file_types`, `sqlite` and `files_match` on a `path` before anything starts, `sql` and `files_match` on a `service` as soon as its dump has loaded, `http` and `exec` when everything runs. So an app that writes when it starts cannot make an old backup look fresh.

### pass, fail, error

`fail` says that the backup is not good enough. `error` says that nothing was proven, as when a query names a table that does not exist. An app may have changed its tables since the recipe was written, so check first that the database is not empty: that is what the "has tables in it" check in `postgres` is for.

## Test it

Make a good backup of real data, and see it pass. Then break it, once for each promise the recipe makes, and see it fail for the right reason:

- leave out the folder with uploads; delete one file; cut one short
- cut the dump in half; empty it; dump an empty database
- use a dump from last month

For the built-in recipes, [e2e](../e2e/README.md) does this with the real apps.
