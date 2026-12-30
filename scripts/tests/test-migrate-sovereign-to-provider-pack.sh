#!/bin/sh
# test-migrate-sovereign-to-provider-pack.sh - the table tests of scripts/migrate-sovereign-to-provider-pack.sh
# (CLD-145), one case per row of the table in docs/ledger/plan/tickets/CLD-145.md.
#
# Each case is one region: a state folder that a stand-in kubectl answers from, and in which it records every
# write (patch, annotate, delete) in the file log. A git that records its calls and then runs the real git is
# first on PATH beside it; the Git state uses a bare repository in the scratch folder as the region's source.
# The overlays are those of this checkout; the releases of each pack are read from them here, with a reading of
# this test's own. Prints one line per check and exits 1 when one fails. Needs sh, awk, sed, grep, env and git;
# nothing reaches a cluster. Run: sh scripts/tests/test-migrate-sovereign-to-provider-pack.sh
# shellcheck disable=SC2016,SC2034 # each check is a string that eval expands when it runs
set -u
here=$(cd "$(dirname "$0")" && pwd)
script=$here/../migrate-sovereign-to-provider-pack.sh
providers=$here/../../clusters/_template/providers
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
REAL_GIT=$(command -v git)
export REAL_GIT GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.invalid GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.invalid
mkdir -p "$T/bin" "$T/home"
cat > "$T/bin/git" << 'EOF'
#!/bin/sh
echo "git $*" >> "$FAKE_STATE/gitlog"
exec "$REAL_GIT" "$@"
EOF
cat > "$T/bin/kubectl" << 'EOF'
#!/bin/sh
# The stand-in kubectl of one region: reads come from the folder $FAKE_STATE, writes are recorded in its log.
S=$FAKE_STATE
printf "kubectl %s\n" "$*" | tr "\n" " " >> "$S/calls"; echo >> "$S/calls"
ns=default verb='' kind='' name='' out='' patch='' all=0
while [ $# -gt 0 ]; do
  case $1 in
    --context | --type) shift ;;
    -n) ns=$2; shift ;;
    -A) all=1 ;;
    -o) out=$2; shift ;;
    -p) patch=$2; shift ;;
    -*) ;;
    *) if [ -z "$verb" ]; then verb=$1; elif [ -z "$kind" ]; then kind=$1; elif [ -z "$name" ]; then name=$1; fi ;;
  esac
  shift
done
key() { # the ConfigMap's key: in the state Git, Flux applies the region's file at once unless lag is set
  if [ -s "$S/gitfile" ] && [ ! -f "$S/lag" ]; then "$REAL_GIT" --git-dir="$(cat "$S/fleet")" show "main:$(cat "$S/gitfile")" | sed -n 's/^  PROVIDER_OVERLAY_PATH: //p'
  else cat "$S/key"; fi
}
pp=$(cat "$S/pp") k=$(key)
[ -n "$k" ] || pp=unset
inventory() { case $pp in ready | never | stale) cat "$S/pp-inv" ;; esac; }
case "$verb $kind" in
  "get configmap")
    [ -f "$S/no-cm" ] || printf 'sovereign-variables\n%s\n%s\n%s\n%s\n' "$(cat "$S/provider")" "$k" "$(cat "$S/owner")" "$(sed 's/.\{1,\}/flux-system/' "$S/owner")" ;;
  "patch configmap")
    v=$(printf '%s' "$patch" | sed -n 's/.*"PROVIDER_OVERLAY_PATH":"\([^"]*\)".*/\1/p')
    echo "$v" > "$S/key"; echo "patch configmap/$name PROVIDER_OVERLAY_PATH=$v" >> "$S/log" ;;
  "get kustomizations.kustomize.toolkit.fluxcd.io")
    if [ "$all" = 1 ]; then cat "$S/applied"; inventory
    elif [ "$name" = provider-pack ]; then
      [ "$(cat "$S/pp")" = absent ] && exit 0
      case $out in
        *inventory*) inventory ;;
        *conditions*) case $pp in
            ready | empty) printf '1\n1\nTrue\nApplied revision: main@sha1:0123\n' ;;
            stale) printf '2\n1\nTrue\nApplied revision: main@sha1:0123\n' ;;
            never) printf '1\n1\nFalse\nHelmRelease bp-x: dry-run failed\n' ;;
            *) printf '1\n1\nFalse\nkustomization path not found: PROVIDER_OVERLAY_PATH-is-empty\n' ;;
          esac ;;
        *) echo provider-pack ;;
      esac
    else cat "$S/owner-spec"; fi ;;
  "get gitrepositories.source.toolkit.fluxcd.io")
    printf '%s\nmain\nmain@sha1:%s\n' "$(cat "$S/fleet")" "$(cat "$S/served" 2> /dev/null || "$REAL_GIT" --git-dir="$(cat "$S/fleet")" rev-parse main)" ;;
  "annotate "*) echo "annotate $kind $name" >> "$S/log" ;;
  "get helmreleases.helm.toolkit.fluxcd.io") cat "$S/hrs" ;;
  "delete helmreleases.helm.toolkit.fluxcd.io")
    n=$(($(cat "$S/deletes" 2> /dev/null || echo 0) + 1)); echo "$n" > "$S/deletes"
    if [ "$n" = "$(cat "$S/fail-delete" 2> /dev/null)" ]; then echo "connection refused" >&2; exit 1; fi
    grep -Fvx "$ns/$name" "$S/hrs" > "$S/hrs.new"; mv "$S/hrs.new" "$S/hrs"; echo "delete $ns/$name" >> "$S/log" ;;
  *) echo "stand-in kubectl: no answer for: $verb $kind $name" >&2; exit 3 ;;
