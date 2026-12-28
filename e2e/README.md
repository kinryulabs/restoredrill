# End-to-end tests

They start the real apps, fill them with data the way a user would, back them up with restic, and run the compiled `undisaster` on good backups and on backups broken on purpose. Every drill must give the right verdict for the right reason, leave no container, network, volume or folder behind, and not change a byte in the restic repository.

```
go test -tags e2e ./e2e -v -timeout 60m                 # all
go test -tags e2e ./e2e -v -timeout 60m -run 'TestPostgres$'   # one app
go test -tags e2e ./e2e -v -timeout 60m -run 'Vaultwarden/healthy$'
```

`-run` takes `Vaultwarden`, `Postgres`, `MySQL`, `MariaDB`, `MongoDB`, `Nextcloud`, `Immich`, `Forgejo` (also `ForgejoPostgres`, `ForgejoMariaDB`, `ForgejoMySQL`), `Gitea`, `Paperless` (also `PaperlessSQLite`, `PaperlessVersion2`), `BookStack`, `WordPress`, `Jellyfin`, `HomeAssistant`, `PostgresData` (also `PostgresDataHoles` and others), `PgBackRest`, `WALG` or `App`.

`NextcloudOlder`, `NextcloudMariaDBOlder`, `ForgejoOlder`, `ForgejoPostgresOlder`, `ForgejoMariaDBOlder`, `PaperlessOlder` and `PaperlessSQLiteOlder` run a few drills with an old version of the app, live and in the drill. To try another one: `E2E_OLDER=31.0.14 go test -tags e2e ./e2e -v -timeout 60m -run 'NextcloudOlder$'`.

- Needs rootless podman and restic (on the PATH, or in `RESTIC_BINARY`), and downloads the apps' images.
- Tests can run side by side, also in several terminals. The apps are prepared at the same time; the drills take turns, to keep the load down.
- `PgBackRest` and `WALG` run the examples in [docs/sources.md](../docs/sources.md) as they are written there. They download the two programs into a container.
- Nextcloud needs about 5 GB in the temporary folder. If yours is in memory, choose another: `TMPDIR=/var/tmp`.
- Containers are called `rde2e-...`, publish ports on 127.0.0.1 only, and are removed at the end. If you kill the tests, remove those and the `rde2e-*` folders yourself; `podman unshare rm -r` can delete files that belong to container users.
