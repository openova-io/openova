#!/usr/bin/env bash
# bp-chargeback — no secret material may ever be rendered (Inviolable #4,
# spec §7.4 "no secret in logs or API responses" extended to the chart).
#
#   - no Secret object renders at all, and DATABASE_URL is the Cluster's
#     address with no credential: the engine logs in as users that OpenBao
#     issues (SEC-300);
#   - the master key has NO values seam for a literal (SEC-257): it is a
#     mounted value of the secret store, seeded by NAME from the Secret the
#     former key Job wrote; the chart renders no object that holds it;
#   - the SMTP seam is a Secret NAME (envFrom optional), never SMTP_PASS;
#   - values.yaml carries no key/password/token literal.
#
# Usage: tests/no-secret-material.sh [chart_dir]

set -euo pipefail

chart_dir="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
helm="${HELM_BIN:-helm}"
fail() { echo "FAIL: $*" >&2; exit 1; }

# This chart declares the docrender sub-chart (#6867) and the secrets-lib
# library (SEC-257) as file:// dependencies, so `helm template` fails with
# "missing in charts/ directory" until they are resolved.
# blueprint-release.yaml and chart-tests-pr.yaml both run `helm dependency
# build` before these suites; a fresh clone has not, so resolve them here
# rather than fail with a message about a directory nobody deleted. The
# file:// URLs resolve from the LOCAL committed bytes, no network.
if ! ls "$chart_dir"/charts/docrender-*.tgz "$chart_dir"/charts/secrets-lib-*.tgz >/dev/null 2>&1; then
  "$helm" dependency build "$chart_dir" >/dev/null 2>&1 || {
    echo "FAIL: could not resolve the dependencies of $chart_dir (docrender, secrets-lib)" >&2; exit 1; }
fi

out="$("$helm" template chargeback "$chart_dir" --namespace chargeback \
  --api-versions cilium.io/v2 --api-versions postgresql.cnpg.io/v1 \
  --set sovereignFqdn=hw305.omani.works --set smtp.existingSecret=chargeback-smtp 2>/dev/null)"

# SEC-300: no Secret object, and the database address carries no credential.
grep -q -x 'kind: Secret' <<<"$out" && fail "a Secret object rendered: no Secret may hold a password the engine uses (SEC-300)"
grep -q -x -F '              value: "postgres://chargeback-pg-rw.chargeback.svc.cluster.local:5432/chargeback?sslmode=require"' <<<"$out" \
  || fail "DATABASE_URL is not the address of the Cluster chargeback-pg without a credential"
# No populated-looking DSN or key anywhere in the render.
grep -Eq 'postgres://[^"$]*:[^"$@]+@' <<<"$out" && fail "a DSN with an inline password rendered"
grep -Eq 'APP_ENCRYPTION_KEY:\s*"?[A-Za-z0-9+/=]{16,}' <<<"$out" && fail "an APP_ENCRYPTION_KEY literal rendered"
grep -Eq 'SMTP_PASS' <<<"$out" && fail "SMTP_PASS rendered — the SMTP seam is a Secret name only"
grep -q 'name: chargeback-smtp' <<<"$out" || fail "smtp.existingSecret not wired as envFrom"
grep -q 'optional: true' <<<"$out" || fail "smtp envFrom is not optional"

# values.yaml carries no secret literal.
grep -Eiq '^\s*(password|secretKey|secret_key|token|apiKey|api_key)\s*:\s*\S+' "$chart_dir/values.yaml" \
  && fail "values.yaml carries a secret-shaped literal"

# The master key's one seam is the NAME of the Secret it is seeded from
# (SEC-257): no object of the render is named after that Secret (the key Job,
# its RBAC or the Secret itself), and the SecretProviderClass never syncs the
# mounted value into a Secret object.
grep -q -x -F '    chargeback/sa/chargeback/app-encryption-key/e1 43 0 seed:chargeback-app-key/APP_ENCRYPTION_KEY self' <<<"$out" \
  || fail "the birth Job does not seed the master key by name from Secret chargeback-app-key, key APP_ENCRYPTION_KEY"
grep -q -x -F '  name: chargeback-app-key' <<<"$out" && fail "an object named chargeback-app-key rendered: the key's Secret is only read, never written by the chart"
grep -q -x -F 'kind: SecretProviderClass' <<<"$out" || fail "no SecretProviderClass rendered: the master key is not mounted"
grep -q 'secretObjects' <<<"$out" && fail "the SecretProviderClass syncs the master key into a Secret object"

echo "PASS: bp-chargeback renders no secret material"