esac
EOF
chmod +x "$T/bin/git" "$T/bin/kubectl"

fails=0
check() { what=$1; shift; if "$@"; then echo "ok   $what"; else echo "FAIL $what"; fails=$((fails + 1)); fi; }
pack_hrs() { # <pack>: namespace/name of the HelmRelease of each file its overlay lists
  sed -n 's/^  - //p' "$providers/$1/kustomization.yaml" | while IFS= read -r f; do
    awk '/^kind: HelmRelease/ { h = 1 } h && /^  name:/ { n = $2 } h && /^  namespace:/ { s = $2 } END { if (h) print s "/" n }' "$providers/$1/$f"
  done | sort
}
ids() { sed 's|^\(.*\)/\(.*\)$|\1_\2_helm.toolkit.fluxcd.io_HelmRelease|'; }
deletes_of() { pack_hrs "$1" | sed 's/^/delete /'; }
HZ=$(pack_hrs hetzner) HW=$(pack_hrs huawei)
HZP=./clusters/_template/providers/hetzner HWP=./clusters/_template/providers/huawei
region() { # <case> <provider>: a region in the state first boot, born before CLD-144, following main
  S=$T/$1; mkdir -p "$S"
  echo "$2" > "$S/provider"; echo ready > "$S/pp"
  for f in key owner gitfile applied log calls gitlog pp-inv; do : > "$S/$f"; done
  [ ! -f "$providers/$2/kustomization.yaml" ] || pack_hrs "$2" | ids > "$S/pp-inv"
  printf '%s\n%s\n' "$HZ" "$HW" | sort > "$S/hrs"
}
run() { # <case> [arguments]: the script with KUBECONFIG set and a wait of at most 10 s; output in out, exit code in rc
  S=$T/$1; shift
  FAKE_STATE=$S KUBECONFIG=$S/kubeconfig PATH="$T/bin:$PATH" PROVIDER_PACK_POLL_SECONDS=1 bash "$script" --timeout 10 "$@" > "$S/out" 2>&1
  echo $? > "$S/rc"
}
rc() { [ "$(cat "$T/$1/rc")" = "$2" ] || { cat "$T/$1/out"; false; }; }
has() { grep -Fq -- "$2" "$T/$1/out" || { cat "$T/$1/out"; false; }; }
log_is() { [ "$(cat "$T/$1/log")" = "$2" ] || { printf 'log:\n%s\n' "$(cat "$T/$1/log")"; false; }; }
hrs_are() { [ "$(cat "$T/$1/hrs")" = "$2" ]; }

wrote_then() { printf 'patch configmap/sovereign-variables PROVIDER_OVERLAY_PATH=%s\n%s' "$1" "$(deletes_of "$2")"; }

check "the packs of this checkout: hetzner holds bp-hcloud-ccm, huawei holds bp-huawei-evs-csi, none in both" eval \
  'printf "%s\n" "$HZ" | grep -Fxq flux-system/bp-hcloud-ccm && printf "%s\n" "$HW" | grep -Fxq flux-system/bp-huawei-evs-csi && [ -z "$(printf "%s\n" "$HZ" | grep -Fx "$HW")" ]'

