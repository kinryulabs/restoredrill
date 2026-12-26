# Contributing

The most useful contribution is a recipe for an app you run.

A recipe is one YAML file in `recipes/`. It is accepted when you have shown that it
**passes on a good backup and fails on a broken one**: leave out a folder, cut the dump
short, empty the database. A recipe that passes on a broken backup is worse than none.

- Write check names as claims a non-expert understands: "Every attachment in the database is there".
- Check that the database and the files agree (`files_match`) wherever the app stores both.
- Take the image version from a variable. It has to match the live app.

For code:

```
gofmt -l . && go vet ./... && go test ./...
```

Tests that need restic or podman skip themselves when those are missing. Set
`RESTIC_BINARY` if restic is not on your PATH. [docs/DESIGN.md](docs/DESIGN.md) has the
rules the code must keep.
