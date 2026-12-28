# The config file

`undisaster.yaml`, or any file named with `-c`. Unknown settings are refused. Relative paths start at the folder of the file. Times are written like `10m`, `36h` or `7d`. Passwords stay in files of their own.

| Setting | Meaning |
|---|---|
| `drills` | list, see below |
| `notify` | list, see below |
| `state_dir` | history of results; `~/.local/state/undisaster` if left out. Needed when there is no `HOME`, as in a systemd system service |
| `work_dir` | where backups are restored to for the time of a drill; `work` in `state_dir` if left out. Needs room for the largest restore |
| `jobs` | how many drills may run at the same time. Left out: up to 4, by free memory and processors. `run --jobs N` overrides it |
| `engine` | `podman` or `docker`; whichever is there if left out |

## undisaster init

`undisaster init` alone writes a starter to edit. With a backup it writes a config that fits it, and never over an existing file:

| Option | Meaning |
|---|---|
| `--repo` | restic repository, as `repo` in [sources](sources.md#restic) |
| `--password-file`, `--password-command` | one of them, for `--repo` |
| `--env-file` | `NAME=value` lines, for cloud credentials |
| `--dir` | instead of `--repo`: a folder with a plain copy |
| `-c` | the file to write; `undisaster.yaml` if left out |

The backup is only read. To learn the database and version, dumps of up to 200 MB and Nextcloud's `config.php` are restored from restic into the folder for temporary files (`TMPDIR`), read, and deleted at once.

| Found by | Becomes |
|---|---|
| `db.sqlite3` next to `rsa_key.*` | `vaultwarden` |
| `config/config.php` of a Nextcloud | `nextcloud` or `nextcloud-mysql`, by its `dbtype` |
| `backups/immich-db-backup-*`, or Immich's `.immich` files | `immich` |
| `git/repositories` and `gitea/gitea.db` | `forgejo`. Gitea looks the same |
| `documents/originals` with `thumbnails` or `archive` | `paperless` |
| `.sql`, `.dump`, `.archive`, also compressed | the app whose tables they hold, or else `postgres`, `mysql` or `mongodb` |
| none of these | `files`, for each folder backed up |

- `CHECK` marks a guess or a default, such as the version of an app. `FILL-IN` marks what only you know, such as the query for a database. A drill with a `FILL-IN` in it is an `ERROR` and does not touch the backup.
- `max_age` comes from the time between the last snapshots.
- Backups that ended over a month ago, while others went on, get no drill. They are named in the file.
- Not recognised: apps with their data in another layout, such as Forgejo's rootless image, tar files, and backups read through a `command`.

## drills

| Setting | Meaning |
|---|---|
| `name` | small letters, digits and `-` |
| `source` | where the backup is: [sources](sources.md) |
| `max_age` | required. The newest backup must be younger. Allow a little more than the time between two backups |
| `recipe` | a [built-in one](recipes.md), or the path of your own, such as `./myapp.yaml` |
| `vars` | settings of the recipe; `undisaster recipes NAME` lists them |
| `every` | how often it should be proven; `7d` if left out. `run --due` follows it, and `status` calls a drill overdue by it |
| `timeout` | for the whole drill, image downloads and restore included; `1h` if left out |
| `max_shrink` | how many percent smaller than the last good one the backup may be; `50` if left out, `100` for no limit |

## notify

Each entry has one of these:

| Setting | Meaning |
|---|---|
| `ntfy` | address of an [ntfy](https://ntfy.sh) topic |
| `webhook` | address that gets the result as JSON, by POST |
| `command` | list; the program gets the result as JSON on its standard input |
| `ping` | address called after every `run` that names no drills: as it is when all is well, with `/fail` behind it when not. For Uptime Kuma push addresses, `status` is set instead |

`on: always` also reports drills that passed; without it only the others are. Try it with `undisaster notify-test`.

## Environment

`RESTIC_BINARY` is the path of restic, if it is not found by itself. Other `RESTIC_` settings for the repository and password are ignored; the config decides.