# R1 cloud A; R10 the second real run.
region r1 hetzner; run r1
check "R1 cloud A: exit 0, state first boot" eval 'rc r1 0 && has r1 "state: first boot"'
check "R1 cloud A: the key is written, then exactly the releases of the other pack are removed" log_is r1 "$(wrote_then "$HZP" huawei)"
check "R1 cloud A: every release of its own pack is kept" hrs_are r1 "$HZ"
run r1
check "R10 second real run: exit 0, and it says that nothing changed" eval 'rc r1 0 && has r1 "nothing changed"'
check "R10 second real run: no new write" log_is r1 "$(wrote_then "$HZP" huawei)"

# R2 cloud B.
region r2 huawei; run r2
check "R2 cloud B: exit 0" rc r2 0
check "R2 cloud B: the key is written, then exactly the releases of the other pack are removed" log_is r2 "$(wrote_then "$HWP" hetzner)"
check "R2 cloud B: every release of its own pack is kept" hrs_are r2 "$HW"

# R3 the cloud cannot be read: PROVIDER empty, PROVIDER naming no pack, no ConfigMap.
region r3a ''; run r3a
region r3b gcp; run r3b
region r3c hetzner; : > "$T/r3c/no-cm"; run r3c
for c in r3a r3b r3c; do
  check "R3 cloud not readable ($c): refused, nothing written or removed" eval 'rc $c 1 && has $c "cannot be established" && has $c "nothing was written or removed"'
  check "R3 cloud not readable ($c): no write" log_is $c ''
done
check "R3 the refusal names the value it read" has r3b "PROVIDER='gcp', which names no provider pack"

# R4 the key already written.
region r4 hetzner; echo "$HZP" > "$T/r4/key"; run r4
check "R4 key already written: exit 0, and it says so" eval 'rc r4 0 && has r4 "already holds PROVIDER_OVERLAY_PATH"'
check "R4 key already written: no write of the key, the other pack's releases removed" log_is r4 "$(deletes_of huawei)"

# R5 the overlay never Ready (Ready=False with an inventory; Ready for an older generation); run again once it is.
region r5 hetzner; echo never > "$T/r5/pp"; run r5 --timeout 2
region r5b hetzner; echo stale > "$T/r5b/pp"; run r5b --timeout 2
for c in r5 r5b; do
  check "R5 overlay never Ready ($c): times out with a sentence, removes nothing" eval 'rc $c 1 && has $c "is not Ready with the overlay applied after 2s" && has $c "the key was written; nothing was removed"'
  check "R5 overlay never Ready ($c): the key only" log_is $c "patch configmap/sovereign-variables PROVIDER_OVERLAY_PATH=$HZP"
done
echo ready > "$T/r5/pp"; run r5
check "R11 stopped at the wait, run again once Ready: completes" log_is r5 "$(wrote_then "$HZP" huawei)"

# R6 the overlay Ready with an empty inventory.
region r6 hetzner; echo empty > "$T/r6/pp"; run r6 --timeout 2
check "R6 Ready with an empty inventory: times out, names what is missing" eval 'rc r6 1 && has r6 "0 inventory entries, missing flux-system_bp-"'
check "R6 Ready with an empty inventory: the key only" log_is r6 "patch configmap/sovereign-variables PROVIDER_OVERLAY_PATH=$HZP"

# R7 the other pack's releases already gone.
region r7 hetzner; echo "$HZ" > "$T/r7/hrs"; run r7
check "R7 other releases already gone: exit 0, says so" eval 'rc r7 0 && has r7 "of pack huawei: already gone"'
check "R7 other releases already gone: the key only" log_is r7 "patch configmap/sovereign-variables PROVIDER_OVERLAY_PATH=$HZP"

# R8 two regions of one Sovereign in the state Git: one fleet repository, one folder per region.
W=$T/fleet-work; mkdir -p "$W"; "$REAL_GIT" -C "$W" init -q -b main
for r in region-a:'' region-b:'' region-c:"  PROVIDER_OVERLAY_PATH: $HZP\n" region-d:"  PROVIDER_OVERLAY_PATH: $HWP\n"; do
  mkdir -p "$W/clusters/s.example/regions/${r%%:*}/platform/root"
  printf 'apiVersion: v1\ndata:\n  PROVIDER: hetzner\n%b  SOVEREIGN_FQDN: s.example\nkind: ConfigMap\nmetadata:\n  annotations:\n    kustomize.toolkit.fluxcd.io/substitute: disabled\n  name: sovereign-variables\n  namespace: flux-system\n' "${r#*:}" > "$W/clusters/s.example/regions/${r%%:*}/platform/root/sovereign-variables.yaml"
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n' > "$W/clusters/s.example/regions/${r%%:*}/platform/root/other.yaml"
done
"$REAL_GIT" -C "$W" add -A; "$REAL_GIT" -C "$W" commit -q -m seed; "$REAL_GIT" clone -q --bare "$W" "$T/fleet.git"
for r in a b c d; do
  region r8$r hetzner; echo sovereign-region > "$T/r8$r/owner"; echo "$T/fleet.git" > "$T/r8$r/fleet"
  echo "clusters/s.example/regions/region-$r/platform/root/sovereign-variables.yaml" > "$T/r8$r/gitfile"
  printf 'GitRepository\nsovereign-region\nflux-system\n./clusters/s.example/regions/region-%s\n' $r > "$T/r8$r/owner-spec"
