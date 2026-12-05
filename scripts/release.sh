#!/usr/bin/env bash
# Builds the downloadable release files for one version into dist/VERSION/:
# a static binary for each supported system, packaged for download, with
# the license texts and a SHA256SUMS.txt file. The full output is also
# written to dist/release-VERSION.log.
#
# Usage, from anywhere in the repository:
#   scripts/release.sh 0.1.0
#
# HEAD must be tagged vVERSION and the working tree must be clean, so the
# files match a commit anyone can check out. ALLOW_UNTAGGED=1 skips the tag
# check for a trial build. Set GO to use a particular go binary.
set -euo pipefail

version=${1:?usage: scripts/release.sh VERSION (for example 0.1.0)}
version=${version#v}

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
mkdir -p dist
log="dist/release-$version.log"
exec > >(tee "$log") 2>&1

GO=${GO:-$(command -v go || echo "$HOME/.local/go/bin/go")}
PY=${PY:-/usr/bin/python3}
helper="$root/scripts/release_helper.py"

if [ -n "$(git status --porcelain)" ]; then
	echo "error: the working tree has uncommitted changes; commit them first" >&2
	exit 1
fi
if [ "$(git describe --exact-match --tags HEAD 2>/dev/null || true)" != "v$version" ] && [ "${ALLOW_UNTAGGED:-}" != 1 ]; then
	echo "error: HEAD is not tagged v$version" >&2
	exit 1
fi

commit=$(git rev-parse HEAD)
export SOURCE_DATE_EPOCH
SOURCE_DATE_EPOCH=$(git log -1 --format=%ct HEAD)
echo "repinit $version from commit $commit, built with $("$GO" version)"

out="dist/$version"
work="dist/build-$version"
rm -rf "$out" "$work"
mkdir -p "$out" "$work"

# GOOS GOARCH download-name package-format
targets=(
	"windows amd64 repinit-$version-windows.exe exe"
	"darwin arm64 repinit-$version-mac-apple-chip.zip zip"
	"darwin amd64 repinit-$version-mac-intel.zip zip"
	"linux amd64 repinit-$version-linux-x64.tar.gz tgz"
	"linux arm64 repinit-$version-linux-arm64.tar.gz tgz"
)

for t in "${targets[@]}"; do
	read -r goos goarch _ _ <<<"$t"
	exe=repinit
	[ "$goos" = windows ] && exe=repinit.exe
	echo "building $goos/$goarch"
	CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch "$GO" build -trimpath \
		-ldflags "-s -w -X main.version=$version" \
		-o "$work/$goos-$goarch/$exe" ./cmd/repinit
done

# The binaries include the Go runtime and every module listed below, so
# their license texts ship with them.
echo "collecting third-party licenses"
for t in "${targets[@]}"; do
	read -r goos goarch _ _ <<<"$t"
	GOOS=$goos GOARCH=$goarch "$GO" list -deps \
		-f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/repinit
done | sort -u >"$work/modules.txt"
third="$work/THIRD_PARTY_LICENSES.txt"
{
	echo "repinit $version includes the following software, under the licenses shown."
	echo
	echo "================================================================"
	echo "Go standard library and runtime ($("$GO" env GOVERSION))"
	echo "================================================================"
	cat "$("$GO" env GOROOT)/LICENSE"
	while read -r path ver dir; do
		files=$(find "$dir" -maxdepth 1 -type f \( -iname 'LICENSE*' -o -iname 'LICENCE*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) | sort)
		if [ -z "$files" ]; then
			echo "error: no license file found for $path $ver in $dir" >&2
			exit 1
		fi
		echo
		echo "================================================================"
		echo "$path $ver"
		echo "================================================================"
		for f in $files; do
			echo "--- $(basename "$f")"
			cat "$f"
		done
	done <"$work/modules.txt"
} >"$third"
echo "  $(wc -l <"$work/modules.txt") modules"

echo "packaging"
for t in "${targets[@]}"; do
	read -r goos goarch name format <<<"$t"
	dir="$work/$goos-$goarch"
	case $format in
	exe) cp "$dir/repinit.exe" "$out/$name" ;;
	zip | tgz)
		"$PY" -I "$helper" pack "$out/$name" "repinit-$version" \
			"repinit=$dir/repinit" "LICENSE=LICENSE" "THIRD_PARTY_LICENSES.txt=$third"
		;;
	esac
done
cp "$third" "$out/THIRD_PARTY_LICENSES.txt"

echo "checking"
# No path from the build machine may end up in a binary.
for f in "$work"/*/repinit "$work"/*/repinit.exe; do
	if grep -aqF "$HOME" "$f"; then
		echo "error: $f contains the build machine's home path" >&2
		exit 1
	fi
done
# Apple silicon refuses to run arm64 code without a signature; Go's linker
# adds an ad-hoc one, and this confirms it is there.
"$PY" -I "$helper" has-signature "$work/darwin-arm64/repinit"
native=$("$GO" env GOHOSTOS)-$("$GO" env GOHOSTARCH)
if [ -x "$work/$native/repinit" ]; then
	got=$("$work/$native/repinit" -version)
	if [ "$got" != "$version" ]; then
		echo "error: $native binary reports version $got" >&2
		exit 1
	fi
	echo "  $native binary reports version $got"
fi

(cd "$out" && sha256sum -- * >SHA256SUMS.txt)
echo
echo "release files in $out:"
ls -l "$out"
echo
cat "$out/SHA256SUMS.txt"
echo
echo "done: repinit $version"
