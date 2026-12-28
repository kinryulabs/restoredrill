# Design

undisaster answers one question: if this machine died now, would the app come back?

A drill: find the newest snapshot, check its age and the free disk space, restore it to a
throwaway folder, start the app and its database on a network with no way out, run the
checks, record the result, delete everything.

## Rules

1. Never write to a backup (what a `command` source does is up to its author), and never touch the live app. Only the throwaway copy is mounted.
2. A restored app has real credentials in it. It must not reach the internet or the LAN.
   Images are pulled before the drill network exists. No ports are published.
3. Always clean up: on success, failure, timeout, Ctrl-C. After a hard kill, the next run or
   `undisaster clean` removes what was left in the same work folder, found by label and by marker file.
4. `fail` means the backup is not good enough. `error` means nothing was proven. Never
   report `pass` when a check did not run. A recipe with no checks is invalid.
5. Backups are untrusted input: paths and symlinks must not lead outside the restored tree,
   and neither must anything a file format can name, such as SQLite's super-journal.
6. Secrets never appear in output, history, notifications or the process arguments
   undisaster itself builds. What a recipe puts in `command` or `setup` is visible there.
7. File names come from the backup. In a message they must not mention people, add formatting
   or make a link, and an error about a message must not name its address.

## Packages

| Package | Job |
|---|---|
| `model` | shared types and interfaces |
| `config` | read YAML strictly, fill `${var}`, validate, built-in recipes |
| `source` | restic, plain folders, tar files, commands |
| `engine` | podman and docker, through their command lines |
| `check` | the check types, and safe path lookup in the restored tree |
| `drill` | runs one drill from start to clean-up |
| `report` | terminal, JSON, HTML, history, overdue |
| `notify` | ntfy, Discord, Slack, Telegram, Gotify, email, webhook, command, ping |

Exit status: 0 all passed, 1 a backup failed or is overdue, 2 a drill could not be carried out.
