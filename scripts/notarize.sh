#!/usr/bin/env bash
# Notarizes the Mac zips that scripts/release.sh built in dist/VERSION/,
# then writes SHA256SUMS.txt for the release. Each zip is submitted to
# Apple once; its submission ID is kept in dist/build-VERSION/, so running
# this again waits on the same submissions instead of sending new ones.
# Apple can take hours over a new developer's first submissions: stop this
# with Ctrl-C at any time and run it again later. The output is also
# written to dist/notarize-VERSION.log.
#
# Usage: scripts/notarize.sh 0.1.1
# NOTARY_WAIT sets how many seconds to wait for each zip (default 7200).
set -euo pipefail

version=${1:?usage: scripts/notarize.sh VERSION (for example 0.1.1)}
version=${version#v}

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
out="dist/$version"
work="dist/build-$version"
[ -d "$out" ] && [ -d "$work" ] || {
	echo "error: $out or $work is missing; run scripts/release.sh $version first" >&2
	exit 1
}
exec > >(tee -a "dist/notarize-$version.log") 2>&1

RCODESIGN=${RCODESIGN:-$(command -v rcodesign || echo "$HOME/.local/bin/rcodesign")}
signing=${REPINIT_SIGNING_DIR:-$HOME/.config/repinit/signing}
notary_key=$signing/app-store-connect-api-key.json
wait_seconds=${NOTARY_WAIT:-7200}
echo "notarizing repinit $version, $(date -u '+%Y-%m-%d %H:%M UTC')"

zips=("$out"/*-mac-*.zip)
[ -e "${zips[0]}" ] || {
	echo "error: no Mac zips in $out" >&2
	exit 1
}

# Submit every zip not yet submitted, so all of them queue at Apple at once.
for z in "${zips[@]}"; do
	name=$(basename "$z")
	state="$work/notary-$name"
	sha=$(sha256sum "$z" | cut -d' ' -f1)
	if [ -e "$state.id" ]; then
		read -r id submitted_sha <"$state.id"
		if [ "$submitted_sha" != "$sha" ]; then
			echo "error: $name changed after it was submitted as $id; delete $state.id to submit it again" >&2
			exit 1
		fi
		echo "$name: already submitted as $id"
		continue
	fi
	echo "$name: submitting"
	"$RCODESIGN" notary-submit --api-key-file "$notary_key" "$z" 2>&1 | tee "$state.submit.txt"
	id=$(sed -n 's/^created submission ID: *//p' "$state.submit.txt" | tail -1)
	if [ -z "$id" ]; then
		echo "error: no submission ID in Apple's reply for $name" >&2
		exit 1
	fi
	echo "$id $sha" >"$state.id"
	echo "$name: submitted as $id"
done

for z in "${zips[@]}"; do
	name=$(basename "$z")
	state="$work/notary-$name"
	if [ -e "$state.accepted" ]; then
		echo "$name: accepted earlier"
		continue
	fi
	read -r id _ <"$state.id"
	echo "$name: waiting up to ${wait_seconds}s for Apple (submission $id); Ctrl-C is safe"
	"$RCODESIGN" notary-wait --api-key-file "$notary_key" --max-wait-seconds "$wait_seconds" "$id" 2>&1 |
		tee "$state.wait.txt" | grep -v 'poll state after' || true
	last=$(grep 'poll state after' "$state.wait.txt" | tail -1 || true)
	echo "  $last"
	case $last in
	*Accepted*)
		touch "$state.accepted"
		echo "$name: accepted by Apple"
		;;
	*InProgress*)
		echo "$name: still in progress at Apple; run this script again later to keep waiting"
		exit 2
		;;
	*)
		echo "$name: not accepted; Apple's log follows" >&2
		"$RCODESIGN" notary-log --api-key-file "$notary_key" "$id" 2>&1 || true
		exit 1
		;;
	esac
done

# Apple cannot staple a ticket to a bare binary or a zip, so macOS looks
# the notarization up online the first time the program is opened.
rm -f "$out/SHA256SUMS.txt"
(cd "$out" && sha256sum -- * >SHA256SUMS.txt)
echo
echo "all Mac zips are notarized; release files in $out:"
ls -l "$out"
echo
cat "$out/SHA256SUMS.txt"
echo
echo "done: repinit $version notarized"
