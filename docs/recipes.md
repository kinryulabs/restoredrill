# Recipes

A recipe is one YAML file. It says which containers bring an app back, and which checks prove that it is really back.

- [Built-in recipes](#built-in-recipes): what each one needs, and what it cannot see
- [Write your own](#write-your-own): a worked example
- [Reference](#reference): every setting
- [Test it](#test-it): a recipe that passes on a broken backup is worse than none

`undisaster recipes` lists the built-in ones, `undisaster recipes NAME` shows the settings of one.

## Built-in recipes

Paths are the ones inside the backup. A folder backed up as `/srv/cloud` is `srv/cloud` in a recipe.

**Versions must match your live server.** The defaults are only a starting point. An older database server may refuse a newer dump, and an app may refuse data from a newer version. Then the drill fails although the backup is fine. When you upgrade the live app, change the drill too.

### vaultwarden

```yaml
recipe: vaultwarden
vars:
  data: srv/vaultwarden/data   # holds db.sqlite3
  version: 1.38.0
```

Checks that the database is undamaged, has users and saved items, and was in use shortly before the backup; that every attachment in the database is on disk with the right size; and that Vaultwarden runs on the data.

- For the default SQLite database only.
- If you copy the folder while Vaultwarden runs, include `db.sqlite3-wal`. The newest changes are in there. Stopping Vaultwarden during the backup is safer.
- `used_within` looks at the last time any device logged in or synced. Raise it for a vault that is rarely opened.
- An upload that was broken off can leave an attachment in the database without a file. If the drill reports one that is also missing on the live server, delete it there, or raise `max_missing`.
- Not checked: files sent with Bitwarden Send, and `rsa_key.pem`. Without that key everybody has to log in again, but nothing is lost.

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

Checks that the dump loads, is recent and holds accounts; that every file the database lists for a user is on disk with the right size; and that Nextcloud starts, is installed, and needs no upgrade.

- For PostgreSQL only. Make the dump with `pg_dump`, in plain SQL or with `--format=custom`.
- Best made the way Nextcloud's manual says: maintenance mode on, dump, copy the files, maintenance mode off. For a backup made while people work, raise `max_missing` a little.
- `html` can be the whole folder, or only `config`, `custom_apps` and `themes`. Program files that are missing come from the image.
- `config.php` still names your live database, Redis and domain. The drill does not edit it. It adds `config/zz-undisaster.config.php` to the throwaway copy, which Nextcloud reads last. That file points at the drill's own database, turns caches off, and turns maintenance mode off.
- The drill gives the restored copy to the web server's user, because restored files belong to whoever ran the restore.
- `dump_age` is used twice: for the time the dump was written, and for the last background job recorded in it. That second one finds a fresh dump of an old database. If your background jobs only run when somebody opens a page (the AJAX setting), raise it.
- Not checked: files in the trash, old versions, group folders, external storage, and object storage as the main storage. With server-side encryption, the keys must be in the backup too: `data/files_encryption` and the folder of the same name in each user's folder.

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

Checks that the dump loads with its extensions, is recent and holds accounts; that every original the database lists is on disk with the right size and the checksum Immich stored for it; and that the server starts and finds its administrator.

- Immich writes a dump into `backups` every night by itself, and the example uses those. One made with `pg_dump` works too.
- Back up the dump first and the files after it, or both at a quiet time. A photo deleted for good in between counts as missing: raise `max_missing` a little if that happens.
- `thumbs` and `encoded-video` may be left out of the backup. Immich can make them again.
- Photos in the trash are checked too, as they are still on disk. External libraries are not: they are somewhere else, so give them a drill of their own with the `files` recipe.
- Every original is read once to compute its checksum. For a large library, raise `timeout` in the drill.
- `used_within` looks at the last use by a logged-in device and the last photo added.
- Machine learning is not started, and neither are Immich's background jobs.
- Not checked: profile pictures, and the sidecar files with edited details, which are in the database as well.

### forgejo

```yaml
recipe: forgejo
vars:
  data: srv/forgejo        # mounted at /data; holds git and gitea
  version: 17.0.5
```

Checks that the database is undamaged, has users and was in use shortly before the backup; that every repository is there, undamaged by `git fsck`, and at the commits the database knows; that attachments, LFS files and packages are there with the right size; and that Forgejo runs on the data.

- For the default SQLite database; for others see below. And for the normal image only, not the rootless one, whose folders are laid out differently.
- Stopping Forgejo during the backup is safest. If you copy the folder while it runs, include `gitea.db-wal`: the newest changes are in there. For a backup made while people push, raise `max_branches_off` a little.
- If the drill reports branches that disagree although nobody pushed, Forgejo's own list may be out of date. Under *Site administration*, run "Sync missed branches from Git data to database".
- `git fsck` reads every object. With many large repositories, raise `timeout` in the drill.
- Commits that `git fsck` finds oddly written are accepted, as old projects have them.
- Not checked: avatars, the files of Actions, and storage moved elsewhere in `app.ini`, such as S3. For attachments, LFS files or packages kept elsewhere the check fails.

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

- Make the dump with `pg_dump`, `mariadb-dump` or `mysqldump`. The archive that `forgejo dump` writes does not work.
- Best with Forgejo stopped. Otherwise dump and copy at a quiet time, or raise `max_branches_off` a little: a push in between counts as a branch that disagrees.
- `app.ini` still names your live database. The drill replaces those settings by its own.

### paperless

```yaml
recipe: paperless
vars:
  media: srv/paperless/media      # holds documents
  dump: srv/paperless/dump-*.sql
  version: 3.6.3
  postgres: "18.7"
```

Checks that the dump loads, is recent and holds accounts and documents; that the original and the archived PDF of every document are on disk; that Paperless's own sanity check finds no error, which compares every file with its stored checksum and names the ones that are wrong; and that Paperless starts.

- For PostgreSQL, the choice Paperless's installer suggests; for SQLite see below. Make the dump with `pg_dump`, in plain SQL or with `--format=custom`.
- The sanity check also wants the thumbnails. A backup without them fails, although Paperless can make them again.
- The `data` folder is not needed: with PostgreSQL it holds the search index, which Paperless builds again, and logs.
- Keep `PAPERLESS_SECRET_KEY` and your other settings too. They are in your compose files, not in these folders, and the drill cannot check them.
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

- Stopping Paperless during the backup is safest. If you copy the folder while it runs and there is a `db.sqlite3-wal`, include it.
- MariaDB is not covered.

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
- MongoDB 5 and newer need a processor with AVX. Without it the drill is an `ERROR`.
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
- Plain SQL from `pg_dump` or `pg_dumpall` and `pg_dump --format=custom` work; plain SQL may be compressed with gzip, bzip2, zstd or xz. The directory and tar formats do not work: `pg_restore` can load half of a cut-off tar file without complaint.
- For a `pg_dumpall` or `pg_dump --create` dump, set `database` to the name of the database inside it.
- For extensions such as PostGIS or pgvector, set `image` to one that has them.
- Missing roles do not matter: ownership, grants and row security policies are not part of the claim.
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
- A copy of a running server without `backup_label` is an `ERROR`. It can be damaged in ways nobody sees. If it is an atomic filesystem snapshot, set `snapshot: "yes"`.
- For tablespaces, put each folder in the place of the link to it in `pg_tblspc`.
- Without checksums (`SHOW data_checksums`), a changed letter inside a row goes unnoticed. PostgreSQL 18 uses them unless told not to.
- Indexes other than B-trees are only covered by the checksums. A table without a B-tree index that lost its end is noticed up to PostgreSQL 17, and only if it was vacuumed or analysed since it grew.
- The server runs with settings of its own. If the query needs a library loaded at the start, name it in `preload`.
- Everything is read several times. For a large database, raise `timeout` in the drill.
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
- For a dump made with `--databases` or `--all-databases`, set `database` to the name inside it.
- Do not use `--skip-comments` or `--compact`. They leave out the last line of the dump, by which a cut-off one is recognised.

### files

A folder with enough files, the newest of them recent enough. It starts no app.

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

`${name}` works in every text and number outside `vars`. Write `$${` for a literal `${`. A drill can only set vars that the recipe declares.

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
| `file_types` | files under `path` with an ending like `.jpg`, `.pdf` or `.zip` hold something of the kind, and not scrambled data as after ransomware | `max_damaged`: percent that may not, 0 if left out; `min`: fewest such files |
| `sqlite` | the SQLite file at `path` is undamaged and has tables | `query`, `min`, `newest` |
| `sql` | `query` finds something in the database of `service`, which needs a `load` section | `min`, `newest` |
| `files_match` | every file the database lists is in the backup | see below |
| `http` | the app answers | `http` with `url`; `status`, 200 if left out; `contains`, a text the page must hold; `headers` |
| `exec` | `command`, a list, succeeds inside `service` | `show: true` puts the first three lines it prints into the result when it fails. Results are stored and sent out, so print names only, never contents. Exit status 126 means that nothing could be tested, which is an `ERROR` |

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
