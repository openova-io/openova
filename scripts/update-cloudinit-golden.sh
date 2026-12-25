#!/usr/bin/env bash
# update-cloudinit-golden.sh - writes the golden hashes of the shared cloud-init render (CLD-040).
#
# The render test in infra/providers/_shared/tests renders the one shared
# cloud-init template with two fixtures (hetzner and huawei), strips the comment
# lines as the provider modules do, and gives the SHA-256 of each render as an
# output (sha256_hetzner, sha256_huawei). It also gives the SHA-256 of every
# file cloud-init writes from each render, a seal key (b64) entry decoded
# (#7893), and the whole golden file as the output golden_json. Its run "golden"
# compares these outputs with the values stored in golden.auto.tfvars.json. So
# a change to the rendered cloud-init fails that run until the stored values
# are updated, and a change that only alters how the render carries a file
# (its indent in the block, say) keeps the file values.
#
# This script computes the values and writes that file. Run it when a
# change to the rendered cloud-init is intended, commit the file with the
# change, and say in the commit message why the render changed.
#
# Usage:
#   scripts/update-cloudinit-golden.sh              write golden.auto.tfvars.json
#   scripts/update-cloudinit-golden.sh --self-test  prove that the run "golden" can fail
#
# The self-test works on a copy of the render test in a temporary directory.
# It never changes a file of the checkout.
#
# Exit: 0 = the file is written, or the self-test passed.
#       1 = the render failed, or a self-test case failed.
#       2 = wrong usage, or a missing tool.
# Needs: tofu (set TOFU_BIN to use another binary). No provider, no network, no cloud account.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TESTS_REL="infra/providers/_shared/tests"
GOLDEN_NAME="golden.auto.tfvars.json"
TOFU_BIN="${TOFU_BIN:-tofu}"