done
commits() { "$REAL_GIT" --git-dir="$T/fleet.git" rev-list --count main; }
last_files() { "$REAL_GIT" --git-dir="$T/fleet.git" show --name-only --format= main; }
fa=clusters/s.example/regions/region-a/platform/root/sovereign-variables.yaml
fb=clusters/s.example/regions/region-b/platform/root/sovereign-variables.yaml
run r8a --dry-run
check "R9 dry run in the state Git: says what it would commit, pushes and writes nothing" eval 'rc r8a 0 && has r8a "state: Git" && has r8a "would commit to $T/fleet.git branch main: the line '\''PROVIDER_OVERLAY_PATH: $HZP'\'' in data of $fa" && [ "$(commits)" = 1 ] && ! grep -q " push " "$T/r8a/gitlog" && [ ! -s "$T/r8a/log" ]'
run r8a
check "R8 region a: one commit of its own file, the other pack's releases removed" eval 'rc r8a 0 && [ "$(commits)" = 2 ] && [ "$(last_files)" = "$fa" ]'
check "R8 region a: Flux asked to reconcile the source and the Kustomization, then the removals" log_is r8a "$(printf 'annotate gitrepositories.source.toolkit.fluxcd.io sovereign-region\nannotate kustomizations.kustomize.toolkit.fluxcd.io sovereign-region\n%s' "$(deletes_of huawei)")"
run r8b
check "R8 region b of the same Sovereign: a commit of its own file only; region a keeps one key line" eval 'rc r8b 0 && [ "$(commits)" = 3 ] && [ "$(last_files)" = "$fb" ] && [ "$("$REAL_GIT" --git-dir="$T/fleet.git" show "main:$fa" | grep -c "^  PROVIDER_OVERLAY_PATH: $HZP\$")" = 1 ]'
run r8a
check "R10 second real run in the state Git: no commit, nothing changed" eval 'rc r8a 0 && has r8a "nothing changed" && [ "$(commits)" = 3 ]'

# R18 the state Git, the region's file already holds a key that Flux has not applied yet (a run stopped after
# its push), or the path of another pack.
: > "$T/r8c/lag"; run r8c --timeout 2
check "R18 key pushed, not yet applied: no second commit, waits for Flux, removes nothing" eval 'rc r8c 1 && has r8c "already holds PROVIDER_OVERLAY_PATH: $HZP; nothing to commit" && has r8c "does not hold PROVIDER_OVERLAY_PATH=$HZP after 2s" && [ "$(commits)" = 3 ] && [ ! -s "$T/r8c/log" ]'
rm "$T/r8c/lag"; run r8c
check "R18 run again once Flux applied it: completes" eval 'rc r8c 0 && [ "$(commits)" = 3 ]'
check "R18 the removals only" log_is r8c "$(deletes_of huawei)"
: > "$T/r8d/lag"; run r8d --timeout 2
check "R18 the file holds another pack's path: refused, no commit, nothing written or removed" eval 'rc r8d 1 && has r8d "holds PROVIDER_OVERLAY_PATH: $HWP, not $HZP" && [ "$(commits)" = 3 ] && [ ! -s "$T/r8d/log" ]'

# R9 a dry run in the state first boot.
region r9 hetzner; run r9 --dry-run
check "R9 dry run: exit 0, no write, nothing removed" eval 'rc r9 0 && [ ! -s "$T/r9/log" ] && [ ! -s "$T/r9/key" ]'
check "R9 dry run: prints the write" has r9 "dry run: would patch ConfigMap flux-system/sovereign-variables: PROVIDER_OVERLAY_PATH=$HZP"
check "R9 dry run: prints the wait" has r9 "would wait up to 10s until Kustomization flux-system/provider-pack has observed its generation, is Ready=True and its inventory holds HelmRelease $(printf '%s\n' "$HZ" | tr '\n' ' ')"
check "R9 dry run: prints each removal, of the other pack only" eval '[ "$(sed -n "s/^dry run: would remove HelmRelease \([^ ]*\) of pack .*/\1/p" "$T/r9/out")" = "$HW" ]'

