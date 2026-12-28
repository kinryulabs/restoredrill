#!/bin/sh
# Drills on restic repositories behind a REST server, S3 and SFTP.
# Usage: e2e/remote.sh PATH-TO-UNDISASTER [podman|docker]
set -eu
und=$1
eng=${2:-podman}
restic=${RESTIC_BINARY:-restic}
dir=$(mktemp -d)
names="und-rest-$$ und-s3-$$ und-sftp-$$"
cleanup() {
	# shellcheck disable=SC2086
	$eng rm --force --volumes $names >/dev/null 2>&1 || true
	rm -rf "$dir"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

mkdir -p "$dir/data/photos" "$dir/bin"
for i in 1 2 3 4 5; do
	{ printf '\377\330\377\340'; head -c 300000 /dev/urandom; } > "$dir/data/photos/$i.jpg"
done
echo made-up-password > "$dir/pw"
echo wrong-password > "$dir/wrong"

$eng run --detach --name "und-rest-$$" --publish 127.0.0.1::8000 --env DISABLE_AUTHENTICATION=1 docker.io/restic/rest-server:0.15.0 >/dev/null
$eng run --detach --name "und-s3-$$" --publish 127.0.0.1::8333 --env AWS_ACCESS_KEY_ID=made-up-id --env AWS_SECRET_ACCESS_KEY=made-up-secret \
	docker.io/chrislusf/seaweedfs:latest mini -dir=/data >/dev/null
ssh-keygen -q -t ed25519 -N '' -f "$dir/key"
$eng run --detach --name "und-sftp-$$" --publish 127.0.0.1::22 --env KEY="$(cat "$dir/key.pub")" docker.io/library/alpine:3 sh -c '
	apk add --quiet openssh-server openssh-sftp-server && ssh-keygen -A >/dev/null && adduser -D -s /bin/sh me && passwd -u me 2>/dev/null
	mkdir -p /home/me/.ssh && echo "$KEY" > /home/me/.ssh/authorized_keys && chown -R me /home/me && exec /usr/sbin/sshd -D -e' >/dev/null
port() { $eng port "$1" "$2/tcp" | head -n 1 | sed 's/.*://'; }
rest=$(port "und-rest-$$" 8000) s3=$(port "und-s3-$$" 8333) sftp=$(port "und-sftp-$$" 22)

# restic starts "ssh", which reads the caller's own settings; this one keeps to the test's.
cat > "$dir/bin/ssh" <<END
#!/bin/sh
exec $(command -v ssh) -F /dev/null -p $sftp -i $dir/key -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR "\$@"
END
chmod +x "$dir/bin/ssh"
PATH="$dir/bin:$PATH"
printf 'AWS_ACCESS_KEY_ID=made-up-id\nAWS_SECRET_ACCESS_KEY=made-up-secret\n' > "$dir/s3.env"
printf 'AWS_ACCESS_KEY_ID=made-up-id\nAWS_SECRET_ACCESS_KEY=not-the-secret\n' > "$dir/bad.env"
repo_rest=rest:http://127.0.0.1:$rest/r
repo_s3=s3:http://127.0.0.1:$s3/bucket/r
repo_sftp=sftp:me@127.0.0.1:/home/me/r

tool() { # repository, arguments
	repo=$1
	shift
	AWS_ACCESS_KEY_ID=made-up-id AWS_SECRET_ACCESS_KEY=made-up-secret timeout 60 "$restic" --quiet --no-cache --password-file "$dir/pw" --repo "$repo" "$@"
}
failed=0
{
	echo "state_dir: $dir/state"
	echo "drills:"
	for kind in rest s3 sftp; do
		eval "repo=\$repo_$kind"
		ready=
		for _ in $(seq 60); do
			if tool "$repo" init >/dev/null 2>"$dir/err"; then ready=1 && break; fi
			sleep 1
		done
		[ -n "$ready" ] || { echo "$kind: no repository" >&2; cat "$dir/err" >&2; exit 1; }
		(cd "$dir/data" && tool "$repo" backup photos)
		env=
		[ $kind = s3 ] && env=", env_file: $dir/s3.env"
		echo "  - {name: $kind, max_age: 1d, timeout: 60s, source: {type: restic, repo: '$repo', password_file: $dir/pw$env}, recipe: files, vars: {min_files: '5'}}"
		echo "  - {name: $kind-sample, max_age: 1d, timeout: 60s, sample: 1m, source: {type: restic, repo: '$repo', password_file: $dir/pw$env}, recipe: files, vars: {min_files: '5'}}"
		echo "  - {name: $kind-wrong, max_age: 1d, timeout: 60s, source: {type: restic, repo: '$repo', password_file: $dir/wrong$env}, recipe: files}"
	done
	echo "  - {name: s3-refused, max_age: 1d, timeout: 60s, source: {type: restic, repo: '$repo_s3', password_file: $dir/pw, env_file: $dir/bad.env}, recipe: files}"
} > "$dir/undisaster.yaml"

expect() { # drill, status, words
	began=$(date +%s)
	"$und" run -c "$dir/undisaster.yaml" "$1" >"$dir/out" 2>&1 || true
	line=$(grep -m1 "$1 " "$dir/out" || true)
	echo "$1 ($(($(date +%s) - began)) s): $line"
	case $line in
	"$2"*"$3"*) ;;
	*) echo "  want $2 with: $3" && cat "$dir/out" && failed=1 ;;
	esac
}
for kind in rest s3 sftp; do
	expect $kind PASS "came back"
	expect $kind-sample PASS "sample"
	expect $kind-wrong ERROR "password"
done
expect s3-refused ERROR "restic said"
grep -q not-the-secret "$dir/out" && echo "the secret was printed" && failed=1

# A bad disk on the server: the middle of every pack is overwritten.
for c in rest sftp; do
	$eng exec "und-$c-$$" sh -c 'find / -path "*/r/data/*" -type f 2>/dev/null | while read -r f; do chmod u+w "$f"; printf scrambled | dd of="$f" bs=1 seek=100000 conv=notrunc 2>/dev/null; done'
	expect $c FAIL "damaged"
done
$eng stop --time 1 "und-rest-$$" "und-sftp-$$" "und-s3-$$" >/dev/null
for kind in rest s3; do expect $kind ERROR "refused"; done
expect sftp ERROR "could not be tested"
[ -z "$(ls "$dir/state/work")" ] || { echo "left behind" && failed=1; }
exit $failed
