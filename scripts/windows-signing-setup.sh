#!/usr/bin/env bash
# One-time setup for signing the Windows release file from Linux with
# Microsoft Artifact Signing. It installs jsign (a Java tool) into
# ~/.local/share/jsign, checked against a pinned SHA-256, and the Azure CLI
# from Microsoft's apt repository, which asks for your sudo password.
#
# Usage: bash scripts/windows-signing-setup.sh
set -euo pipefail

JSIGN_VERSION=7.6
JSIGN_SHA256=6cf58aa080e7ff82656f320cff8d4a3bff30408df8766806dcba3740dd839fa5
jar=$HOME/.local/share/jsign/jsign-$JSIGN_VERSION.jar

if [ -r "$jar" ] && echo "$JSIGN_SHA256  $jar" | sha256sum -c --status -; then
	echo "jsign $JSIGN_VERSION is already installed"
else
	echo "downloading jsign $JSIGN_VERSION"
	tmp=$(mktemp)
	trap 'rm -f "$tmp"' EXIT
	curl -fsSL -o "$tmp" "https://github.com/ebourg/jsign/releases/download/$JSIGN_VERSION/jsign-$JSIGN_VERSION.jar"
	echo "$JSIGN_SHA256  $tmp" | sha256sum -c -
	mkdir -p "$(dirname "$jar")"
	install -m 0644 "$tmp" "$jar"
	echo "installed $jar"
fi

if command -v az >/dev/null; then
	echo "the Azure CLI is already installed"
else
	echo "installing the Azure CLI from packages.microsoft.com (needs sudo)"
	sudo apt-get update
	sudo apt-get install -y apt-transport-https ca-certificates curl gnupg lsb-release
	sudo mkdir -p /etc/apt/keyrings
	curl -sLS https://packages.microsoft.com/keys/microsoft.asc |
		gpg --dearmor | sudo tee /etc/apt/keyrings/microsoft.gpg >/dev/null
	sudo chmod go+r /etc/apt/keyrings/microsoft.gpg
	printf 'Types: deb\nURIs: https://packages.microsoft.com/repos/azure-cli/\nSuites: %s\nComponents: main\nArchitectures: %s\nSigned-by: /etc/apt/keyrings/microsoft.gpg\n' \
		"$(lsb_release -cs)" "$(dpkg --print-architecture)" |
		sudo tee /etc/apt/sources.list.d/azure-cli.sources >/dev/null
	sudo apt-get update
	sudo apt-get install -y azure-cli
fi
az version --query '"azure-cli"' -o tsv

cat <<'EOF'

Next, sign in to Azure with the account that holds the Artifact Signing
resource. It prints a code to enter at https://microsoft.com/devicelogin:

    az login --use-device-code
EOF
