#!/usr/bin/env bash
# migrate-sovereign-to-provider-pack.sh - give one region of a live Sovereign the overlay of its
# provider pack, then remove the HelmReleases of the other clouds (CLD-145).
#
# Why. Since CLD-144 the kit lists no HelmRelease that belongs to one cloud: the Kustomization
# provider-pack (clusters/_template/root/base-primary/provider-pack.yaml) applies the overlay
# clusters/_template/providers/<pack> that the kit key PROVIDER_OVERLAY_PATH names, and fails
# closed while the key is empty. A Sovereign born before CLD-144 has no key: its provider-pack
# applies nothing, and it keeps the releases of BOTH clouds (the prune-disabled annotation kept
# them when the kit stopped listing them): its own, which must stay, and the other cloud's,
# suspended or rendering nothing. This script gives the region the key and removes the latter.
#
# Order is the safety; each step is read from the cluster, never assumed:
#   1. The cloud: PROVIDER of ConfigMap flux-system/sovereign-variables must name a pack of this
#      checkout (a folder of clusters/_template/providers with its overlay and the mark
#      overlay-check/). A key already set must name that same pack. Otherwise the script refuses,
#      says what it read, and writes and removes nothing. So does a region without provider-pack.
#   2. The key: PROVIDER_OVERLAY_PATH=./clusters/_template/providers/<pack>, written where the
#      region reads it (below).
#   3. The wait: until provider-pack has observed its generation, is Ready=True AND its inventory
#      holds every HelmRelease of the pack's overlay (a Ready Kustomization with an empty
#      inventory proves nothing). On a timeout the script stops and removes nothing.
#   4. The removal: every HelmRelease listed by the overlay of ANOTHER pack that exists, and only
#      when no Kustomization of the region holds it in its inventory (nothing applies it again,
#      and it is never one the overlay applied). A release of the region's own pack is never
#      removed; a pack whose overlay lists no release cannot prove step 3, so nothing is removed.
#
# Where the key is written. provider-pack substitutes the key from ConfigMap
# flux-system/sovereign-variables. That ConfigMap is in no branch of the catalog repository the
# Sovereign follows (neither the mothership's branch before the cutover nor its local mirror
# after it holds a file for it). It is in one of two places; the script reads which from the
# ConfigMap's own Flux label, prints the state it took, and writes there:
#   first boot  no label kustomize.toolkit.fluxcd.io/name: first boot created the ConfigMap with
#               kubectl and nothing reconciles it, so the key is added to it with kubectl patch.
#   Git         the label names the Kustomization that applies it (sovereign-region, once
#               sovereign-ops seed-repo has committed the region's root into the Sovereign's own
#               repository in its Gitea). A kubectl change would be undone at its next reconcile,
#               so the script clones that Kustomization's GitRepository, adds the key to the one
#               file under its path that holds the ConfigMap, commits, pushes, asks Flux to
#               reconcile the two objects and waits until the ConfigMap holds the key. The clone
#               must hold the revision the GitRepository serves (it is the same repository);
#               --git-url names a URL this host can reach when the in-cluster URL is not.
#
# Usage, once per region (each region is its own cluster), from a checkout of main:
#   export KUBECONFIG=<the kubeconfig of the region>
#   scripts/migrate-sovereign-to-provider-pack.sh [--dry-run] [--context NAME] [--git-url URL] [--timeout SECONDS]
#   scripts/migrate-sovereign-to-provider-pack.sh --self-test
# Without KUBECONFIG, or with the host's default kubeconfig, the script refuses unless --context
# names a context. --dry-run prints what a real run would write, wait for and remove, and changes
# nothing. A second run changes nothing and says so. A run stopped at any step may be run again.
# Exit 0: done or nothing to do; 1: refused or failed, with a sentence; 2: usage.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
packs_dir=$(cd "$here/.." && pwd)/clusters/_template/providers
dry=0 context="" git_url="" timeout=900 poll=${PROVIDER_PACK_POLL_SECONDS:-10}
usage() { echo "usage: $0 [--dry-run] [--context NAME] [--git-url URL] [--timeout SECONDS] | --self-test" >&2; exit 2; }
while [ $# -gt 0 ]; do
  case $1 in
    --dry-run) dry=1 ;;
    --context) [ $# -ge 2 ] || usage; context=$2; shift ;;
    --git-url) [ $# -ge 2 ] || usage; git_url=$2; shift ;;
    --timeout) [ $# -ge 2 ] || usage; timeout=$2; shift ;;
    --self-test) exec sh "$here/tests/test-migrate-sovereign-to-provider-pack.sh" ;;
    *) usage ;;
  esac
  shift
