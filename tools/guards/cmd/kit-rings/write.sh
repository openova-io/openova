#!/bin/sh
# write.sh - writes products/catalyst/bootstrap/ui/src/pages/wizard/steps/componentGroups.generated.ts,
# the kit rings the installation wizard lists and the vendored component logos (SVC-230), from the
# catalogue and the charts. With --check it writes nothing and exits 1 when the file differs.
# The job "regenerate and prove no diff" of .github/workflows/check-catalog-generated-drift.yaml runs it.
set -eu
cd "$(dirname "$0")/../.."
# It also writes the display terms (CLD-212), products/catalyst/bootstrap/api/internal/jobs/displayterms.generated.go
# and products/catalyst/bootstrap/ui/src/shared/constants/displayTerms.generated.ts, from spec.displayTerms
# of every infra/providers/*/pack.yaml.
go run ./cmd/display-terms "$@"
exec go run ./cmd/kit-rings "$@"
