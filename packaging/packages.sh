#!/bin/sh
# Makes a .deb and an .rpm of each binary in dist/.
# Usage: packaging/packages.sh VERSION [NFPM]
set -eu
cd "$(dirname "$0")/.."
export VERSION="$1"
nfpm=${2:-nfpm}
SOURCE_DATE_EPOCH=$(git log -1 --format=%ct)
export SOURCE_DATE_EPOCH

umask 022
mkdir -p dist/pkg
gzip -9nc packaging/undisaster.1 > dist/pkg/undisaster.1.gz
for ARCH in amd64 arm64; do
	export ARCH
	for kind in deb rpm; do
		"$nfpm" package -f packaging/nfpm.yaml -p "$kind" -t "dist/undisaster-linux-$ARCH.$kind"
	done
done
rm -r dist/pkg