# R11 a run stopped at a removal, then run again.
region r11 huawei; echo 2 > "$T/r11/fail-delete"; run r11
check "R11 stopped at the second removal: exit 1, says what was done" eval 'rc r11 1 && has r11 "could not remove" && has r11 "1 HelmRelease(s) of other packs removed"'
rm "$T/r11/fail-delete"; run r11
check "R11 run again: completes" eval 'rc r11 0 && has r11 "already gone"'
check "R11 each release removed once" log_is r11 "$(wrote_then "$HWP" hetzner)"

# R12 the default kubeconfig of the host.
region r12 hetzner
FAKE_STATE=$T/r12 PATH="$T/bin:$PATH" env -u KUBECONFIG bash "$script" --timeout 10 > "$T/r12/out" 2>&1; echo $? > "$T/r12/rc"
check "R12 KUBECONFIG not set, no context: refused before any kubectl call" eval 'rc r12 1 && has r12 "KUBECONFIG is not set" && [ ! -s "$T/r12/calls" ]'
FAKE_STATE=$T/r12 HOME=$T/home KUBECONFIG=$T/home/.kube/config PATH="$T/bin:$PATH" bash "$script" --timeout 10 > "$T/r12/out" 2>&1; echo $? > "$T/r12/rc"
check "R12 KUBECONFIG is the host's default file: refused before any kubectl call" eval 'rc r12 1 && has r12 "default kubeconfig of this host" && [ ! -s "$T/r12/calls" ]'
FAKE_STATE=$T/r12 PROVIDER_PACK_POLL_SECONDS=1 PATH="$T/bin:$PATH" env -u KUBECONFIG bash "$script" --timeout 10 --context region-x > "$T/r12/out" 2>&1; echo $? > "$T/r12/rc"
check "R12 a named context: runs, and every kubectl call names it" eval 'rc r12 0 && [ -s "$T/r12/calls" ] && [ -z "$(grep -v -- "--context region-x" "$T/r12/calls")" ]'

# R13 the key names another pack.
region r13 hetzner; echo "$HWP" > "$T/r13/key"; run r13
check "R13 key of another pack: refused, nothing written or removed" eval 'rc r13 1 && has r13 "PROVIDER_OVERLAY_PATH='\''$HWP'\'', not '\''$HZP'\''" && [ ! -s "$T/r13/log" ]'

# R14 another Kustomization still applies a release of the other pack (a kit behind CLD-144).
region r14 hetzner; pack_hrs huawei | ids > "$T/r14/applied"; run r14
check "R14 a release of the other pack still applied: refused, not removed" eval 'rc r14 1 && has r14 "is held in the inventory of a Kustomization of this region"'
check "R14 the key only" log_is r14 "patch configmap/sovereign-variables PROVIDER_OVERLAY_PATH=$HZP"

# R15 a region without provider-pack.
region r15 hetzner; echo absent > "$T/r15/pp"; run r15 --timeout 2
check "R15 no provider-pack: refused, nothing written or removed" eval 'rc r15 1 && has r15 "has no Kustomization flux-system/provider-pack" && [ ! -s "$T/r15/log" ]'

# R16 the state Git with --git-url of a repository that lacks the revision the GitRepository serves.
"$REAL_GIT" clone -q --bare "$W" "$T/other.git"
region r16 hetzner; for f in owner owner-spec fleet; do cp "$T/r8a/$f" "$T/r16/$f"; done
served=$("$REAL_GIT" --git-dir="$T/fleet.git" rev-parse main)
run r16 --git-url "$T/other.git"
check "R16 a URL of another repository: refused, nothing pushed" eval 'rc r16 1 && has r16 "does not hold the revision $served" && ! grep -q " push " "$T/r16/gitlog" && [ "$(commits)" = 3 ]'

# R17 the local pack, whose overlay lists no release, with releases of the other packs present.
region r17 local; run r17
check "R17 a pack without releases: the key is written, nothing removed, refused with a sentence" eval 'rc r17 1 && has r17 "the overlay of pack local lists no HelmRelease"'
check "R17 the key only" log_is r17 "patch configmap/sovereign-variables PROVIDER_OVERLAY_PATH=./clusters/_template/providers/local"

if [ "$fails" -eq 0 ]; then echo "test-migrate-sovereign-to-provider-pack: every check passed"; else echo "test-migrate-sovereign-to-provider-pack: $fails check(s) FAILED"; fi
[ "$fails" -eq 0 ]
