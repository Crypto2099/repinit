#!/usr/bin/env bash
# One-time setup for signing and notarizing the macOS release files from
# Linux. It installs rcodesign into ~/.local/bin, then creates a private
# signing key and a certificate signing request (CSR) to upload to Apple,
# in a folder outside the repository. It never overwrites an existing key.
#
# Usage: bash scripts/mac-signing-setup.sh
# The folder defaults to ~/.config/repinit/signing; set REPINIT_SIGNING_DIR
# to use another.
set -euo pipefail

RCODESIGN_VERSION=0.29.0
RCODESIGN_SHA256=dbe85cedd8ee4217b64e9a0e4c2aef92ab8bcaaa41f20bde99781ff02e600002
dir=${REPINIT_SIGNING_DIR:-$HOME/.config/repinit/signing}
bin=$HOME/.local/bin

if "$bin/rcodesign" --version 2>/dev/null | grep -qF "$RCODESIGN_VERSION"; then
	echo "rcodesign $RCODESIGN_VERSION is already installed"
else
	name=apple-codesign-$RCODESIGN_VERSION-x86_64-unknown-linux-musl
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	echo "downloading rcodesign $RCODESIGN_VERSION"
	curl -fsSL -o "$tmp/$name.tar.gz" \
		"https://github.com/indygreg/apple-platform-rs/releases/download/apple-codesign%2F$RCODESIGN_VERSION/$name.tar.gz"
	echo "$RCODESIGN_SHA256  $tmp/$name.tar.gz" | sha256sum -c -
	tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
	mkdir -p "$bin"
	install -m 0755 "$tmp/$name/rcodesign" "$bin/rcodesign"
fi
"$bin/rcodesign" --version

umask 077
mkdir -p "$dir"
chmod 700 "$dir"
key=$dir/developer-id.key
csr=$dir/developer-id.csr
if [ -e "$key" ]; then
	echo "a signing key already exists at $key; keeping it"
else
	openssl genrsa -out "$key" 2048
	echo "created the signing key $key"
fi
if [ ! -e "$csr" ]; then
	openssl req -new -key "$key" -subj "/CN=repinit Developer ID" -out "$csr"
	echo "created the certificate request $csr"
fi
ls -l "$dir"

cat <<EOF

Next, on Apple's sites:

1. https://developer.apple.com/account/resources/certificates/add
   Choose "Developer ID Application", upload $csr,
   and save the certificate Apple gives you in $dir
   under the name Apple uses, developerID_application.cer

2. App Store Connect, Users and Access, Integrations, App Store Connect API
   (https://appstoreconnect.apple.com/access/integrations/api).
   Generate a Team key with Developer access. Download the .p8 file into
   $dir (Apple lets you download it only once), and
   note the Issuer ID and the Key ID shown on that page.

3. Combine the API key into the one file the release script reads:
   (umask 077; $bin/rcodesign encode-app-store-connect-api-key \\
     --output-path $dir/app-store-connect-api-key.json \\
     ISSUER_ID KEY_ID $dir/AuthKey_KEY_ID.p8)

If notarization later fails with "A required agreement is missing or has
expired", sign in at https://developer.apple.com/account as the account
holder and accept the agreement it shows.
EOF