command -v "$TOFU_BIN" > /dev/null 2>&1 || { echo "update-cloudinit-golden: '$TOFU_BIN' is not on the PATH" >&2; exit 2; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
# The working files of tofu and its state stay in the temporary directory.
export TF_DATA_DIR="$WORK/data"
export TF_IN_AUTOMATION=1

# golden <directory of the render test>: writes the text of the golden file
# to $WORK/golden.new, as the render module's output golden_json gives it: the
# render hash of each fixture, then the SHA-256 of every file cloud-init writes
# from it. It applies the render module (it has no resource, so nothing is
# created) with a local state file in the temporary directory, and reads the
# output.
golden() {
  local dir="$1" state="$WORK/golden.tfstate"
  rm -f "$state"
  "$TOFU_BIN" -chdir="$dir" init -input=false -no-color > "$WORK/init.log" 2>&1 || { cat "$WORK/init.log" >&2; return 1; }
  "$TOFU_BIN" -chdir="$dir" apply -auto-approve -input=false -no-color -state="$state" > "$WORK/apply.log" 2>&1 || { cat "$WORK/apply.log" >&2; return 1; }
  "$TOFU_BIN" -chdir="$dir" output -no-color -state="$state" -raw golden_json > "$WORK/golden.new" || return 1
  # Two render hashes (one per fixture) and a map of file hashes for each.
  if [ "$(grep -c -E '^  "golden_[a-z]+": "[0-9a-f]{64}",?$' "$WORK/golden.new")" -ne 2 ] \
    || [ "$(grep -c -E '^  "golden_files_[a-z]+": [{]$' "$WORK/golden.new")" -ne 2 ] \
    || ! grep -q -E '^    "/[^"]+": "[0-9a-f]{64}",?$' "$WORK/golden.new"; then
    echo "update-cloudinit-golden: the output golden_json is not two render hashes and two maps of file hashes:" >&2
    cat "$WORK/golden.new" >&2
    return 1
  fi
}

# write_golden <directory of the render test>: writes the golden file there.
# The old file is moved away first, so that a file that is not valid JSON (for
# example after a merge conflict) cannot stop the render. It is put back when
# the render fails.
write_golden() {
  local dir="$1"
  if [ -e "$dir/$GOLDEN_NAME" ]; then mv "$dir/$GOLDEN_NAME" "$WORK/golden.old"; fi
  if ! golden "$dir"; then
    if [ -e "$WORK/golden.old" ]; then mv "$WORK/golden.old" "$dir/$GOLDEN_NAME"; fi
    echo "update-cloudinit-golden: the render failed; $GOLDEN_NAME is unchanged" >&2
    return 1
  fi
  rm -f "$WORK/golden.old"
  cp "$WORK/golden.new" "$dir/$GOLDEN_NAME"
  grep -E '^  "golden_[a-z]+": "' "$dir/$GOLDEN_NAME" | tr -d ' ",' | sed 's/:/=/'
  echo "file hashes: $(grep -c -E '^    "/' "$dir/$GOLDEN_NAME")"
}

# run_test <directory>: runs the render test there; the output goes to $WORK/test.log.
run_test() {
  : > "$WORK/test.log"
  "$TOFU_BIN" -chdir="$1" init -input=false -no-color > "$WORK/init.log" 2>&1 || { cat "$WORK/init.log" >&2; return 1; }
  "$TOFU_BIN" -chdir="$1" test -no-color > "$WORK/test.log" 2>&1
}

self_test() {
  local tree="$WORK/tree" dir tpl failed=0
  dir="$tree/$TESTS_REL"
  tpl="$tree/infra/providers/_shared/cloudinit-control-plane.tftpl"

  # A fresh copy of what the render test reads: the shared template with the
  # test folder, the whole of clusters/_template, and the substitutes file of
  # every pack, which render.tf reads (CLD-131). render.tf reads the committed
  # Kustomization files, the bootstrap Secrets' manifests (SEC-153) and scans
  # every file of the kit for the keys it reads (SOV-147), so the copy takes
  # the folder whole, or the render or the scan in the copy differs from the
  # checkout's.
  fresh() {
    rm -rf "$tree"
    mkdir -p "$tree/infra/providers" "$tree/clusters"
    cp -R "$ROOT/infra/providers/_shared" "$tree/infra/providers/_shared"
    cp -R "$ROOT/clusters/_template" "$tree/clusters/_template"
    local f pack
    for f in "$ROOT"/infra/providers/*/provider-substitutes.yaml.tftpl; do
      pack="$(basename "$(dirname "$f")")"
      mkdir -p "$tree/infra/providers/$pack"
      cp "$f" "$tree/infra/providers/$pack/provider-substitutes.yaml.tftpl"
    done
    # render.tf reads the contract C5 schema for the keys that first boot
    # leaves out at their default (SOV-153).
    mkdir -p "$tree/docs/contracts"
    cp "$ROOT/docs/contracts/c5-upstream-variables.schema.json" "$tree/docs/contracts/"
  }
  # expect <pass|fail> <text the output must hold> <name of the case>
  expect() {
    local want="$1" needle="$2" name="$3" got=pass
    run_test "$dir" || got=fail
    if [ "$got" = "$want" ] && grep -q -F -- "$needle" "$WORK/test.log"; then
      echo "ok    $name"
    else
      echo "FAIL  $name: the render test ended with '$got' (wanted '$want'), or its output does not hold: $needle"
      sed 's/^/      /' "$WORK/test.log" | tail -n 30
      failed=1
    fi
  }
  # change_flux_line <line> <new line>: in the copy, the line of the Flux
  # bootstrap document /var/lib/catalyst/flux-bootstrap.yaml becomes <new
  # line>, by its line in the template (the body is six spaces deeper there).
  # It first renders the copy (the output flux_bootstrap_yaml) and asserts
  # that the rendered document and the template each hold the line exactly
  # once; else it prints a sentence naming the line and both counts, changes
  # nothing, and exits 1.
  change_flux_line() {
    local line="$1" new="$2" state="$WORK/flux.tfstate" in_doc in_tpl
    rm -f "$state"
    if ! "$TOFU_BIN" -chdir="$dir" init -input=false -no-color > "$WORK/init.log" 2>&1 \
      || ! "$TOFU_BIN" -chdir="$dir" apply -auto-approve -input=false -no-color -state="$state" > "$WORK/apply.log" 2>&1 \
      || ! "$TOFU_BIN" -chdir="$dir" output -no-color -state="$state" -raw flux_bootstrap_yaml > "$WORK/flux.yaml"; then
      echo "the copy did not render, so the line '$line' of the Flux bootstrap document cannot be checked"
      return 1
    fi
    in_doc=$(grep -c -x -F -- "$line" "$WORK/flux.yaml" || true)
    in_tpl=$(grep -c -x -F -- "      $line" "$tpl" || true)
    if [ "$in_doc" != 1 ] || [ "$in_tpl" != 1 ]; then
      echo "the line '$line' is in the rendered flux-bootstrap.yaml $in_doc times and in the template $in_tpl times, not once each: changing it would change no line or more than one"
      return 1
    fi
    L="      $line" N="      $new" awk '$0 == ENVIRON["L"] { print ENVIRON["N"]; next } { print }' "$tpl" > "$tpl.new" && mv "$tpl.new" "$tpl"
  }
  # guard_refuses <line> <count the sentence names> <name of the case>: the
  # template must be as it was before the call.
  guard_refuses() {
    local out
    cp "$tpl" "$WORK/tpl.before"
    if out=$(change_flux_line "$1" '  golden self-test') ; then
      echo "FAIL  $3: the line '$1' was changed"
      failed=1
    elif [[ "$out" == *"'$1' is in the rendered flux-bootstrap.yaml $2"* ]] && cmp -s "$tpl" "$WORK/tpl.before"; then
      echo "ok    $3"
    else
      echo "FAIL  $3: the sentence does not name the line '$1' $2, or the template changed: $out"
      failed=1
    fi
  }

  fresh
  expect pass 'run "golden"... pass' "the committed golden file matches the render"

  # SOV-147: a copy without the kit fails the scan's own assertion, never
  # passes as a kit that reads no copy.
  fresh
  rm -rf "$tree/clusters/_template/bootstrap-kit"
  expect fail 'SOV-147: the scan found no file of the kit' "a copy without the kit fails the scan of the kit"

  fresh
  sed -i '1a # golden self-test: a comment line' "$tpl"
  expect pass 'run "golden"... pass' "a new comment line in the template changes no hash"

  # The operative line goes at the end of the shell form (after its last
  # runcmd line, the line before the fork to the image tail), the form the
  # golden fixtures render: appended after the last "%{ endif ~}" it would
  # land in the image form too, whose own run (image_form) refuses any key
  # but write_files and runcmd.
  fresh
  sed -i '/^  - \${fail_mark_cmd}cloud-init-complete||true$/a golden_self_test: "an operative line"' "$tpl"
  expect fail 'the hetzner fixture renders to SHA-256' "a new operative line in the template fails the hetzner hash"
  expect fail 'the huawei fixture renders to SHA-256' "a new operative line in the template fails the huawei hash"

  fresh
  sed -i 's/"golden_hetzner": "[0-9a-f]*"/"golden_hetzner": "0000000000000000000000000000000000000000000000000000000000000000"/' "$dir/$GOLDEN_NAME"
  expect fail 'the hetzner fixture renders to SHA-256' "a wrong stored hetzner hash fails the run"

  fresh
  sed -i 's/"golden_huawei": "[0-9a-f]*"/"golden_huawei": "0000000000000000000000000000000000000000000000000000000000000000"/' "$dir/$GOLDEN_NAME"
  expect fail 'the huawei fixture renders to SHA-256' "a wrong stored huawei hash fails the run"

  fresh
  rm -f "$dir/$GOLDEN_NAME"
  expect fail 'run "golden"... fail' "a missing golden file fails the run"

  # #7893: the file hashes. A changed line inside the Flux bootstrap
  # document fails the hash of that file, and a wrong stored file hash fails
  # the run even when the render hash is right.
  # The line the case changes is the cosign check of the catalogue: SOV-510
  # made the verified kit artifact the only source of first boot, with no
  # fall-back, so that line stays while the document holds a catalogue at
  # all. Until SOV-510 the case changed the GitRepository's "interval: 1m";
  # SOV-510 removed that line, the edit changed nothing and the case passed
  # where it must fail. change_flux_line refuses a line that is not in the
  # rendered document exactly once, so the case cannot rot that way again.
  fresh
  local why
  if why=$(change_flux_line '  verify: {provider: cosign,secretRef: {name: release-signing-key}}' '  verify: {provider: notation,secretRef: {name: release-signing-key}}'); then
    expect fail ':/var/lib/catalyst/flux-bootstrap.yaml' "a changed line of the Flux bootstrap document fails its file hash"
  else
    echo "FAIL  a changed line of the Flux bootstrap document fails its file hash: $why"
    failed=1
  fi

  # The guard of that case has teeth: a line the rendered document does not
  # hold (the removed GitRepository's), or holds twice (a line this case adds
  # twice to the copy's document, so the case does not depend on how many
  # objects the document holds), is refused with a sentence that names it,
  # and the template stays as it was.
  fresh
  guard_refuses '  interval: 1m' '0 times' "the case's guard refuses a line the rendered Flux bootstrap document does not hold"
  fresh
  awk '$0 == "  - path: /var/lib/catalyst/flux-bootstrap.yaml" { f = 1 } f && $0 == "    content: |" { print; print "      golden-self-test: twice"; print "      golden-self-test: twice"; f = 0; next } { print }' "$tpl" > "$tpl.new" && mv "$tpl.new" "$tpl"
  guard_refuses 'golden-self-test: twice' '2 times' "the case's guard refuses a line the rendered Flux bootstrap document holds more than once"

  fresh
  sed -i 's|^    "/etc/rancher/k3s/registries.yaml": "[0-9a-f]*"|    "/etc/rancher/k3s/registries.yaml": "0000000000000000000000000000000000000000000000000000000000000000"|' "$dir/$GOLDEN_NAME"
  expect fail ':/etc/rancher/k3s/registries.yaml' "a wrong stored file hash fails the run"

  # The writer: after the template changed, writing the golden file makes the run pass again.
  fresh
  sed -i '/^  - \${fail_mark_cmd}cloud-init-complete||true$/a golden_self_test: "an operative line"' "$tpl"
  if write_golden "$dir" > /dev/null; then
    expect pass 'run "golden"... pass' "the written golden file matches the changed render"
  else
    echo "FAIL  the writer could not write the golden file of the changed render"
    failed=1
  fi

  # The writer replaces a golden file that is not valid JSON.
  fresh
  printf 'not JSON\n' > "$dir/$GOLDEN_NAME"
  if write_golden "$dir" > /dev/null && cmp -s "$dir/$GOLDEN_NAME" "$ROOT/$TESTS_REL/$GOLDEN_NAME"; then
    echo "ok    the writer replaces a golden file that is not valid JSON with the committed content"
  else
    echo "FAIL  the writer did not replace a golden file that is not valid JSON with the committed content"
    failed=1
  fi

  if [ "$failed" -ne 0 ]; then
    echo "self-test FAILED"
    return 1
  fi
  echo "self-test passed: 14 cases"
}

case "${1:-}" in
  "")
    write_golden "$ROOT/$TESTS_REL"
    echo "wrote $TESTS_REL/$GOLDEN_NAME"
    ;;
  --self-test)
    self_test
    ;;
  *)
    echo "usage: scripts/update-cloudinit-golden.sh [--self-test]" >&2
    exit 2
    ;;
esac