done
case $timeout in '' | *[!0-9]*) usage ;; esac

say() { printf '%s\n' "$*"; }
done_so_far="nothing was written or removed"
refuse() { printf 'refused: %s; %s\n' "$1" "$done_so_far" >&2; exit 1; }

kc=${KUBECONFIG:-}
if [ -z "$context" ] && { [ -z "$kc" ] || [ "$kc" = "$HOME/.kube/config" ] || [ "$kc" -ef "$HOME/.kube/config" ]; }; then
  printf 'refused: KUBECONFIG is %s, so kubectl would use the default kubeconfig of this host (%s), which may be another cluster: export KUBECONFIG=<the kubeconfig of the region>, or name a context with --context; nothing was read or changed\n' "${kc:-not set}" "$HOME/.kube/config" >&2
  exit 1
fi
k() { if [ -n "$context" ]; then kubectl --context "$context" "$@"; else kubectl "$@"; fi; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# kread <what> <kubectl arguments>: the output of one read, or a refusal that names it.
kread() { local what=$1; shift; k "$@" 2> "$work/err" || refuse "could not read $what: $(tr '\n' ' ' < "$work/err")"; }
KS=kustomizations.kustomize.toolkit.fluxcd.io HR=helmreleases.helm.toolkit.fluxcd.io
CM_FIELDS='jsonpath={.metadata.name}{"\n"}{.data.PROVIDER}{"\n"}{.data.PROVIDER_OVERLAY_PATH}{"\n"}{.metadata.labels.kustomize\.toolkit\.fluxcd\.io/name}{"\n"}{.metadata.labels.kustomize\.toolkit\.fluxcd\.io/namespace}{"\n"}'
read_cm() {
  kread "ConfigMap flux-system/sovereign-variables" -n flux-system get configmap sovereign-variables --ignore-not-found -o "$CM_FIELDS" > "$work/cm"
  { IFS= read -r cm_name; IFS= read -r provider; IFS= read -r key; IFS= read -r owner; IFS= read -r owner_ns; } < "$work/cm" || true
}
read_pp() {
  kread "Kustomization flux-system/provider-pack" -n flux-system get "$KS" provider-pack --ignore-not-found \
    -o 'jsonpath={.metadata.generation}{"\n"}{.status.observedGeneration}{"\n"}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{.status.conditions[?(@.type=="Ready")].message}{"\n"}' > "$work/pp"
  { IFS= read -r pp_gen; IFS= read -r pp_obs; IFS= read -r pp_ready; IFS= read -r pp_msg; } < "$work/pp" || true
  kread "the inventory of Kustomization flux-system/provider-pack" -n flux-system get "$KS" provider-pack --ignore-not-found \
    -o 'jsonpath={range .status.inventory.entries[*]}{.id}{"\n"}{end}' > "$work/inv"
  grep -Fvxf "$work/inv" "$work/own.ids" > "$work/missing" || true
}
# releases_of <pack>: namespace/name of every HelmRelease of a file the pack's overlay lists.
releases_of() {
  awk '/^resources:[ \t]*$/ { r = 1; next } r && /^[^ \t#-]/ { exit }
       r && /^[ \t]*-[ \t]+/ { sub(/^[ \t]*-[ \t]+/, ""); sub(/[ \t]+#.*$/, ""); gsub(/["\047]/, ""); print }' \
    "$packs_dir/$1/kustomization.yaml" > "$work/entries"
  while IFS= read -r entry; do
    [ -f "$packs_dir/$1/$entry" ] || refuse "the overlay of pack $1 lists $entry, which is not a file of this checkout"
    awk 'function out() { if (kind == "HelmRelease") print ns "/" name; kind = name = ns = ""; m = 0 }
         /^---/ { out(); next } /^kind:[ \t]*/ { kind = $2 } /^metadata:/ { m = 1; next } /^[^ \t#]/ { m = 0 }
         m && /^  name:/ { name = $2 } m && /^  namespace:/ { ns = $2 } END { out() }' "$packs_dir/$1/$entry"
  done < "$work/entries"
}

# 1. The cloud.
packs=""
for d in "$packs_dir"/*/; do
  [ -f "$d/kustomization.yaml" ] && [ -f "$d/overlay-check/kustomization.yaml" ] && packs="$packs $(basename "$d")"
done
packs=${packs# }
[ -n "$packs" ] || refuse "this checkout has no provider pack overlay under $packs_dir: run the script from a checkout of main that has CLD-144"
read_cm
[ -n "$cm_name" ] || refuse "the cloud of this region cannot be established: ConfigMap flux-system/sovereign-variables does not exist"
pack=""
for p in $packs; do [ "$p" = "$provider" ] && pack=$p; done
[ -n "$pack" ] || refuse "the cloud of this region cannot be established: ConfigMap flux-system/sovereign-variables holds PROVIDER='$provider', which names no provider pack of this checkout ($packs)"
want=./clusters/_template/providers/$pack
[ -z "$key" ] || [ "$key" = "$want" ] || refuse "ConfigMap flux-system/sovereign-variables holds PROVIDER='$provider' but PROVIDER_OVERLAY_PATH='$key', not '$want'; the script never overwrites that key"
kread "Kustomization flux-system/provider-pack" -n flux-system get "$KS" provider-pack --ignore-not-found -o 'jsonpath={.metadata.name}' > "$work/pp"
[ -s "$work/pp" ] || refuse "this region has no Kustomization flux-system/provider-pack: its root does not yet apply clusters/_template/root/base-primary/provider-pack.yaml (CLD-144)"
: > "$work/others"
for p in $packs; do
  releases_of "$p" > "$work/rel.raw"
  sort -u "$work/rel.raw" > "$work/rel.$p"
  [ "$p" = "$pack" ] || sed "s|^|$p |" "$work/rel.$p" >> "$work/others"
done
own=$work/rel.$pack
sed 's|^\(.*\)/\(.*\)$|\1_\2_helm.toolkit.fluxcd.io_HelmRelease|' "$own" > "$work/own.ids"
if awk '{ print $2 }' "$work/others" | grep -Fxqf - "$own"; then refuse "a HelmRelease of the overlay of $pack is also listed by the overlay of another pack"; fi
say "cloud: $pack (PROVIDER of ConfigMap flux-system/sovereign-variables); its overlay $want lists HelmRelease $(tr '\n' ' ' < "$own")"

# 2. The key.
wrote=0 removed=0
wait_for_key() { # the ConfigMap holds the key that the region's Git now holds
  local deadline=$(($(date +%s) + timeout))
  until read_cm && [ "$key" = "$want" ]; do
    [ "$(date +%s)" -lt "$deadline" ] || refuse "ConfigMap flux-system/sovereign-variables does not hold PROVIDER_OVERLAY_PATH=$want after ${timeout}s (it holds '$key'); run the script again when Flux has applied the commit"
    sleep "$poll"
  done
}
write_key_git() {
  local src_kind src_name src_ns src_path url branch revision sha f rel cur o o_ns o_kind o_name
  kread "Kustomization $owner_ns/$owner" -n "$owner_ns" get "$KS" "$owner" \
    -o 'jsonpath={.spec.sourceRef.kind}{"\n"}{.spec.sourceRef.name}{"\n"}{.spec.sourceRef.namespace}{"\n"}{.spec.path}{"\n"}' > "$work/owner"
  { IFS= read -r src_kind; IFS= read -r src_name; IFS= read -r src_ns; IFS= read -r src_path; } < "$work/owner" || true
  [ "$src_kind" = GitRepository ] || refuse "Kustomization $owner_ns/$owner reads a source of kind '$src_kind', not a GitRepository"
  src_ns=${src_ns:-$owner_ns}
  kread "GitRepository $src_ns/$src_name" -n "$src_ns" get gitrepositories.source.toolkit.fluxcd.io "$src_name" \
    -o 'jsonpath={.spec.url}{"\n"}{.spec.ref.branch}{"\n"}{.status.artifact.revision}{"\n"}' > "$work/src"
  { IFS= read -r url; IFS= read -r branch; IFS= read -r revision; } < "$work/src" || true
  [ -n "$branch" ] || refuse "GitRepository $src_ns/$src_name follows no branch, so the key cannot be pushed to it"
  sha=${revision##*[:/]}
  case $sha in '' | *[!0-9a-f]*) refuse "GitRepository $src_ns/$src_name serves no revision ('$revision')" ;; esac
  url=${git_url:-$url}
  git clone --quiet --single-branch --branch "$branch" -- "$url" "$work/repo" 2> "$work/err" ||
    refuse "could not clone $url (branch $branch): $(tr '\n' ' ' < "$work/err")give --git-url with a URL of that repository this host can reach"
  git -C "$work/repo" cat-file -e "$sha^{commit}" 2> /dev/null ||
    refuse "the repository at $url does not hold the revision $sha that GitRepository $src_ns/$src_name serves, so it is not the source of Kustomization $owner_ns/$owner; give --git-url of that repository"
  [ -d "$work/repo/${src_path#./}" ] || refuse "the path $src_path of Kustomization $owner_ns/$owner is not a folder of $url at $branch"
  find "$work/repo/${src_path#./}" -type f \( -name '*.yaml' -o -name '*.yml' \) | sort > "$work/yamls"
  : > "$work/files"
  while IFS= read -r f; do
    if awk '/^kind:[ \t]*ConfigMap[ \t]*$/ { c = 1 } /^  name:[ \t]*sovereign-variables[ \t]*$/ { n = 1 } END { exit !(c && n) }' "$f"; then
      say "${f#"$work/repo/"}" >> "$work/files"
    fi
  done < "$work/yamls"
  [ "$(wc -l < "$work/files")" -eq 1 ] || refuse "under $src_path of $url there must be one file of ConfigMap sovereign-variables, there are $(wc -l < "$work/files"): $(tr '\n' ' ' < "$work/files")"
  rel=$(cat "$work/files") f=$work/repo/$(cat "$work/files")
  cur=$(awk '/^data:/ { d = 1; next } d && /^[^ ]/ { exit } d && /^  PROVIDER_OVERLAY_PATH:/ { sub(/^  PROVIDER_OVERLAY_PATH:[ \t]*/, ""); gsub(/["\047]/, ""); print; exit }' "$f")
  if [ "$cur" = "$want" ]; then
    say "key: $rel of $url already holds PROVIDER_OVERLAY_PATH: $want; nothing to commit"
  elif [ -n "$cur" ]; then
    refuse "$rel of $url holds PROVIDER_OVERLAY_PATH: $cur, not $want; the script never overwrites that key"
  elif [ "$dry" = 1 ]; then
    say "dry run: would commit to $url branch $branch: the line 'PROVIDER_OVERLAY_PATH: $want' in data of $rel"
  else
    awk -v line="  PROVIDER_OVERLAY_PATH: $want" '{ print } /^data:[ \t]*$/ && !done { print line; done = 1 }' "$f" > "$work/new"
    [ "$(grep -c '^  PROVIDER_OVERLAY_PATH: ' "$work/new")" -eq 1 ] || refuse "$rel of $url has no block 'data:' to add the key to"
    cp "$work/new" "$f"
    git -C "$work/repo" add -- "$rel"
    git -C "$work/repo" commit --quiet -m "provider pack: PROVIDER_OVERLAY_PATH=$want in $rel (CLD-145)" 2> "$work/err" ||
      refuse "could not commit to the clone of $url: $(tr '\n' ' ' < "$work/err")"
    git -C "$work/repo" push --quiet origin "HEAD:refs/heads/$branch" 2> "$work/err" ||
      refuse "could not push to $url branch $branch: $(tr '\n' ' ' < "$work/err")"
    wrote=1 done_so_far="the key was pushed to $url; nothing was removed"
    say "wrote: PROVIDER_OVERLAY_PATH: $want in $rel, pushed to $url branch $branch"
    for o in "$src_ns gitrepositories.source.toolkit.fluxcd.io $src_name" "$owner_ns $KS $owner"; do
      read -r o_ns o_kind o_name <<< "$o"
      k -n "$o_ns" annotate --overwrite "$o_kind" "$o_name" "reconcile.fluxcd.io/requestedAt=$(date -u +%Y-%m-%dT%H:%M:%SZ)" > /dev/null 2>&1 ||
        say "note: could not ask Flux to reconcile $o_ns/$o_name now; it does so at its interval"
    done
  fi
  if [ "$dry" = 1 ]; then
    say "dry run: would wait up to ${timeout}s until ConfigMap flux-system/sovereign-variables holds PROVIDER_OVERLAY_PATH=$want"
  else
    wait_for_key
  fi
}
if [ "$key" = "$want" ]; then
  say "key: ConfigMap flux-system/sovereign-variables already holds PROVIDER_OVERLAY_PATH=$want; nothing to write"
elif [ -z "$owner" ]; then
  say "state: first boot (ConfigMap flux-system/sovereign-variables carries no Flux owner label, nothing reconciles it): the key is written into it with kubectl"
  if [ "$dry" = 1 ]; then
    say "dry run: would patch ConfigMap flux-system/sovereign-variables: PROVIDER_OVERLAY_PATH=$want"
  else
    k -n flux-system patch configmap sovereign-variables --type merge -p "{\"data\":{\"PROVIDER_OVERLAY_PATH\":\"$want\"}}" > /dev/null 2> "$work/err" ||
      refuse "could not patch ConfigMap flux-system/sovereign-variables: $(tr '\n' ' ' < "$work/err")"
    wrote=1 done_so_far="the key was written; nothing was removed"
    say "wrote: PROVIDER_OVERLAY_PATH=$want into ConfigMap flux-system/sovereign-variables"
  fi
else
  owner_ns=${owner_ns:-flux-system}
  say "state: Git (ConfigMap flux-system/sovereign-variables is applied by Kustomization $owner_ns/$owner, which would undo a kubectl change): the key is committed to its source"
  write_key_git
fi

# 3. The wait.
settled() { [ -n "$pp_gen" ] && [ "$pp_obs" = "$pp_gen" ] && [ "$pp_ready" = True ] && [ ! -s "$work/missing" ]; }
read_pp
if [ "$dry" = 1 ]; then
  say "dry run: would wait up to ${timeout}s until Kustomization flux-system/provider-pack has observed its generation, is Ready=True and its inventory holds HelmRelease $(tr '\n' ' ' < "$own")(now: Ready=${pp_ready:-unknown}, $(wc -l < "$work/missing") of them missing)"
else
  deadline=$(($(date +%s) + timeout))
  until settled; do
    [ "$(date +%s)" -lt "$deadline" ] || refuse "Kustomization flux-system/provider-pack is not Ready with the overlay applied after ${timeout}s: Ready=${pp_ready:-unknown} ('$pp_msg'), generation ${pp_gen:-none} observed ${pp_obs:-none}, $(wc -l < "$work/inv") inventory entries, missing $(tr '\n' ' ' < "$work/missing")"
    sleep "$poll"
    read_pp
  done
  say "overlay: Kustomization flux-system/provider-pack is Ready=True at generation $pp_gen and its inventory holds HelmRelease $(tr '\n' ' ' < "$own")"
fi

# 4. The removal.
kread "the HelmReleases of the region" get "$HR" -A -o 'jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}' > "$work/live"
kread "the inventories of the region's Kustomizations" get "$KS" -A -o 'jsonpath={range .items[*]}{range .status.inventory.entries[*]}{.id}{"\n"}{end}{end}' > "$work/applied"
: > "$work/remove"
while read -r p nsname; do
  if ! grep -Fxq "$nsname" "$work/live"; then say "HelmRelease $nsname of pack $p: already gone"; continue; fi
  grep -Fxq "${nsname%%/*}_${nsname#*/}_helm.toolkit.fluxcd.io_HelmRelease" "$work/applied" &&
    refuse "HelmRelease $nsname of pack $p is held in the inventory of a Kustomization of this region, which applies it; it is not removed"
  say "$p $nsname" >> "$work/remove"
done < "$work/others"
[ ! -s "$work/remove" ] || [ -s "$own" ] || refuse "the overlay of pack $pack lists no HelmRelease, so its inventory cannot show that it applied; the releases of the other packs are not removed"
while read -r p nsname; do
  if [ "$dry" = 1 ]; then say "dry run: would remove HelmRelease $nsname of pack $p"; continue; fi
  k -n "${nsname%%/*}" delete "$HR" "${nsname#*/}" --ignore-not-found "--timeout=${timeout}s" > /dev/null 2> "$work/err" ||
    refuse "could not remove HelmRelease $nsname: $(tr '\n' ' ' < "$work/err")run the script again"
  removed=$((removed + 1))
  done_so_far="the key is in place; $removed HelmRelease(s) of other packs removed"
  say "removed: HelmRelease $nsname of pack $p"
done < "$work/remove"
if [ "$dry" = 1 ]; then
  say "dry run: nothing was changed"
elif [ "$wrote" = 0 ] && [ "$removed" = 0 ]; then
  say "nothing changed: the key was already written and no HelmRelease of another pack was left"
else
  say "done: key written $([ "$wrote" = 1 ] && echo yes || echo no), $removed HelmRelease(s) of other packs removed"
fi
