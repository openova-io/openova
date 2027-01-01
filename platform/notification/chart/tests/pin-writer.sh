#!/usr/bin/env bash
# The writer of this chart's image pin (FND-612): the job pin-notification of
# .github/workflows/services-build.yaml, in the same run as the build.
#
#   W1  The job runs after the job build, on main only, and names this chart's
#       image and this chart's values file, also for the deploy commit.
#   W2  Its step "digest" asks the registry for the image of the built commit
#       and hands on that digest; it fails when the image is not there.
#   W3  Its step "write", run on a copy of the values file, sets image.digest,
#       changes no other line, and writes nothing for a digest already pinned.
#   W4  One automatic writer: build-bp-notification.yaml starts by hand only.
#   W5  Each of W1, W3 and W4 can fail.
#
# The steps run as the workflow holds them, with a stand-in for docker.
# Run: bash platform/notification/chart/tests/pin-writer.sh [chart dir]. CI
# runs it under yq v4.44.3: no expression here starts with a literal.
set -euo pipefail
export LC_ALL=C

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
BUILD="$REPO/.github/workflows/services-build.yaml"
BY_HAND="$REPO/.github/workflows/build-bp-notification.yaml"
VALUES_PATH="${CHART_DIR#"$REPO"/}/values.yaml"
JOB='.jobs["pin-notification"]'
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

die() { echo "FAIL: $1" >&2; exit 1; }
want() { [ "$2" = "$3" ] || { echo "$1 is '$2', want '$3'"; return 1; }; }

w1() { # <services-build.yaml>
  want "the job's needs" "$(yq "$JOB.needs" "$1")" build || return 1
  want "the job's condition" "$(yq "$JOB.if" "$1")" "github.ref == 'refs/heads/main'" || return 1
  want "the job's IMAGE" "$(yq "$JOB.env.IMAGE" "$1")" "$(yq '.image.repository' "$CHART_DIR/values.yaml")" || return 1
  want "the job's VALUES" "$(yq "$JOB.env.VALUES" "$1")" "$VALUES_PATH" || return 1
  want "the paths of the deploy commit" "$(yq "$JOB.steps[] | select(.uses == \"./.github/actions/deploy-bump\") | .with.paths" "$1")" "$VALUES_PATH" || return 1
  want "the condition of the deploy commit" "$(yq "$JOB.steps[] | select(.uses == \"./.github/actions/deploy-bump\") | .if" "$1")" "steps.write.outputs.changed == 'true'"
}

step() { # <services-build.yaml> <step id> -> the file with the step's script
  yq "$JOB.steps[] | select(.id == \"$2\") | .run" "$1" | sed 's/\${{ github\.actor }}/example/g' > "$TMP/$2.sh"
  [ -s "$TMP/$2.sh" ] || return 1
  echo "$TMP/$2.sh"
}

NEW="sha256:$(printf 'ab%.0s' {1..32})"
COMMIT=0123456789abcdef0123456789abcdef01234567
IMAGE="$(yq '.image.repository' "$CHART_DIR/values.yaml")"

# The stand-in for docker: one image is on the registry.
mkdir -p "$TMP/bin"
cat > "$TMP/bin/docker" <<'EOF'
#!/usr/bin/env bash
if [ "$1" = login ]; then cat > /dev/null; exit 0; fi
if [ "$*" = "buildx imagetools inspect $ON_REGISTRY --format {{json .Manifest}}" ]; then
  printf '{"digest":"%s"}\n' "$ITS_DIGEST"; exit 0
fi
echo "not found: $*" >&2; exit 1
EOF
chmod +x "$TMP/bin/docker"

digest_step() { # <the image on the registry> -> the step's outputs
  : > "$TMP/out"
  env PATH="$TMP/bin:$PATH" ON_REGISTRY="$1" ITS_DIGEST="$NEW" GH_TOKEN=example IMAGE="$IMAGE" \
    GITHUB_SHA="$COMMIT" GITHUB_OUTPUT="$TMP/out" bash "$(step "$BUILD" digest)" > "$TMP/log" 2>&1
}

