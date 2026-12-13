#!/bin/bash
# ACC-221 lab: fetch the OpenBao LDAP secrets plugin (openbao/openbao-plugins release
# secrets-ldap-v0.1.1, linux amd64) into the run folder and check it against the pinned
# digest. OpenBao 2.7.2 has no built-in LDAP secrets engine (its built-in secret catalog is
# kubernetes kv pki rabbitmq ssh totp transit), so the engine is an external plugin.
set -euo pipefail
D=$(cd "$(dirname "$0")" && pwd)
source "$D/lab.env"
TAG=secrets-ldap-v0.1.1
TGZ=openbao-plugin-secrets-ldap_linux_amd64_v1.tar.gz
SUM=d8f5cdf5dd3b5ed72c342473335717dc705fa1c9801b9dcfe4e2cdeece7121f0
DL="$R/plugin-dl"
mkdir -p "$DL" "$R/plugins"
curl -fsSL -o "$DL/$TGZ" "https://github.com/openbao/openbao-plugins/releases/download/$TAG/$TGZ"
curl -fsSL -o "$DL/checksums.txt" "https://github.com/openbao/openbao-plugins/releases/download/$TAG/checksums-secrets-ldap.txt"
echo "$SUM  $DL/$TGZ" | sha256sum -c -
grep -q "^$SUM  $TGZ\$" "$DL/checksums.txt" && echo "checksum file lists the same digest"
tar -tzf "$DL/$TGZ"
tar -xzf "$DL/$TGZ" -C "$R/plugins" openbao-plugin-secrets-ldap_linux_amd64_v1
chmod 755 "$R/plugins/openbao-plugin-secrets-ldap_linux_amd64_v1"
# The digest the driver registers in the plugin catalog (constant pluginSHA in main.go).
echo "4b24d4deec624d76bd8f950dfaf6f59822de14cfb9bd344e2e7c4c492cc77789  $R/plugins/openbao-plugin-secrets-ldap_linux_amd64_v1" | sha256sum -c -
rm -rf "$DL"
ls -l "$R/plugins"
