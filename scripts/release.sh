#!/usr/bin/env bash
# Builds the downloadable release files for one version into dist/VERSION/:
# a static binary for each supported system, packaged for download, with
# the license texts and a SHA256SUMS.txt file. The full output is also
# written to dist/release-VERSION.log.
#
# Usage, from anywhere in the repository:
#   scripts/release.sh 0.1.1
#
# HEAD must be tagged vVERSION and the working tree must be clean, so the
# files match a commit anyone can check out. ALLOW_UNTAGGED=1 skips the tag
# check for a trial build. Set GO to use a particular go binary.
#
# The Mac binaries are signed with a Developer ID certificate, and the Mac
# zips are then notarized by Apple through scripts/notarize.sh, using
# rcodesign and the files that scripts/mac-signing-setup.sh describes, in
# REPINIT_SIGNING_DIR
# (default ~/.config/repinit/signing). MAC_UNSIGNED=1 builds them unsigned
# instead. The Windows binary is signed through Microsoft Artifact Signing by
# scripts/sign-windows.sh; WINDOWS_UNSIGNED=1 skips that. Signing adds a
# timestamp, so the Mac and Windows files differ from one build to the
# next; the Linux files are reproducible.
set -euo pipefail

version=${1:?usage: scripts/release.sh VERSION (for example 0.1.1)}
version=${version#v}

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
mkdir -p dist
log="dist/release-$version.log"
exec > >(tee "$log") 2>&1

GO=${GO:-$(command -v go || echo "$HOME/.local/go/bin/go")}
PY=${PY:-/usr/bin/python3}
RCODESIGN=${RCODESIGN:-$(command -v rcodesign || echo "$HOME/.local/bin/rcodesign")}
helper="$root/scripts/release_helper.py"
signing=${REPINIT_SIGNING_DIR:-$HOME/.config/repinit/signing}
mac_key=$signing/developer-id.key
mac_cert=$signing/developerID_application.cer
notary_key=$signing/app-store-connect-api-key.json
mac_id=com.github.crypto2099.repinit
sign_mac=1
[ "${MAC_UNSIGNED:-}" = 1 ] && sign_mac=0
sign_win=1
[ "${WINDOWS_UNSIGNED:-}" = 1 ] && sign_win=0

if [ -n "$(git status --porcelain)" ]; then
	echo "error: the working tree has uncommitted changes; commit them first" >&2
	exit 1
fi
if [ "$(git describe --exact-match --tags HEAD 2>/dev/null || true)" != "v$version" ] && [ "${ALLOW_UNTAGGED:-}" != 1 ]; then
	echo "error: HEAD is not tagged v$version" >&2
	exit 1
fi

if [ $sign_mac = 1 ]; then
	for f in "$RCODESIGN" "$mac_key" "$mac_cert" "$notary_key"; do
		if [ ! -r "$f" ]; then
			echo "error: $f is missing; see scripts/mac-signing-setup.sh, or set MAC_UNSIGNED=1" >&2
			exit 1
		fi
	done
	# rcodesign exits 0 even when Apple refuses the key, so read the reply.
	# Checking now stops the run before anything is built.
	echo "checking the notarization key with Apple"
	reply=$("$RCODESIGN" notary-list --api-key-file "$notary_key" 2>&1)
	if grep -q '"errors"' <<<"$reply"; then
		echo "$reply" | grep -E '"(status|title|detail)"' >&2 || true
		echo "error: Apple's notary service refused the API key" >&2
		exit 1
	fi
else
	echo "warning: MAC_UNSIGNED=1, so the Mac files are not signed or notarized"
fi

if [ $sign_win = 1 ]; then
	# sign-windows.sh checks everything again; this stops the run before
	# anything is built.
	for f in "${JSIGN_JAR:-$HOME/.local/share/jsign/jsign-7.6.jar}" "$signing/azure-signing.env"; do
		if [ ! -r "$f" ]; then
			echo "error: $f is missing; see scripts/windows-signing-setup.sh, or set WINDOWS_UNSIGNED=1" >&2
			exit 1
		fi
	done
	if ! az account get-access-token --resource https://codesigning.azure.net --query expiresOn -o tsv >/dev/null 2>&1; then
		echo "error: no Azure sign-in; run: az login --use-device-code (or set WINDOWS_UNSIGNED=1)" >&2
		exit 1
	fi
else
	echo "warning: WINDOWS_UNSIGNED=1, so the Windows file is not signed"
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

if [ $sign_mac = 1 ]; then
	for arch in arm64 amd64; do
		echo "signing darwin/$arch"
		"$RCODESIGN" sign --for-notarization --code-signature-flags runtime \
			--binary-identifier "$mac_id" \
			--pem-file "$mac_key" --certificate-der-file "$mac_cert" \
			"$work/darwin-$arch/repinit"
	done
fi
if [ $sign_win = 1 ]; then
	bash "$root/scripts/sign-windows.sh" "$version"
fi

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
# Apple silicon refuses to run arm64 code without a signature; even an
# unsigned build carries the ad-hoc one Go's linker adds.
"$PY" -I "$helper" has-signature "$work/darwin-arm64/repinit"
if [ $sign_mac = 1 ]; then
	for arch in arm64 amd64; do
		info=$("$RCODESIGN" print-signature-info "$work/darwin-$arch/repinit" 2>&1)
		if ! grep -q 'CodeSignatureFlags(RUNTIME)' <<<"$info" || ! grep -q 'Developer ID Application' <<<"$info"; then
			echo "error: darwin/$arch is not signed with Developer ID and the hardened runtime" >&2
			exit 1
		fi
		echo "  darwin/$arch: signed with Developer ID, hardened runtime"
	done
fi
native=$("$GO" env GOHOSTOS)-$("$GO" env GOHOSTARCH)
if [ -x "$work/$native/repinit" ]; then
	got=$("$work/$native/repinit" -version)
	if [ "$got" != "$version" ]; then
		echo "error: $native binary reports version $got" >&2
		exit 1
	fi
	echo "  $native binary reports version $got"
fi

# notarize.sh submits the Mac zips, waits for Apple, and writes the
# checksums once both are accepted. If Apple is slow it can be stopped and
# run again later without rebuilding.
if [ $sign_mac = 1 ]; then
	echo "built and signed; notarizing next"
	exec bash "$root/scripts/notarize.sh" "$version"
fi

(cd "$out" && sha256sum -- * >SHA256SUMS.txt)
echo
echo "release files in $out:"
ls -l "$out"
echo
cat "$out/SHA256SUMS.txt"
echo
echo "done: repinit $version"