w3() { # <services-build.yaml>
  local tree="$TMP/tree" script
  script="$(step "$1" write)" || { echo "the job has no step write"; return 1; }
  rm -rf "$tree"
  mkdir -p "$tree/$(dirname "$VALUES_PATH")"
  cp "$CHART_DIR/values.yaml" "$tree/$VALUES_PATH"
  git -C "$tree" init -q
  git -C "$tree" add "$VALUES_PATH"
  : > "$TMP/out"
  (cd "$tree" && env VALUES="$VALUES_PATH" DIGEST="$NEW" GITHUB_OUTPUT="$TMP/out" bash "$script") > "$TMP/log" 2>&1 \
    || { echo "the step write fails: $(tail -n 1 "$TMP/log")"; return 1; }
  want "the step's output" "$(cat "$TMP/out")" "changed=true" || return 1
  want "image.digest after the write" "$(yq '.image.digest' "$tree/$VALUES_PATH")" "$NEW" || return 1
  want "the lines the write adds and removes" "$(git -C "$tree" diff --numstat | cut -f1,2 | tr '\t' ' ')" "1 1" || return 1
  git -C "$tree" add "$VALUES_PATH"
  : > "$TMP/out"
  (cd "$tree" && env VALUES="$VALUES_PATH" DIGEST="$NEW" GITHUB_OUTPUT="$TMP/out" bash "$script") > "$TMP/log" 2>&1 \
    || { echo "the step write fails on a digest already pinned"; return 1; }
  want "the step's output for a digest already pinned" "$(cat "$TMP/out")" "changed=false" || return 1
  want "the change for a digest already pinned" "$(git -C "$tree" diff --numstat)" ""
}

w4() { # <build-bp-notification.yaml>
  want "the events of build-bp-notification.yaml" "$(yq '.on | keys | join(" ")' "$1")" workflow_dispatch
}

out="$(w1 "$BUILD")" || die "W1: $out"
echo "ok    W1 the job pin-notification pins this chart's image after the build of main"

digest_step "$IMAGE:${COMMIT:0:7}" || die "W2: the step digest fails: $(tail -n 1 "$TMP/log")"
out="$(want "the step's outputs" "$(tr '\n' ' ' < "$TMP/out")" "digest=$NEW tag=${COMMIT:0:7} ")" || die "W2: $out"
if digest_step "$IMAGE:other"; then die "W2: the step digest passes without the image of the commit"; fi
grep -F "is not on the registry although the build" "$TMP/log" > /dev/null || die "W2: another message: $(tail -n 1 "$TMP/log")"
echo "ok    W2 the digest is the one of the built commit; a missing image fails the job"

out="$(w3 "$BUILD")" || die "W3: $out"
echo "ok    W3 the write changes image.digest and nothing else, and nothing the second time"

out="$(w4 "$BY_HAND")" || die "W4: $out"
echo "ok    W4 build-bp-notification.yaml starts by hand only"

refused() { # <what> <check> <file> <sed expression>
  sed -E "$4" "$3" > "$TMP/mutant.yaml"
  if cmp -s "$3" "$TMP/mutant.yaml"; then die "W5: '$4' changes nothing"; fi
  if out="$("$2" "$TMP/mutant.yaml")"; then die "W5: $1 passes $2"; fi
  echo "ok    W5 $1 is refused: $out"
}
refused "no pin job" w1 "$BUILD" 's/^  pin-notification:$/  other:/'
refused "a job that does not wait for the build" w1 "$BUILD" '/^  pin-notification:$/,/^    if:/ s/needs: build/needs: []/'
refused "a job that pins from any branch" w1 "$BUILD" "/^  pin-notification:\$/,/^    env:/ s/^    if: .*/    if: always()/"
refused "the values file of another chart" w1 "$BUILD" 's|^( +VALUES:) .*|\1 example/values.yaml|'
refused "a write that finds no line" w3 "$BUILD" 's|/\^image:/,|/^picture:/,|'
refused "a second automatic writer" w4 "$BY_HAND" 's/^  workflow_dispatch:$/  workflow_run:\n    workflows: [example]\n  workflow_dispatch:/'

echo "pin-writer.sh: all checks passed"
