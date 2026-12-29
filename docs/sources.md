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

Needs restic 0.12 or newer; older ones do not report all damage. `RESTIC_BINARY` names another restic than the one in the `PATH`.

Snapshots of more than one job are refused, because the newest could hide that another job has stopped. If yours are of one job whose host name or folders change, as with snapper or `mktemp`, pick them by `host` or `tags` and set `one_job: true`. In `include` and in the recipe's paths, write `*` for what changes: `/.snapshots/*/snapshot`.

Without `include` the whole snapshot is restored, however little the recipe looks at. Name every folder the recipe needs.

The paths in a recipe's settings are those inside the backup. `restic ls latest` shows them. They can differ from what `restic snapshots` prints, namely when the backup was made with a relative path.

**An older backup now and then.** Damage is often noticed late, when only old backups can help. `older_than` passes over younger ones. Use it in a second drill:

```yaml
  - name: photos-from-last-month
    every: 30d
    max_age: 45d            # longer than older_than
    source: {type: restic, repo: /mnt/backup/restic, password_file: /etc/restic/password, older_than: 30d}
    recipe: files
    vars: {path: srv/photos}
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

Tar files, plain or compressed, such as those of docker-volume-backup. Needs GNU tar, and `zstd`, `xz` or `lz4` for archives made with them. The newest match is used: by the dates in the names if all of them have one, else by file time. If its name is much older than its file, the result is an `ERROR`: a copy job may go on after the backup job has died.

```yaml
source:
  type: archive
  path: /mnt/backup/app-*.tar.gz
```

## command

Everything else. `time_command` prints when the newest backup was made, and after a space its name. The time is written as `2026-01-31T04:00:00Z` or in seconds since 1970. `command` restores it into the folder it is started in, and finds that name in `$UNDISASTER_SNAPSHOT`. Without a zone the time counts as local. Printing nothing means there is no backup, which is a `FAIL`. If the command does not keep the files' dates, as with `age -d … > app.sql`, set the recipe's `dump_age` to `""`.

What these commands do is up to you: have them read, and not write. They have no terminal, so nothing can ask for a password, and `sudo` needs a `NOPASSWD` rule. A command that stops with an error gives `ERROR`, never `FAIL`, as nobody but the backup program knows what it means. With a pipe, only the last program counts, so start it with `bash -o pipefail -c`: `[bash, -o, pipefail, -c, "age -d … | tar -x"]`. And see that the program reads the backup itself, not a cache of its own on this machine, which would hide that the backup is gone.

**Borg** (tested with 1.4). `borg.env` holds `BORG_REPO=` and `BORG_PASSPHRASE=`:

```yaml
source:
  type: command
  env_file: /etc/undisaster/borg.env
  time_command: [borg, list, --glob-archives, "app-*", --last, "1", --format, "{time:%Y-%m-%dT%H:%M:%S} {archive}{NL}"]
  command: [sh, -c, 'borg extract "::$UNDISASTER_SNAPSHOT"']
```

`app-*` stands for the names of this backup job's archives: without it, the newest archive of any job is taken. For a repository without encryption add `BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes` to `borg.env`, and for one that was moved `BORG_RELOCATED_REPO_ACCESS_IS_OK=yes`; Borg would ask otherwise.

**Kopia** (tested with 0.23; needs `jq`). Kopia keeps a cache, from which it would restore even if the repository were empty. So connect once more for the drills, without one:

```sh
kopia --config-file=/etc/undisaster/kopia.config repository connect filesystem --path=/mnt/backup/kopia \
  --readonly --content-cache-size-mb=0 --metadata-cache-size-mb=0
```

`kopia.env` holds `KOPIA_CONFIG_PATH=/etc/undisaster/kopia.config` and `KOPIA_PASSWORD=`:

```yaml
source:
  type: command
  env_file: /etc/undisaster/kopia.env
  time_command:
    - sh
    - -c
    - |
      i=$(kopia snapshot list /srv/app --json --max-results=1) || exit
      echo "$i" | jq -r '.[] | if (.rootEntry.summ.numFailed // 0) > 0 then error("the newest snapshot lacks files that Kopia could not read") else .startTime + " " + .id end'
  command: [sh, -c, 'kopia --log-level=warning snapshot restore "$UNDISASTER_SNAPSHOT" .']
