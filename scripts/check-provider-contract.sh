#!/usr/bin/env bash
# check-provider-contract.sh — the provider contract check (gate check CLD-G03).
#
#   bash scripts/check-provider-contract.sh              run the check
#   bash scripts/check-provider-contract.sh --self-test  prove each rule can fail
#
# The rules are Go tests of two packages below
# products/catalyst/bootstrap/api/internal: cloudprofile (rules 1 to 4) and
# providers/conformance (TestProviderPacks, rules 5 to 19). They read
# infra/providers, or the directory in CLOUDPROFILE_PROVIDERS_DIR and
# CONFORMANCE_PROVIDERS_DIR.
#   1  Every infra/providers/<pack>/profile.yaml is valid against
#      infra/providers/_contract/cloudprofile.schema.json and is named <pack>.
#   2  Every infra/providers/<pack>/pack.yaml is valid against
#      infra/providers/_contract/pack.schema.json and names its own three roots.
#   3  No profile.yaml or pack.yaml holds a value of an installation.
#   4  infra/providers/_contract/contract.json has its form, and each fixture
#      sets every required contract variable and nothing else.
#   5  Every module declares every contract variable with the contract's type
#      and sensitive flag; a required one has no default, an optional one has
#      one, and the contract's default where the contract sets one.
#   6  Every module declares every contract output.
#   7  pack.yaml names exactly the OpenTofu providers the module declares.
#   8  Boot data never replaces a node: a resource that sets user_data lists
#      it in lifecycle.ignore_changes.
#   9  No resource carries a port of the node port range 30000 to 32767.
#  10  tests/contract.tftest.hcl of every module ends, after its marker line,
#      with infra/providers/_contract/contract.tftest.body.hcl byte for byte;
#      tests/not-offered.tftest.hcl, the same with not-offered.tftest.body.hcl,
#      exists exactly when pack.yaml lists control-plane in spec.rolesNotOffered.
#  11  Every pack has the seal hook seal/ of contract C8
#      (docs/contracts/c8-seal-provider.md), and it declares exactly the
#      inputs and the outputs of the contract.
#  12  The hook's output kind is a kind of the contract and equals
#      spec.seal.kind of the profile; the module emits seal_kind as
#      module.seal.kind.
#  13  The module calls the hook once as module "seal" with source ./seal and
#      declares random_password.k3s_server_token and k3s_agent_token.
#  14  Every call of the shared control-plane template passes every template
#      input of the contract, and the same arguments as every other module.
#  15  The template input gateway_host_network is a literal in every call,
#      true exactly when the profile's spec.network.loadBalancer.mode is
#      external-hostport.
#  16  The module writes the neutral substitutes CLOUD_STORAGE_DRIVER and
#      CLOUD_OBJECT_CHECKSUM_ALGORITHM as literals, in its substitutes file or
#      in a map of its *.tf files, each equal to the profile's
#      spec.storage.driver and spec.objectStorage.checksumAlgorithm; or the
#      storage driver as the input storage_driver, declared with the default
#      null, which its writer gives from the profile (scripts/local-pack.sh).
#  17  The output day2_facts is one object of literal keys holding every key
#      the post-hand-over step requires of it (lifecycle.InfrastructureFactKeys,
#      CLD-173), and is not sensitive.
#  18  Every bootstrap unit pack.yaml lists in spec.bootstrapUnits is a module
#      day2/<unit> with no backend and no sensitive output, whose tests plan it
#      against a mocked provider, and whose every variable is a variable of
#      the module with the same type and sensitive flag, or a key of the
#      module's output day2_facts of type string (CLD-176).
#  19  A module that declares provisioner_cidrs opens port 6443 to it in one
#      place: in the bootstrap unit provisioner-access when pack.yaml lists
#      it, and then never in the module; otherwise in the module.
#  20  The module admits the peers of var.peer_registry_json, one address
#      each, validates that input, and tests/peers.tftest.hcl refuses a peer
#      given as a range.
#  21  A pack has tests/site-tunnel.tftest.hcl exactly when its network
#      registry names siteTunnel, the object holds exactly the fields of the
#      table of section 2.3, none of another type, and PROVIDER-INTERFACE.md
#      names the field; how a pack builds the tunnel's resources is not read.
# The other half of gate check CLD-G03, `tofu test` in every module, needs
# OpenTofu and runs in the workflows catalyst-build, infra-hetzner-tofu,
# infra-huawei-tofu and infra-local-tofu.
#
# Exit codes: 0 pass, 1 a rule failed (or, with --self-test, a rule could not
# fail), 2 usage error. No cluster, no credential, no network beyond the Go
# module download.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
API="$ROOT/products/catalyst/bootstrap/api"
PKGS=(./internal/cloudprofile/... ./internal/providers/conformance/...)

