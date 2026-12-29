#!/bin/sh
# A few drills with one container engine, for the test workflow on GitHub.
# Usage: e2e/engines.sh PATH-TO-UNDISASTER docker|podman|rootful
set -eu
engine=$2 run=$2 und=$1
if [ "$engine" = rootful ]; then
	engine=podman run="sudo podman" und="sudo $1"
fi
dir=$(mktemp -d)
cleanup() {
	$run rm --force --volumes und-live >/dev/null 2>&1 || true
	sudo rm -rf "$dir"
}
trap cleanup EXIT
mkdir "$dir/backup"

$run run --detach --name und-live --env POSTGRES_PASSWORD=live docker.io/library/postgres:17.12 >/dev/null
for _ in $(seq 60); do
	$run exec und-live pg_isready --quiet --host=127.0.0.1 --username=postgres && break
	sleep 1
done
$run exec und-live psql --quiet --username=postgres --command='CREATE TABLE orders AS SELECT generate_series(1, 5000) AS id'
$run exec und-live pg_dump --username=postgres postgres > "$dir/backup/good.sql"
head -c 20000 "$dir/backup/good.sql" > "$dir/backup/cut.sql"
touch -d "1 hour ago" "$dir/backup/cut.sql" # else it might still be being written

# An app on restored files: mounts, the http probe and files owned by another user.
mkdir -p "$dir/backup/site"
echo 'it came back' > "$dir/backup/site/index.html"
cat > "$dir/web.yaml" <<'END'
name: web
description: A web server on restored files.
services:
  - name: web
    image: docker.io/library/nginx:1.29-alpine
    mounts:
      - {from: site, to: /usr/share/nginx/html}
    setup:
      - [sh, -c, "mkdir /usr/share/nginx/html/cache && chown -R nginx /usr/share/nginx/html/cache && chmod 700 /usr/share/nginx/html/cache"]
    ready:
      http: {url: "http://web/"}
checks:
  - type: http
    name: The page is there
    http: {url: "http://web/", contains: it came back}
  - type: exec
    name: There is no way out
    service: web
    command: [sh, -c, "! wget -q -T 5 -O /dev/null http://1.1.1.1/ && ! nslookup example.com"]
END
cat > "$dir/undisaster.yaml" <<END
engine: $engine
state_dir: $dir/state
drills:
  - {name: good, max_age: 1d, source: {type: dir, path: $dir/backup}, recipe: postgres, vars: {dump: good.sql, query: "SELECT count(*) FROM orders", min: "5000"}}
  - {name: cut, max_age: 1d, source: {type: dir, path: $dir/backup}, recipe: postgres, vars: {dump: cut.sql, query: "SELECT count(*) FROM orders", min: "5000"}}
  - {name: web, max_age: 1d, source: {type: dir, path: $dir/backup}, recipe: ./web.yaml}
END

failed=0
expect() { # name, status, extra options
	name=$1 want=$2
	shift 2
	got=$($und run --json -c "$dir/undisaster.yaml" "$@" "$name" 2>"$dir/err" | grep -o '"status": *"[a-z]*"' | head -n 1 | cut -d'"' -f4) || true
	echo "$name: $got"
	if [ "$got" != "$want" ]; then
		echo "  want $want"
		$und run --verbose -c "$dir/undisaster.yaml" "$name" || true
		failed=1
	fi
}
expect good pass
expect cut fail
expect web pass
$und run --jobs 3 -c "$dir/undisaster.yaml" || [ $? = 1 ] || failed=1

left=$($run ps --all --quiet --filter label=undisaster=1; $run volume ls --quiet --filter label=undisaster=1; $run network ls --quiet --filter label=undisaster=1; sudo ls "$dir/state/work")
if [ -n "$left" ]; then
	echo "left behind: $left"
	failed=1
fi
exit $failed
