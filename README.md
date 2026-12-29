# undisaster

Proves your backups work, by restoring them and checking that the app comes back.

On a schedule, it restores your newest backup to a throwaway folder, starts the real app and its database on it in sealed-off containers, checks the data, and deletes everything. You find out in time, not on the day the disk dies.

```
PASS   vault came back: restored and checked in 14s.
FAIL   cloud would not fully come back: 3 of 1,204 files the database lists are missing
ERROR  wiki could not be tested: the password in password_file does not open this restic repository
```

![Status page with example data: which apps would come back, and why not](docs/img/status.png)

## What it catches

`restic check` tells you the backup is stored correctly. It cannot tell you that it is a backup of the right things. undisaster notices when

- the database and the files disagree: attachments or photos the database lists were never backed up, or were cut short
- the database dump is empty, cut off, or does not load
- the backup job stopped weeks ago and nobody noticed (for plain folders, see [Limits](#limits))
- the app does not start on the restored data
- the disk was not mounted, and you have been backing up an empty folder
- the backup is suddenly less than half of what it was
- photos and documents hold scrambled data, as after ransomware or on a failing disk

`FAIL` means the backup is not good enough. `ERROR` means the drill could not be carried out, so nothing is proven either way.

## Start

Needs Linux. Reads [restic](https://restic.net) repositories, plain folders, tar files, and through your own commands [Borg, Kopia and anything else](docs/sources.md). Recipes that start an app also need podman (rootless is best) or docker.

Download a binary, `.deb` or `.rpm` from [releases](https://github.com/kinryulabs/undisaster/releases), or build it with Go 1.26 or newer:

```
go install github.com/kinryulabs/undisaster/cmd/undisaster@latest
```

The packages also bring the man page and completion for bash, zsh and fish. Otherwise `undisaster completion bash` prints it; load that from your `.bashrc`, or likewise for the others.

Releases after v0.1.0 carry a signed statement from GitHub of which workflow and commit made them. To check a file you downloaded, with `gh` 2.49 or newer:

```
gh attestation verify undisaster-linux-amd64 --repo kinryulabs/undisaster --signer-workflow kinryulabs/undisaster/.github/workflows/release.yml
```

Then have a config written that fits your backup:

```
undisaster init --repo /mnt/backup/restic --password-file /etc/restic/password
undisaster init --dir /mnt/backup/app        # or for a plain copy
```

It lists the newest snapshot of each machine, recognises the apps and dumps in it, and writes `undisaster.yaml` with a drill for each. Go through the lines marked `CHECK`, above all the versions, and replace every `FILL-IN`. [What it can tell](docs/config.md#undisaster-init)

```
undisaster check             # do the backups open?
undisaster run
undisaster status
undisaster recipes           # the apps it knows
undisaster recipes nextcloud # what one of them needs
```

A config, to write by hand (`undisaster init` alone gives a starter):

```yaml
drills:
  - name: vault
    every: 7d        # overdue after a week without a pass
    max_age: 2d      # fail when the newest backup is older
    source:
      type: restic
      repo: /mnt/backup/restic
      password_file: /etc/restic/password
      host: myserver
      include: [/srv/vaultwarden]   # restore only this
    recipe: vaultwarden
    vars:
      data: srv/vaultwarden
      version: 1.38.0

notify:
  - ntfy: https://ntfy.sh/your-long-random-topic
  - ping: https://hc-ping.com/your-id   # see below
```

It can also tell you by Discord, Slack, Telegram, Gotify, email, a webhook or a [command of yours](docs/config.md#notify).

[All settings](docs/config.md) · [Sources](docs/sources.md) · `restic ls latest` shows the paths in a restic backup.

## Recipes

| Recipe | Proves |
|---|---|
| `vaultwarden` | users and items are there, every attachment is there in full, the server runs on the data |
| `nextcloud`, `nextcloud-mysql` | with PostgreSQL, or MariaDB and MySQL: the dump loads, every file users stored is there in full, Nextcloud starts |
| `immich` | the dump loads, every original photo and video is there and matches its checksum, the server starts |
| `forgejo`, `forgejo-postgres`, `forgejo-mysql` | with SQLite, PostgreSQL, or MariaDB and MySQL: every repository is there, undamaged and at the commit the database knows, attachments and packages are complete, the server runs |
| `gitea` | with SQLite: the same as `forgejo`, and the server lists the repositories |
| `paperless`, `paperless-sqlite` | with PostgreSQL, or SQLite: the database is sound, every document is there and matches its checksum, the server starts |
| `bookstack` | with MariaDB or MySQL: the dump loads, every image and attachment is there, the newest page opens |
| `wordpress` | with MariaDB or MySQL: the dump loads, every upload, the theme and all active plugins are there, visitors see the site |
| `jellyfin` | accounts, libraries and what people watched are there, pictures and, if you like, every film are complete, the server runs |
| `homeassistant` | accounts, devices, history and every automation are there, it starts with its own settings and not in recovery mode |
| `postgres`, `mysql`, `mongodb` | a dump loads into a real server, and your own query or collection holds enough data |
| `postgres-data` | a real server recovers on a data directory from `pg_basebackup`, pgBackRest or WAL-G, no table is damaged, and your own query holds enough data |
| `files` | a folder restores, with enough files, recent ones, and photos and documents that are not scrambled |

For anything else, [write one](docs/recipes.md): it is one YAML file. Recipes for more apps are the most useful thing you can contribute.

## Run it on a schedule

With cron, once a night, after the backup. Cron needs full paths, and the folder for the page must exist:

```
30 4 * * *  /usr/local/bin/undisaster run --due -c /home/me/undisaster.yaml --html /home/me/status.html
```

Or with a systemd timer, as yourself and not as root. It also makes up for nights the machine was off. Copy [the two units](packaging/systemd) to `~/.config/systemd/user/`; packages put them in `/usr/share/doc/undisaster/systemd`. They expect the config at `~/undisaster.yaml`. Then:

```
systemctl --user daemon-reload
systemctl --user enable --now undisaster.timer
loginctl enable-linger      # run also while you are not logged in
```

`--due` skips drills that passed within `every`, but still looks at the age of their newest backup, so a backup job that has stopped is noticed the next night.

**As which user?** Best as an ordinary one, with rootless podman. It has to be able to read the repository and the password. If root makes your backups, give that user read access, for example with `setfacl -R -m u:me:rX,d:u:me:rX /mnt/backup/restic`.

Exit status: 0 all good, 1 a backup failed or is overdue, 2 could not be tested.

Several drills run side by side when there is memory for it (`jobs` in the config). One that cannot be tested in such company is tried again by itself before you hear about it.

**Who checks the checker?** A program that has stopped running sends no alarm. So have something else wait for it: `ping` calls an address after every scheduled run, for a monitor such as [healthchecks.io](https://healthchecks.io) or an Uptime Kuma push monitor that raises the alarm when the call stays away. `--metrics FILE` writes the same for Prometheus. A mistake in the config that keeps it from being read at all reaches only that monitor. And `undisaster selftest` breaks a made-up backup in nine ways and shows that each is noticed.

**Large backups, many drills, several machines?** A drill can open [a random sample](docs/config.md#large-backups) of the files and look up the rest, `run --for 3h` stops in time, and one page can show [every machine](docs/config.md#several-machines).

A backup less than half the size of the one that last passed is a `FAIL`, as long as `source` stays the same. If you deleted that much on purpose, run the drill once with `--accept-shrink`, or set `max_shrink` (percent) in the drill.

## Safety

- Backups are only read, unless a `command` you wrote does otherwise. restic runs with `--no-lock`, and only its `snapshots`, `stats`, `ls` and `restore` commands are used.
- The live app is never touched. Containers get the throwaway copy.
- A restored app holds real passwords and may want to send mail or run jobs. Its network has no way out, and no ports are published. Images are downloaded beforehand.
- The copy is deleted after every drill, also after a failure or Ctrl-C. After a power cut, the next run clears up, or `undisaster clean`. With podman, a restored app that was left behind also stops by itself.
- A drill stops when less than 500 MB are left on the disk it restores to, or on the one containers grow on.
- Run by root, it refuses a config that others can change.
- Results name a few missing files, but never hold file contents, passwords or app output. `--verbose` does print app output.

During a drill your data exists a second time, unencrypted, in `work_dir`. Put that on a disk you trust, with room for the largest restore.

## Limits

- Young software. Every built-in recipe was tested against the real app, with good backups and with ones broken on purpose, on rootless podman. With Docker, and with podman run by root, a database and a web server are tested on every change, but not every recipe. Reports are welcome.
- A pass proves what the recipe checks and nothing more.
- Each container gets at most 2 GB of memory, unless the recipe says otherwise.
- A plain folder has no backup date, so its newest file stands in for it. See [`dated_by`](docs/sources.md#dir). If you copy it with `scp` or `sftp`, use their option `-p`: otherwise every file looks new. Dumps with a date in their name are judged by that as well.
- Scrambled content is only noticed in files whose type is known by their name, and in databases.
- The image version has to match your live app, and you have to keep it up to date in the config.

## Similar tools

[Homebutler](https://github.com/Higangssh/homebutler) drills the backups it makes itself. [Databasus](https://github.com/databasus/databasus) does the same for its PostgreSQL dumps. [PVE Backup Proofing](https://github.com/Breadth-Security/PVE-Backup-Proofing) boots whole Proxmox guests. undisaster works with the backups you already have, and compares the files with what the database lists.

Apache-2.0. [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) · [Design](docs/DESIGN.md)