run_check() {
  (cd "$API" && go test -count=1 "${PKGS[@]}")
}

# run_on <dir>: the file rules (1 to 21) against a copy of infra/providers.
run_on() {
  (cd "$API" && CLOUDPROFILE_PROVIDERS_DIR="$1" CONFORMANCE_PROVIDERS_DIR="$1" go test -count=1 -run '^(TestPackFiles|TestContractFile|TestProviderPacks)$' "${PKGS[@]}") >/dev/null 2>&1
}

self_test() {
  local tmp failed=0 first
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' RETURN
  copy() {
    rm -rf "$tmp/p"
    mkdir -p "$tmp/p"
    cp -R "$ROOT/infra/providers/_contract" "$tmp/p/_contract"
    cp "$ROOT/infra/providers/PROVIDER-INTERFACE.md" "$tmp/p/"
    local d n
    for d in "$ROOT"/infra/providers/*/; do
      n="$(basename "$d")"
      case "$n" in _*) continue ;; esac
      mkdir -p "$tmp/p/$n/tests"
      cp "$d/profile.yaml" "$d/pack.yaml" "$d"/*.tf "$d"/*.tftpl "$tmp/p/$n/"
      cp "$d/tests/contract.tftest.hcl" "$tmp/p/$n/tests/"
      if [ -f "$d/tests/not-offered.tftest.hcl" ]; then cp "$d/tests/not-offered.tftest.hcl" "$tmp/p/$n/tests/"; fi
      if [ -f "$d/tests/peers.tftest.hcl" ]; then cp "$d/tests/peers.tftest.hcl" "$tmp/p/$n/tests/"; fi
      if [ -f "$d/tests/site-tunnel.tftest.hcl" ]; then cp "$d/tests/site-tunnel.tftest.hcl" "$tmp/p/$n/tests/"; fi
      if [ -d "$d/seal" ]; then cp -R "$d/seal" "$tmp/p/$n/seal"; fi
      if [ -d "$d/day2" ]; then cp -R "$d/day2" "$tmp/p/$n/day2"; fi
    done
  }
  expect() { # expect <pass|fail> <name>
    local got=fail
    if run_on "$tmp/p"; then got=pass; fi
    if [ "$got" = "$1" ]; then echo "ok   $2"; else echo "FAIL $2 (got $got, want $1)"; failed=1; fi
  }
  copy
  first="$(cd "$tmp/p" && ls -d [!_]*/ | head -1 | tr -d /)"
  expect pass "the files of this repository pass"

  copy
  printf '  unknownSection: {}\n' >> "$tmp/p/$first/profile.yaml"
  expect fail "rule 1: a profile with an unknown field fails"

  copy
  sed -i '/^  leakTokens:/d' "$tmp/p/$first/pack.yaml"
  expect fail "rule 2: a pack without leakTokens fails"

  copy
  # The literal is assembled at run time, so this file does not name an installation.
  sed -i "s/^  displayName: .*/  displayName: x-$(printf 'me-%s-215' east)/" "$tmp/p/$first/profile.yaml"
  expect fail "rule 3: a profile with an installation value fails"

  copy
  sed -i 's/"name": "deployment_id", "type": "string", "required": true, "sensitive": false, "default": null/"name": "deployment_id", "type": "string", "required": true, "sensitive": false, "default": ""/' "$tmp/p/_contract/contract.json"
  expect fail "rule 4: a required contract variable with a default fails"

  copy
  sed -i '/"deployment_id"/d' "$tmp/p/_contract/fixtures/single-region.tfvars.json"
  expect fail "rule 4: a fixture without a required variable fails"

  copy
  sed -i 's/^variable "org_email" {$/variable "org_email_renamed" {/' "$tmp/p/$first/variables.tf"
  expect fail "rule 5: a module without a contract variable fails"

  copy
  sed -i 's/^    worker_count       = number$/    worker_count       = string/' "$tmp/p/$first/variables.tf"
  expect fail "rule 5: a contract variable of another type fails"

  copy
  sed -i 's/^variable "org_name" {$/&\n  default = "x"/' "$tmp/p/$first/variables.tf"
  expect fail "rule 5: a required contract variable with a default fails"

  copy
  sed -i 's/^output "contract_version" {$/output "contract_version_renamed" {/' "$tmp/p/$first/outputs.tf"
  expect fail "rule 6: a module without a contract output fails"

  copy
  sed -i '/hashicorp\/random$/d' "$tmp/p/$first/pack.yaml"
  expect fail "rule 7: a pack that does not name a provider of its module fails"

  copy
  sed -i -E 's/^(    ignore_changes = \[.*)user_data(.*\])$/\1name\2/' "$tmp"/p/[!_]*/main.tf
  expect fail "rule 8: boot data outside lifecycle.ignore_changes fails"

  copy
  printf 'resource "example_firewall" "selftest" {\n  rule {\n    port = "30053"\n  }\n}\n' >> "$tmp/p/$first/main.tf"
  expect fail "rule 9: a port of the node port range fails"

  copy
  printf '# one more line\n' >> "$tmp/p/$first/tests/contract.tftest.hcl"
  expect fail "rule 10: a contract test that differs from the shared body fails"

  copy
  printf '  rolesNotOffered: [control-plane]\n' >> "$(grep -L '^  rolesNotOffered:' "$tmp"/p/[!_]*/pack.yaml | head -1)"
  expect fail "rule 10: a pack that lists control-plane as not offered without the not-offered test fails"

  copy
  # The case builds its own pack that does not offer the control plane, so it
  # does not depend on a real pack doing so: the first pack lists control-plane
  # as not offered and holds the shared not-offered body after the marker line;
  # it passes, then loses the expected refusal and fails.
  printf '  rolesNotOffered: [control-plane]\n' >> "$tmp/p/$first/pack.yaml"
  { printf '# --- contract body ---\n'; cat "$tmp/p/_contract/not-offered.tftest.body.hcl"; } > "$tmp/p/$first/tests/not-offered.tftest.hcl"
  expect pass "rule 10: a pack that lists control-plane as not offered with the not-offered test passes"
  sed -i '/expect_failures = \[var.regions\]/d' "$tmp/p/$first/tests/not-offered.tftest.hcl"
  expect fail "rule 10: a not-offered test without the expected refusal fails"

  copy
  sed -i '/^  seal: /d' "$tmp/p/$first/profile.yaml"
  expect fail "rule 1: a profile without spec.seal fails"

  copy
  rm -rf "$tmp/p/$first/seal"
  expect fail "rule 11: a pack without a seal hook fails"

  copy
  printf 'variable "extra_input" {\n  type = string\n}\n' >> "$tmp/p/$first/seal/main.tf"
  expect fail "rule 11: a seal hook with an input outside the contract fails"

  copy
  sed -i 's/^variable "region_keys" { type = set(string) }$/variable "region_keys" { type = list(string) }/' "$tmp/p/$first/seal/main.tf"
  expect fail "rule 11: a seal hook input of another type fails"

  copy
  sed -i 's/^output "volume_device" /output "volume_device_renamed" /' "$tmp/p/$first/seal/main.tf"
  expect fail "rule 11: a seal hook without a contract output fails"

  copy
  sed -i '/^  sensitive = true$/d' "$tmp/p/$first/seal/main.tf"
  expect fail "rule 11: a seal hook whose node files are not sensitive fails"

  copy
  sed -i 's/^  seal: {kind: static-node-file}$/  seal: {kind: cloud-key-service}/' "$tmp/p/$first/profile.yaml"
  expect fail "rule 12: a profile whose seal kind differs from the hook fails"

  copy
  sed -i 's/^  value       = module\.seal\.kind$/  value       = "static-node-file"/' "$tmp/p/$first/outputs.tf"
  expect fail "rule 12: a module whose seal_kind is not the hook kind fails"

  copy
  sed -i 's/^module "seal" {$/module "seal_renamed" {/' "$tmp/p/$first/main.tf"
  expect fail "rule 13: a module that does not call the seal hook fails"

  copy
  sed -i 's/^resource "random_password" "k3s_agent_token" {$/resource "random_password" "k3s_agent_token_renamed" {/' "$tmp/p/$first/main.tf"
  expect fail "rule 13: a module without the agent token fails"

  copy
  sed -i '/^ *fail_mark_cmd  *= /d' "$tmp/p/$first/main.tf"
  expect fail "rule 14: a call of the template without a contract input fails"

  copy
  # Flip the literal whichever it is: the first pack may pass true or false.
  sed -i '/^ *gateway_host_network  *= /{s/= true$/= flipped/;s/= false$/= true/;s/= flipped$/= false/}' "$tmp/p/$first/main.tf"
  expect fail "rule 15: a gateway_host_network that differs from the profile fails"

  copy
  sed -i 's/^CLOUD_STORAGE_DRIVER: .*/CLOUD_STORAGE_DRIVER: "other.example.com"/' "$tmp"/p/[!_]*/provider-substitutes.yaml.tftpl
  expect fail "rule 16: a substitutes file whose storage driver differs from the profile fails"

  copy
  sed -i '/^ *CLOUD_OBJECT_CHECKSUM_ALGORITHM *= /d' "$tmp"/p/[!_]*/main.tf
  expect fail "rule 16: a module map without the checksum algorithm fails"

  copy
  sed -i 's/^\( *CLOUD_STORAGE_DRIVER *= \).*$/\1"other.example.com"/' "$tmp"/p/[!_]*/main.tf
  expect fail "rule 16: a module map whose storage driver differs from the profile fails"

  copy
  sed -i 's/^\( *CLOUD_STORAGE_DRIVER *= \)var\.storage_driver$/\1var.default_storage_class/' "$tmp"/p/[!_]*/main.tf
  expect fail "rule 16: a module map whose storage driver is another input fails"

  copy
  sed -i 's/^\( *CLOUD_OBJECT_CHECKSUM_ALGORITHM *= \)""$/\1var.storage_driver/' "$tmp"/p/[!_]*/main.tf
  expect fail "rule 16: a module map whose checksum algorithm is an input fails"

  copy
  sed -i '/^variable "storage_driver" {$/,/^}$/s/^\(  default *= \)null$/\1"other.example.com"/' "$tmp"/p/[!_]*/variables.tf
  expect fail "rule 16: a storage driver input with a value of its own fails"

  copy
  sed -i 's/^variable "storage_driver" {$/variable "storage_driver_renamed" {/' "$tmp"/p/[!_]*/variables.tf
  expect fail "rule 16: a storage driver input the module does not declare fails"

  copy
  sed -i '/^    image_ref  *= /d' "$tmp/p/$first/outputs.tf"
  expect fail "rule 17: a day2_facts without a key of the facts fails"

  copy
  sed -i 's/^output "day2_facts" {$/&\n  sensitive = true/' "$tmp/p/$first/outputs.tf"
  expect fail "rule 17: a sensitive day2_facts fails"

  # The pack that lists the bootstrap unit provisioner-access, and a pack
  # whose module itself opens port 6443 to the provisioner.
  local unitpack="" rulepack="" unit d n
  copy
  for d in "$tmp"/p/[!_]*/; do
    n="$(basename "$d")"
    if grep -q '^  bootstrapUnits: .*provisioner-access' "$d/pack.yaml"; then
      unitpack="${unitpack:-$n}"
    elif grep -q '^variable "provisioner_cidrs" {$' "$d/variables.tf"; then
      rulepack="${rulepack:-$n}"
    fi
  done
  unit="$tmp/p/$unitpack/day2/provisioner-access"
  if [ -z "$unitpack" ] || [ -z "$rulepack" ]; then echo "FAIL rules 18 and 19: no pack lists provisioner-access ($unitpack) or opens the port itself ($rulepack)"; failed=1; fi

  # The second entry passes rules 18 and 19 (its module is there); only the
  # schema refuses it.
  copy
  sed -i 's/^\(  bootstrapUnits: \[\)provisioner-access\]$/\1provisioner-access, provisioner-access]/' "$tmp/p/$unitpack/pack.yaml"
  expect fail "rule 1: a pack that lists a bootstrap unit twice fails"

  copy
  cp -R "$unit" "$tmp/p/$unitpack/day2/Provisioner_Access"
  sed -i 's/^\(  bootstrapUnits: \[\)provisioner-access\]$/\1provisioner-access, Provisioner_Access]/' "$tmp/p/$unitpack/pack.yaml"
  expect fail "rule 1: a bootstrap unit name that is not a lower-case name fails"

  copy
  rm -rf "$unit"
  expect fail "rule 18: a listed bootstrap unit without its module fails"

  copy
  printf 'output "selftest" {\n  value     = "x"\n  sensitive = true\n}\n' >> "$unit/outputs.tf"
  expect fail "rule 18: a bootstrap unit with a sensitive output fails"

  copy
  printf 'terraform {\n  backend "local" {}\n}\n' >> "$unit/versions.tf"
  expect fail "rule 18: a bootstrap unit with a backend fails"

  copy
  printf 'variable "selftest_foreign" {\n  type = string\n}\n' >> "$unit/variables.tf"
  expect fail "rule 18: a bootstrap unit variable the engine has no value for fails"

  copy
  sed -i '/^variable "provisioner_cidrs" {$/,/^}$/s/list(string)/set(string)/' "$unit/variables.tf"
  expect fail "rule 18: a bootstrap unit variable of another type than the module's fails"

  copy
  sed -i '/^mock_provider /d' "$unit"/tests/*.tftest.hcl
  expect fail "rule 18: a bootstrap unit whose tests mock no provider fails"

  copy
  sed -i '/^  bootstrapUnits:/d' "$tmp/p/$unitpack/pack.yaml"
  expect fail "rule 19: a pack whose provisioner rule is in no unit and not in the module fails"

  copy
  sed -i 's/^\(  api_access_cidrs = distinct(concat(var\.admin_cidrs, \)/\1var.provisioner_cidrs, /' "$tmp/p/$unitpack/main.tf"
  expect fail "rule 19: a module that opens port 6443 to the provisioner beside its unit fails"

  copy
  sed -i 's/^\(  port_range_m[a-z]*  *= \)6443$/\122/' "$unit/main.tf"
  expect fail "rule 19: a listed provisioner-access unit that does not open port 6443 fails"

  copy
  sed -i 's/concat(var\.admin_cidrs, var\.provisioner_cidrs)/var.admin_cidrs/' "$tmp/p/$rulepack/main.tf"
  expect fail "rule 19: a module without the provisioner rule and without the unit fails"

  copy
  rm "$tmp/p/$first/tests/peers.tftest.hcl"
  expect fail "rule 20: a pack without the test that refuses a peer given as a range fails"

  copy
  rm -f "$tmp/p"/*/tests/site-tunnel.tftest.hcl
  expect fail "rule 21: a pack that publishes siteTunnel without its test fails"

  copy
  sed -i 's/siteTunnel/siteTunnelRenamed/g' "$tmp/p/PROVIDER-INTERFACE.md"
  expect fail "rule 21: a contract document that does not name siteTunnel fails"

  [ "$failed" = 0 ] || { echo "provider-contract self-test: FAILED"; return 1; }
  echo "provider-contract self-test: ok"
}

case "${1:-}" in
  "") run_check ;;
  --self-test) self_test ;;
  *) echo "usage: $0 [--self-test]" >&2; exit 2 ;;
esac
