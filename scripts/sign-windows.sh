#!/usr/bin/env bash
# Signs the Windows binary that scripts/release.sh built in
# dist/build-VERSION/ through Microsoft Artifact Signing, with jsign and a
# timestamp from Microsoft, then checks the signature. release.sh runs it
# after building; it can also be run on its own for a build that already
# exists, in which case it replaces dist/VERSION/repinit-VERSION-windows.exe
# with the signed file and removes the now-stale SHA256SUMS.txt (run
# scripts/notarize.sh VERSION afterwards to write it again).
#
# Needs: java, jsign (scripts/windows-signing-setup.sh), the Azure CLI
# signed in with `az login --use-device-code`, and azure-signing.env in
# REPINIT_SIGNING_DIR (default ~/.config/repinit/signing) setting
# AZURE_SIGNING_ENDPOINT, AZURE_SIGNING_ACCOUNT and AZURE_SIGNING_PROFILE.
#
# Usage: scripts/sign-windows.sh 0.1.1
set -euo pipefail

version=${1:?usage: scripts/sign-windows.sh VERSION (for example 0.1.1)}
version=${version#v}

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
work="dist/build-$version"
exe="$work/windows-amd64/repinit.exe"
download="dist/$version/repinit-$version-windows.exe"
[ -e "$exe" ] || {
	echo "error: $exe is missing; run scripts/release.sh $version first" >&2
	exit 1
}

JAVA=${JAVA:-java}
JSIGN_JAR=${JSIGN_JAR:-$HOME/.local/share/jsign/jsign-7.6.jar}
PY=${PY:-/usr/bin/python3}
signing=${REPINIT_SIGNING_DIR:-$HOME/.config/repinit/signing}
settings=$signing/azure-signing.env

for f in "$JSIGN_JAR" "$settings"; do
	if [ ! -r "$f" ]; then
		echo "error: $f is missing; see scripts/windows-signing-setup.sh" >&2
		exit 1
	fi
done
for cmd in "$JAVA" az openssl; do
	command -v "$cmd" >/dev/null || {
		echo "error: $cmd is not installed; see scripts/windows-signing-setup.sh" >&2
		exit 1
	}
done
# shellcheck source=/dev/null
. "$settings"
: "${AZURE_SIGNING_ENDPOINT:?missing from $settings}" "${AZURE_SIGNING_ACCOUNT:?missing from $settings}" "${AZURE_SIGNING_PROFILE:?missing from $settings}"

# The token lasts about an hour and is handed to jsign through the
# environment, so it never appears on a command line or in the log.
if ! REPINIT_AZURE_TOKEN=$(az account get-access-token --resource https://codesigning.azure.net --query accessToken -o tsv 2>/dev/null); then
	echo "error: no Azure sign-in; run: az login --use-device-code" >&2
	exit 1
fi
export REPINIT_AZURE_TOKEN

echo "signing windows/amd64 with Artifact Signing ($AZURE_SIGNING_ACCOUNT/$AZURE_SIGNING_PROFILE)"
"$JAVA" -jar "$JSIGN_JAR" --storetype TRUSTEDSIGNING \
	--keystore "$AZURE_SIGNING_ENDPOINT" --storepass env:REPINIT_AZURE_TOKEN \
	--alias "$AZURE_SIGNING_ACCOUNT/$AZURE_SIGNING_PROFILE" \
	--alg SHA-256 --tsaurl http://timestamp.acs.microsoft.com --tsmode RFC3161 \
	--name repinit --url https://github.com/crypto2099/repinit \
	--replace "$exe"
unset REPINIT_AZURE_TOKEN

# Artifact Signing certificates last a few days, so the signature stays
# valid afterwards only through the timestamp: require both.
p7="$work/windows-amd64/signature.p7"
"$PY" -I "$root/scripts/release_helper.py" authenticode "$exe" "$p7"
certs=$(openssl pkcs7 -inform DER -in "$p7" -print_certs -noout)
if ! grep -q '^issuer=.*Microsoft ID Verified' <<<"$certs"; then
	echo "error: the signature was not issued through Microsoft ID Verified code signing" >&2
	exit 1
fi
# Read the whole dump first: grep -q in a pipe would stop early and make
# openssl fail with a broken pipe under pipefail.
structure=$(openssl asn1parse -inform DER -in "$p7")
if ! grep -q '1\.3\.6\.1\.4\.1\.311\.3\.3\.1' <<<"$structure"; then
	echo "error: the signature has no RFC 3161 timestamp" >&2
	exit 1
fi
echo "  signed by: $(grep -m1 '^subject=' <<<"$certs" | sed 's/^subject=//')"
echo "  timestamped by Microsoft"

if [ -e "$download" ]; then
	cp "$exe" "$download"
	rm -f "dist/$version/SHA256SUMS.txt"
	echo "replaced $download with the signed file; run scripts/notarize.sh $version to write SHA256SUMS.txt"
fi
echo "done: windows/amd64 signed"
