# restoredrill

Proves your backups work, by restoring them and checking that the app comes back.

On a schedule, it restores your newest backup to a throwaway folder, starts the real app and its database on it in sealed-off containers, checks the data, and deletes everything. You find out in time, not on the day the disk dies.

```
PASS   vault came back: restored and checked in 14s.
FAIL   cloud would not fully come back: 3 of 1,204 files the database lists are missing
ERROR  wiki could not be tested: the password in password_file does not open this restic repository
```

![Status page with example data: which apps would come back, and why not](docs/img/status.png)

## What it catches

`restic check` tells you the backup is stored correctly. It cannot tell you that it is a backup of the right things. restoredrill notices when

- the database and the files disagree: attachments or photos the database lists were never backed up, or were cut short
- the database dump is empty, cut off, or does not load
- the backup job stopped weeks ago and nobody noticed (for plain folders, see [Limits](#limits))
- the app does not start on the restored data
- the disk was not mounted, and you have been backing up an empty folder

`FAIL` means the backup is not good enough. `ERROR` means the drill could not be carried out, so nothing is proven either way.

## Start

Needs Linux and [restic](https://restic.net), or a plain folder copy. Recipes that start an app also need podman (rootless is best) or docker.

Download a binary from [releases](https://github.com/kinryulabs/restoredrill/releases), or build it with Go 1.24 or newer:

```
go install github.com/kinryulabs/restoredrill/cmd/restoredrill@latest
```

Then:

```
restoredrill init              # writes restoredrill.yaml
restoredrill recipes           # the apps it knows
restoredrill recipes nextcloud # what one of them needs
restoredrill run --verbose
restoredrill status
```

A config:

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
    recipe: vaultwarden
    vars:
      data: srv/vaultwarden
      version: 1.38.0

notify:
  - ntfy: https://ntfy.sh/your-long-random-topic
```

## Recipes

| Recipe | Proves |
|---|---|
| `vaultwarden` | users and items are there, every attachment is there in full, the server runs on the data |
| `nextcloud` | with PostgreSQL: the dump loads, every file users stored is there in full, Nextcloud starts |
| `postgres`, `mysql` | a dump loads into a real server, and your own query finds enough data |
| `files` | a folder restores, with enough files and recent ones |

For anything else, [write one](docs/recipes.md): it is one YAML file. Recipes for more apps are the most useful thing you can contribute.

## Run it on a schedule

With cron, once a night. `--due` skips drills that passed recently:

```
30 4 * * *  restoredrill run --due -c /etc/restoredrill.yaml --html /var/lib/restoredrill/status.html
```

Exit status: 0 all good, 1 a backup failed or is overdue, 2 could not be tested. `notify` reports drills that ran. A run that could not start, because of a mistake in the config or because another one is still going, only shows in the exit status, so have cron or your monitoring watch that too.

## Safety

- Backups are only read. restic runs with `--no-lock`, and only its `snapshots`, `stats` and `restore` commands are used.
- The live app is never touched. Containers get the throwaway copy.
- A restored app holds real passwords and may want to send mail or run jobs. Its network has no way out, and no ports are published. Images are downloaded beforehand.
- The copy is deleted after every drill, also after a failure or Ctrl-C. After a power cut, the next run with the same `work_dir` clears up, or `restoredrill clean`.
- Results name a few missing files, but never hold file contents, passwords or app output. `--verbose` does print app output.

During a drill your data exists a second time, unencrypted, in `work_dir`. Put that on a disk you trust, with room for the largest restore.

## Limits

- Young software. Every built-in recipe was tested against the real app, with good backups and with ones broken on purpose, on rootless podman. **Docker and rootful podman are supported in the code but have not been tested yet.** Reports are welcome.
- A pass proves what the recipe checks and nothing more.
- Each container gets at most 2 GB of memory. An app that needs more will fail its drill.
- A plain folder has no backup date, so its newest file stands in for it. If nothing in it changes for days, name a file your backup job always writes, with `dated_by`.
- restic and plain folders only. Borg and Kopia are wanted.
- The image version has to match your live app, and you have to keep it up to date in the config.

## Similar tools

[Restorable](https://github.com/restorable-dev/restorable) (restic) and [backup-restore-tester](https://github.com/heetdalsania/backup-restore-tester) (restic, Borg, Kopia, archives) also test restores. restoredrill's focus is the whole app: database and app running together, and the files compared with what the database lists.

Apache-2.0. [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) · [Design](docs/DESIGN.md)