```

**pgBackRest** (tested with 2.60; needs `jq`), for the recipe [`postgres-data`](recipes.md#postgres-data) with `data: data`. Replace `main` by the name of your stanza:

```yaml
source:
  type: command
  time_command:
    - sh
    - -c
    - |
      i=$(pgbackrest --stanza=main --allow-root info --output=json) || exit
      echo "$i" | jq -r '.[0] | if .status.code == 2 then empty elif .status.code == 0
        then .backup[-1] | "\(.timestamp.stop) \(.label)" else error(.status.message) end'
  command:
    - sh
    - -c
    - |
      pgbackrest --stanza=main restore --set="$UNDISASTER_SNAPSHOT" --type=none \
        --reset-pg1-host --pg1-path="$PWD/data" --tablespace-map-all="$PWD/tablespaces" \
        --lock-path="$PWD/lock" >&2 || exit
      cd data || exit
      for t in pg_tblspc/*; do # put each tablespace in the place of the link to it
        [ ! -L "$t" ] || { d=$(readlink "$t"); rm "$t"; mv "$d" "$t"; }
      done
      wal=$(sed -n 's/^START WAL.*file \(.*\))/\1/p' backup_label)
      while pgbackrest --stanza=main --allow-root --reset-pg1-host --pg1-path="$PWD" --no-archive-async \
        archive-get "$wal" "pg_wal/$wal"; code=$?; [ $code = 0 ]; do
        n=$((0x$(echo "$wal" | cut -c 9-16) * 256 + 0x$(echo "$wal" | cut -c 17-24) + 1))
        wal=$(echo "$wal" | cut -c 1-8)$(printf '%08X%08X' $((n / 256)) $((n % 256)))
      done
      [ $code = 1 ] # there is no such segment, so the one before was the last
```

**WAL-G** (tested with 3.0.10; needs `jq`), for the same recipe with `data: data` and `data_age: ""`, as WAL-G gives every file the time of the restore. `max_age` still looks at the age of the backup. `walg.env` holds `WALG_S3_PREFIX=` or the like, and the credentials:

```yaml
source:
  type: command
  env_file: /etc/undisaster/walg.env
  time_command:
    - sh
    - -c
    - |
      i=$(wal-g backup-list --json) || exit
      echo "$i" | jq -r 'max_by(.time) | select(.) | "\(.time) \(.backup_name)"'
  command:
    - sh
    - -c
    - |
      wal-g backup-fetch data "$UNDISASTER_SNAPSHOT" || exit
      cd data || exit
      wal=$(sed -n 's/^START WAL.*file \(.*\))/\1/p' backup_label)
      while said=$(wal-g wal-fetch "$wal" "pg_wal/$wal" 2>&1); code=$?; [ $code = 0 ]; do
        n=$((0x$(echo "$wal" | cut -c 9-16) * 256 + 0x$(echo "$wal" | cut -c 17-24) + 1))
        wal=$(echo "$wal" | cut -c 1-8)$(printf '%08X%08X' $((n / 256)) $((n % 256)))
      done
      [ $code = 74 ] || { echo "$said" >&2; exit 1; } # 74: there is no such segment, so the one before was the last
```

- WAL-G tries a damaged file again for about an hour. `WALG_DOWNLOAD_FILE_RETRIES=0` in `walg.env` makes that a few minutes, and `WALG_DOWNLOAD_CONCURRENCY=1` as well makes it none, but restores more slowly.
- If the server has tablespaces, WAL-G also makes links to them in the server's original data directory, on the machine that runs the drill, unless they are there already. The files themselves go where they should.

pgBackRest and WAL-G: both examples fetch the newest backup and all WAL archived since, so the drill sees the data as of the last archived segment. A gap in the WAL that comes after the backup ends the replay early without an error: let your query look for recent rows, and run `pgbackrest verify` or `wal-g wal-verify integrity` as well. The loops count in segments of 16 MB, which is PostgreSQL's default, and stay on the timeline of the backup. A file damaged in the repository makes the program stop, which is an `ERROR`; WAL that the backup needs and that is not there is a `FAIL`.
