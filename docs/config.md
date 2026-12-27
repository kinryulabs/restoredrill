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
