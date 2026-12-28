# Where backups come from

Set in each drill, under `source`. undisaster only reads backups.

## restic

```yaml
source:
  type: restic
  repo: /mnt/backup/restic          # or sftp:, s3:, rest:, b2: ...
  password_file: /etc/restic/password   # or password_command: "pass show restic"
  env_file: /etc/restic/env         # NAME=value lines, for cloud credentials
  host: myserver                    # when several machines share the repository
  path: /srv/app                    # when one machine has several backups
  tags: [nightly]
  include: [/srv/app/data]          # restore only this
```

Without `include` the whole snapshot is restored, however little the recipe looks at. Name every folder the recipe needs.

The paths in a recipe's settings are those inside the backup. `restic ls latest` shows them. They can differ from what `restic snapshots` prints, namely when the backup was made with a relative path.

**An older backup now and then.** Damage is often noticed late, when only old backups can help. `older_than` passes over younger ones. Use it in a second drill:

```yaml
  - name: photos-from-last-month
    every: 30d
    max_age: 45d            # longer than older_than
    source: {type: restic, repo: /mnt/backup/restic, password_file: /etc/restic/password, older_than: 30d}
```

`archive` has it too. If the app was updated since, set the version from back then.

## dir

A plain copy, such as one made by rsync. A folder has no backup date, so its newest file stands in for it. If nothing in it changes for days, name a file your backup job always writes:

```yaml
source:
  type: dir
  path: /mnt/backup/app
  dated_by: backup.log
```

## archive

Tar files, plain or compressed, such as those of docker-volume-backup. Needs GNU tar, and `zstd` or `xz` for archives made with them. The newest match is used, dated by its file time.

```yaml
source:
  type: archive
  path: /mnt/backup/app-*.tar.gz
```

## command

Everything else. `time_command` prints when the newest backup was made, and after a space its name. `command` restores it into the folder it is started in, and finds that name in `$UNDISASTER_SNAPSHOT`. Without a zone the time counts as local. Printing nothing means there is no backup, which is a `FAIL`.

What these commands do is up to you: have them read, and not write. A command that stops with an error gives `ERROR`, never `FAIL`, as nobody but the backup program knows what it means.

**Borg** (tested with 1.4). `borg.env` holds `BORG_REPO=` and `BORG_PASSPHRASE=`:

```yaml
source:
  type: command
  env_file: /etc/undisaster/borg.env
  time_command: [borg, list, --last, "1", --format, "{time:%Y-%m-%dT%H:%M:%S} {archive}{NL}"]
  command: [sh, -c, 'borg extract "::$UNDISASTER_SNAPSHOT"']
```

**Kopia** (tested with 0.23; needs `jq`). `kopia.env` holds `KOPIA_PASSWORD=` and, if it is not in the usual place, `KOPIA_CONFIG_PATH=`:

```yaml
source:
  type: command
  env_file: /etc/undisaster/kopia.env
  time_command: [sh, -c, "kopia snapshot list /srv/app --json --max-results=1 | jq -r '.[] | .startTime + \" \" + .id'"]
  command: [sh, -c, 'kopia snapshot restore "$UNDISASTER_SNAPSHOT" .']
```
