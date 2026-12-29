# The config file

`undisaster.yaml`, or any file named with `-c`. Unknown settings are refused. Relative paths start at the folder of the file. Times are written like `10m`, `36h` or `7d`. Passwords stay in files of their own.

| Setting | Meaning |
|---|---|
| `drills` | list, see below |
| `notify` | list, see below |
| `state_dir` | history of results; `~/.local/state/undisaster` if left out. Needed when there is no `HOME`, as in a systemd system service |
| `work_dir` | where backups are restored to for the time of a drill; `work` in `state_dir` if left out. Needs room for the largest restore |
| `jobs` | how many drills may run at the same time. Left out: up to 4, by free memory and processors. `run --jobs N` overrides it |
| `others` | list of files with the results of other machines, see [below](#several-machines) |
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

The backup is only read. To learn the database and version, dumps and SQLite databases of up to 200 MB and the apps' own settings files are restored from restic into the folder for temporary files (`TMPDIR`), read, and deleted at once.

| Found by | Becomes |
|---|---|
| `db.sqlite3` next to `rsa_key.*` | `vaultwarden` |
| `config/config.php` of a Nextcloud | `nextcloud` or `nextcloud-mysql`, by its `dbtype` |
| `backups/immich-db-backup-*`, or Immich's `.immich` files | `immich` |
| `git/repositories` with `gitea/conf/app.ini` | `forgejo`, `forgejo-postgres`, `forgejo-mysql` or `gitea`, by its tables and `DB_TYPE` |
| `documents/originals` with `thumbnails` or `archive` | `paperless` or `paperless-sqlite` |
| `wp-config.php` next to `wp-content` | `wordpress` |
| `www` folder of the linuxserver.io image with BookStack's `.env` | `bookstack` |
| `.HA_VERSION` or other files of Home Assistant's config folder | `homeassistant` |
| `data/jellyfin.db` | `jellyfin`, with your films if the database proves where they are |
| `.sql`, `.dump`, `.backup`, `.archive`, also compressed | the app whose tables they hold, or else `postgres`, `mysql` or `mongodb` |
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
| `timeout` | for the whole drill, image downloads and restore included; `1h` if left out. The systemd unit ends a whole run after 23 hours |
| `max_shrink` | how many percent smaller than the last good one the backup may be; `50` if left out, `100` for no limit |
| `sample` | how much to restore of very large folders, such as `20g`: see [below](#large-backups) |

## Large backups

With `sample: 20g`, a drill restores everything except the folders with the bulk of the files. From those it picks up to 1,000 files at random, 20 GB at most, and opens them. The others are looked up in the backup's own list: a file that is missing or has the wrong size is still found, however many there are.

What a sample can miss is damage inside files that were not picked. If 1 file in 300 is damaged, a drill notices 96 times in 100, and every drill picks anew. After a `FAIL` or an `ERROR`, the same files are looked at again until they pass. Files larger than `sample` itself are never opened; the result counts them. The result says how many files were not opened. `restic check --read-data-subset` reads the rest of a repository bit by bit.

It works with restic and `dir`, and the recipes `files`, `nextcloud`, `nextcloud-mysql` and `immich`. Your own recipe can [allow it](recipes.md#sample).

To keep a night's work within bounds, `run --for 3h` starts no more drills after three hours. The drills that were proven longest ago always go first.

Drills with the same `source`, down to `include`, restore it once if they run together and no app gets the restored files, as with several databases in one folder of dumps.

## Several machines

Let each machine write `undisaster status --json > NAME.json` after its drills, and bring the files to one place in whatever way you already copy files. There, a config with

```yaml
others: [/srv/undisaster/*.json]
```

makes `status`, `--html` and `--metrics` show them all, each drill with the name of its machine. A machine that stops sending turns overdue. No drills are needed in that config.

## notify

Each entry has one of these:

| Setting | Meaning |
|---|---|
| `ntfy` | address of an [ntfy](https://ntfy.sh) topic. `token_file` if it needs an access token |
| `discord` | address of a webhook (channel settings, Integrations) |
| `slack` | address of an [incoming webhook](https://docs.slack.dev/messaging/sending-messages-using-incoming-webhooks) |
| `telegram` | number of a chat, or the `@name` of a channel. `token_file` holds the token of your bot. Write to the bot first, or it may not write to you |
| `gotify` | address of the server. `token_file` holds the token of an application |
| `email` | who gets the mail, with commas between several; see below |
| `webhook` | address that gets the result as JSON, by POST |
| `command` | list; the program gets the result as JSON on its standard input |
| `ping` | address called after every `run` that names no drills: as it is when all is well, with `/fail` behind it when not. For Uptime Kuma push addresses, `status` is set instead |

```yaml
notify:
  - telegram: 123456789
    token_file: telegram-token
  - gotify: https://gotify.example.org
    token_file: gotify-token
  - discord: https://discord.com/api/webhooks/1234/your-token
  - slack: https://hooks.slack.com/services/T000/B000
    token_file: slack-token     # the part after the last /
  - email: me@example.org
    smtp: mail.example.org:587
    user: backup@example.org
    password_file: mail-password
```

The address of a Discord or Slack webhook is a secret. To keep it out of the config, leave off its last part and put that into `token_file`.

For `email`:

| Setting | Meaning |
|---|---|
| `smtp` | mail server and port. On port 465 the connection is encrypted from the start, on others with STARTTLS |
| `user`, `password_file` | login, if the server wants one. The password is only sent over an encrypted connection to a server with a valid certificate |
| `from` | the sender; `user` if left out |

`on: always` also reports drills that passed; without it only the others are. Try it with `undisaster notify-test`.

## Environment

`RESTIC_BINARY` is the path of restic, if it is not found by itself. Other `RESTIC_` settings for the repository and password are ignored; the config decides.
