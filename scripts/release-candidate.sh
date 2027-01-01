#!/usr/bin/env bash
# release-candidate.sh - cut, verify and prune release candidates.
#
# A candidate is the branch ref rc/<id> on origin. It points at one commit of main and
# carries no commit of its own. <id> is <UTC yyyymmddThhmmssZ>-<first 7 hex of the commit>,
# for example 20261120T060000Z-4be7a11. The tool never moves a ref that exists, and it
# writes no file into the working tree.
#
#   cut [--commit <sha> | --base <sha>] [--dry-run]
#     Without --commit the cut first makes the release writer's one commit on main through
#     tools/guards/cmd/release-cut batch: it refuses to start (exit 1, before it writes anything)
#     without all a whole cut needs (RC_REGISTRY, a signing key, the release guards, helm, cosign,
#     syft and the release writer's SSH signing key); it applies the held pins of
#     release/pending:pins.jsonl, releases the charts whose files changed after their version
#     and the charts a kit slot or the catalogue pins at a version the registry does not hold,
#     passes the release guards in a checkout of the commit BEFORE the first chart is published,
#     publishes and signs the charts, brings the commit to main and drops the pins it applied from release/pending. A rerun that finds a cut's
#     commit whose release is incomplete completes it. With nothing to write it makes no commit and
#     the cut takes that base of main itself, once the release guards passed on it. The commit carries
#     "Candidate-Cut: <time>", and a rerun takes that time again, so it names the same rc/<id>. A refusal of that step is exit 1;
#     the batch command names the line or the guard on stderr and nothing reaches main.
#     One guard builds the whole release of the commit and keeps nothing of it: a chart, an
#     image or a package that a release could not take refuses the cut, named.
#     The commit is made from ONE commit of main, --base or the head of main at the start, and main
#     goes on merging meanwhile: when it moved, the commit reaches it through a merge commit (the
#     join) and the candidate is still the commit the guards judged. What main merged behind the
#     base is for the next cut.
#     With --commit no commit is made: the commit given is cut, once it passed the same release
#     guards (CUT_GUARDS below) in a checkout of it, before the coherence check copies an image.
#     A guard that refuses and one that could not run (a commit older than what a guard calls)
#     are both exit 1, and the guard is named on stderr. A dry run runs them too.
#     Either way each image of ours that a chart of products/ names and no workflow here builds
#     is named by the digest that tools/guards/cmd/release-cut/product-images.txt lists, or the cut
#     is refused (exit 1); a cut that is no dry run signs it by that digest (release-cut product-images).
#     Either way a commit whose node content is not pinned (or half pinned) while a provider's
#     profile needs it is refused (exit 1), named with the build that fills the pin.
#     Then it runs scripts/check-train-coherent.sh in a checkout of the
#     commit, then scripts/check-chart-content-after-version.py (the copy beside this tool)
#     on the history of the commit. Compares the upstream version of each kernel component
#     with the newest earlier candidate. Creates and pushes rc/<id>. With --dry-run it pushes
#     and publishes nothing: the commit of the cut is made and judged but not pushed. Each pin
#     whose chart it would not publish is read, and one the registry lacks is refused (exit 1);
#     scripts/check-train-coherent.sh runs before the push without the registry and the origin,
#     and whole once the commit is pushed; that whole run first copies to the origin the
#     first-party images the commit pins and the origin lacks (skopeo on PATH, ORIGIN_USER and
#     ORIGIN_TOKEN), and a copy that fails is exit 1 with the registry's words. A dry run signs nothing, so it needs
#     none of the signing key, its password, keyless signing, the release writer's SSH key,
#     cosign, syft or a git identity; with RC_REGISTRY it reads the published versions for
#     real and says each version it would publish and sign, and that the cut's commit is not
#     signed and the start check (a signed scratch commit, a probe push) does not run.
#     Exit 0: created (or, with --dry-run, would be created); <id> is the only line on stdout.
#     Exit 1: the pins are not coherent (the coherence output names the pin), or the commit
#             of the cut was refused (a line of release/pending that is not a version, no pinned
#             node content where a provider needs it, or a release guard that failed on it).
#     Exit 2: more than one kernel component moved (named on stderr), unless one accepted
#             decision record of docs/adr allows exactly that transition (ADR-0040, asked
#             through tools/guards/cmd/kernel-exception, which names the record or the reason).
#     Exit 3: the ref rc/<id> exists.
#     Exit 4: the tool could not run (argument, commit not on origin/main, unreadable
#             input, a shallow history, failed fetch or push), or a kernel chart at the
#             commit has a file:// dependency that is not a library chart of this
#             repository (the chart and the dependency are named on stderr): its version
#             cannot be read, and a local path may not hide an upstream move.
#     Exit 5: the pins could not all be measured: the coherence script exited 2 (CANNOT
#             READ, e.g. a registry lookup that failed after its retries). Nothing was found
#             incoherent; no ref is created; cut again (#7922).
#     Exit 6: a chart's files changed after its version was last set, so the published
#             version its pin names lacks them (the bp-harbor 1.2.55 shape, #7922). Each
#             chart is named on stderr with its version and the later commits. A release
#             still running: cut again after it lands. An exemption is an entry of
#             scripts/chart-content-after-version.allow at the commit.
#   verify <id>
#     Exit 0: the ref exists, its commit ends <id> and is an ancestor of origin/main, and
#     scripts/check-train-coherent.sh and scripts/check-chart-content-after-version.py exit 0
#     there; the commit is the only line on stdout.
#     Exit 1: anything else (a coherence exit 2 is said as "could not be measured").
#   prune [--dry-run]
#     Deletes the candidate refs that no gate record names, keeping the newest ten. A gate
#     record is a file docs/ledger/acceptance/*.json on origin/main; it names a candidate by
#     candidate.id. Prints each deleted id. Exit 0: done. Exit 4: could not run.
#
# Kernel components and where their upstream version is read at a commit:
#   k3s: the default of variable "k3s_version" in infra/providers/*/variables.tf
#   cilium flux crossplane openbao kyverno cnpg keycloak cert-manager:
#     name=version of each dependencies[*] in platform/<component>/chart/Chart.yaml whose
#     repository is not a file:// path. A file:// dependency is first-party, not upstream:
#     at the commit cut it must resolve to a chart of this repository whose Chart.yaml says
#     type: library (exit 4 otherwise). It is no part of the version, so a library
#     dependency that appears or goes between two candidates is no move.
#
# The workflow .github/workflows/cut-release-candidate.yaml sets two variables for the cut:
#   RC_REGISTRY       the registry the cut releases charts to (oci://ghcr.io/<org>); unset,
#                     a cut without --commit and without --dry-run refuses to start (exit 1).
#   RC_SIGN_KEY       the release key the charts are signed with besides keyless signing; a
#                     dry run does not use it.
#
# Three variables exist only for scripts/test-release-candidate.sh. No workflow sets them.
#   RC_COHERENCE_CMD  replaces the coherence command; it runs with bash -c in the checkout.
#                     It does not replace scripts/check-chart-content-after-version.py.
#   RC_CUT_TIME       fixes the time part of <id> (yyyymmddThhmmssZ).
#   RC_CUT_GUARDS     replaces the release guards of the cut's commit, made or given (one a
#                     line; empty: none, which only a dry run without --commit accepts).
set -euo pipefail

KERNEL_CHARTS="cilium flux crossplane openbao kyverno cnpg keycloak cert-manager"
ID_RE='^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$'
KEEP=10

say() { echo "release-candidate: $*" >&2; }
die() { say "$*"; exit 4; }

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(git rev-parse --show-toplevel 2>/dev/null)" || die "not inside a Git checkout"
cd "$ROOT"

TMP=""
cleanup() {
  if [ -n "$TMP" ]; then
    if [ -d "$TMP/tree" ]; then git worktree remove --force "$TMP/tree" >/dev/null 2>&1 || true; fi
    rm -rf "$TMP"
    git worktree prune >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

# Without git's background maintenance: its worktree prune, still running after the fetch, can
# delete the entry of the work tree that the cut or the coherence check adds next.
fetch() {
  git -c maintenance.auto=false fetch --quiet --prune origin '+refs/heads/main:refs/remotes/origin/main' \
    '+refs/heads/rc/*:refs/remotes/origin/rc/*' \
    '+refs/heads/release/pending*:refs/remotes/origin/release/pending*' # the held pins (release-cut images)
}

# Candidate ids known on origin, oldest first. Refs under rc/ of another shape are ignored.
candidates() {
  git for-each-ref --format='%(refname:strip=4)' refs/remotes/origin/rc/ | { grep -E "$ID_RE" || true; } | sort
}

# coherence <sha> [1]: run the coherence command in a checkout of <sha> and return its exit code.
# With 1 its check 5 first copies to the origin the first-party images the commit pins and the
# origin lacks (ORIGIN_COPY_MISSING of scripts/check-train-coherent.sh; a commit older than that
# variable ignores it). Only a cut that is no dry run asks for it; every other call sets 0, so an
# inherited value writes nothing.
# COHERENCE_RAN is 0 when the command could not be started at all.
COHERENCE_RAN=0
coherence() {
  local rc=0 copy="${2:-0}"
  COHERENCE_RAN=0
  TMP="$(mktemp -d)"
  git worktree add --quiet --detach "$TMP/tree" "$1" >&2 || return 1
  if [ -n "${RC_COHERENCE_CMD:-}" ]; then
    COHERENCE_RAN=1
    (cd "$TMP/tree" && ORIGIN_COPY_MISSING="$copy" bash -c "$RC_COHERENCE_CMD") >&2 || rc=$?
  elif [ -f "$TMP/tree/scripts/check-train-coherent.sh" ]; then
    COHERENCE_RAN=1
    (cd "$TMP/tree" && ORIGIN_COPY_MISSING="$copy" bash scripts/check-train-coherent.sh) >&2 || rc=$?
  else
    say "scripts/check-train-coherent.sh does not exist at $1"
    rc=1
  fi
  cleanup
  TMP=""
  return "$rc"
}

# content_after_version <sha>: scripts/check-chart-content-after-version.py, beside this tool,
# on the history of <sha> in this clone. Exit 0: every chart's files are in the version it
# carries; 1: a chart is named (its output goes to stderr); 2: it could not judge.
content_after_version() {
  local rc=0
  python3 "$HERE/check-chart-content-after-version.py" "$1" >&2 || rc=$?
  return "$rc"
}

# kernel <sha>: one line per kernel component, "<component> <version> [<name>=<version>@<file://
# path>...]": <version> lists the dependencies that are not file:// paths ("-" when unreadable
# or none); each file:// dependency follows as a field of its own, which the comparison of
# cmd_cut does not read.
kernel() {
  python3 - "$1" "$KERNEL_CHARTS" <<'PY'
import re, subprocess, sys
import yaml
sha, charts = sys.argv[1], sys.argv[2].split()
def show(path):
    r = subprocess.run(["git", "show", f"{sha}:{path}"], capture_output=True, text=True)
    return r.stdout if r.returncode == 0 else None
files = subprocess.run(["git", "ls-tree", "-r", "--name-only", sha, "--", "infra/providers"],
                       capture_output=True, text=True, check=True).stdout.split()
k3s = set()
for f in files:
    if re.fullmatch(r"infra/providers/[^/]+/variables\.tf", f):
        m = re.search(r'(?ms)^variable "k3s_version" \{\n(.*?)^\}', show(f) or "")
        d = re.search(r'(?m)^\s*default\s*=\s*"([^"]+)"', m.group(1)) if m else None
        if d:
            k3s.add(d.group(1))
print("k3s", ",".join(sorted(k3s)) or "-")
for c in charts:
    text, deps = show(f"platform/{c}/chart/Chart.yaml"), []
    try:
        doc = yaml.safe_load(text) if text else None
        deps = sorted((str(d.get("repository") or "").startswith("file://"), f"{d['name']}={d['version']}", str(d.get("repository"))) for d in (doc or {}).get("dependencies") or [])
    except (yaml.YAMLError, KeyError, TypeError, AttributeError):
        deps = []
    print(c, ",".join(v for local, v, r in deps if not local) or "-", *(f"{v}@{r}" for local, v, r in deps if local))
PY
}

# inrepo <path>: <path> without its "." and ".." parts; fails when it climbs out of the repository.
inrepo() {
  local p parts out=()
  IFS=/ read -r -a parts <<< "$1"
  for p in "${parts[@]}"; do
    case "$p" in
      "" | .) ;;
      ..) [ "${#out[@]}" -gt 0 ] || return 1; unset 'out[${#out[@]}-1]' ;;
      *) out+=("$p") ;;
    esac
  done
  (IFS=/; printf '%s\n' "${out[*]}")
}

# libraries <sha>: reads the lines of kernel <sha> on stdin. A file:// dependency of a kernel
# chart is no upstream version, so it may only be a library chart of this repository at <sha>
# (an application chart or a missing path could hide an upstream move). Names each other one
# on stderr; returns 1 when there is one.
libraries() {
  local f c x rel lib why bad=0
  while read -r -a f; do
    c="${f[0]:-}"
    for x in "${f[@]:2}"; do
      rel="${x#*@file://}" why=""
      if [ "${rel#/}" != "$rel" ]; then why="an absolute path is not in this repository"
      elif ! lib="$(inrepo "platform/$c/chart/$rel")"; then why="the path leaves this repository"
      elif ! git cat-file -e "$1:$lib/Chart.yaml" 2>/dev/null; then why="$lib/Chart.yaml does not exist at $1"
      elif ! git show "$1:$lib/Chart.yaml" | grep -E -q "^type:[[:space:]]*[\"']?library[\"']?[[:space:]]*(#.*)?$"; then
        why="$lib/Chart.yaml does not say type: library at $1"
      fi
      if [ -n "$why" ]; then
        say "kernel chart platform/$c/chart: the dependency ${x%%@*} (file://$rel) is not a library chart of this repository: $why"
        bad=1
      fi
    done
  done
  return "$bad"
}

# release_cut <args...>: tools/guards/cmd/release-cut, beside this tool; 2 when it does not build.
release_cut() {
  local bin rc=0
  # Built, not `go run`: go run turns every exit of the program into 1.
  bin="$(mktemp -d)"
  (cd "$HERE/../tools/guards" && go build -o "$bin/release-cut" ./cmd/release-cut) >&2 || rc=2
  [ "$rc" -ne 0 ] || "$bin/release-cut" "$@" || rc=$?
  rm -rf "$bin"
  return "$rc"
}

# guard_args: GUARD_ARGS, one -guard for each release guard. The one list of every cut: batch
# gives it to the commit it makes, guards to a commit given with --commit.
guard_args() {
  local g
  GUARD_ARGS=()
  while IFS= read -r g; do [ -z "$g" ] || GUARD_ARGS+=(-guard "$g"); done <<< "${RC_CUT_GUARDS-$CUT_GUARDS}"
}

# batch <time> <dry> [<base>]: the release writer's one commit on main (tools/guards/cmd/release-cut batch,
# beside this tool): its commit is the only line on stdout. Its exit: 0 made (or nothing to
# write), 1 refused, 2 could not run.
batch() {
  local args=(batch -repo "$ROOT" -time "$1" -content-check "$HERE/check-chart-content-after-version.py")
  [ "$2" -eq 0 ] || args+=(-dry-run)
  [ -z "${3:-}" ] || args+=(-base "$3")
  [ -z "${RC_REGISTRY:-}" ] || args+=(-registry "$RC_REGISTRY" -sign-key "${RC_SIGN_KEY:-}")
  guard_args
  release_cut "${args[@]}" "${GUARD_ARGS[@]}"
}

# node_content <commit>: the node content of a commit given with --commit (batch judges its own):
# its pin is whole, and no file it is built from changed after the commit it was built from.
node_content() { release_cut node-content -repo "$ROOT" -commit "$1"; }

# guards <commit>: the release guards on a commit given with --commit (batch runs them itself).
guards() {
  guard_args
  release_cut guards -repo "$ROOT" -commit "$1" "${GUARD_ARGS[@]}"
}

# The release guards the cut's commit passes in a checkout of it BEFORE its first chart is
# published, one a line, the quick ones first: a failing one refuses the cut, nothing is published
# and nothing reaches main. None may ask the registry for a chart this cut publishes.
# The one with --before-publish is the whole release builder (FND-652), the program the stage job of
# the release train runs after the cut: every chart, image and package of the release is resolved,
# and one that is absent or could not be read refuses the cut, named in the builder's words with the
# chart that names it. CUT_PUBLISHES names the charts of this cut: their files are taken from the
# commit, and only their digest, which exists after the publish, is said to be not judged. It adds
# at most 15 minutes to a cut: 14 min 11 s measured on a build host with all 101 charts built from
# their files (6.7 s a chart; 223 images asked in 172 s), and a cut builds only those it publishes.
# GOTOOLCHAIN=auto: the callers set up the Go of tools/guards, and sovereign-ops names a newer one.
# shellcheck disable=SC2016
CUT_GUARDS='cd tools/guards && go run ./cmd/sovereign-ops-pin
cd tools/guards && go run ./cmd/release-cut images >&2
cd tools/guards && go run ./cmd/release-cut product-images >&2
cd tools/guards && go run ./cmd/release-push
bash scripts/check-train-coherent.sh --no-ghcr --no-fetch >&2
cd core/cmd/sovereign-ops && GOTOOLCHAIN=auto CGO_ENABLED=0 go run . release-build --repo ../../.. --commit "$CUT_COMMIT" --version 0.0.0 --before-publish "$CUT_PUBLISHES" >&2
KIT_RENDER_DIR="$(mktemp -d)" bash scripts/check-freshprov-image-registry.sh --list-images >/dev/null
python3 scripts/check-release-lockstep-writer.py --scratch-dir "$(mktemp -d)"'

cmd_cut() {
  local commit="" base="" dry=0 sha t id prev rc moved n old new cut pushed=1 bin why
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --commit) [ "$#" -ge 2 ] || die "--commit needs a value"; commit="$2"; shift 2 ;;
      --base) [ "$#" -ge 2 ] || die "--base needs a value"; base="$2"; shift 2 ;;
      --dry-run) dry=1; shift ;;
      *) die "unknown argument to cut: $1" ;;
    esac
  done
  [ -z "$commit" ] || [ -z "$base" ] || die "--commit cuts a commit as it is, --base makes the cut's commit on it: give one"
  t="${RC_CUT_TIME:-$(date -u +%Y%m%dT%H%M%SZ)}"
  [[ "$t" =~ ^[0-9]{8}T[0-9]{6}Z$ ]] || die "the time $t is not yyyymmddThhmmssZ"
  fetch || die "git fetch origin failed"
  if [ -n "$commit" ]; then
    sha="$(git rev-parse --verify --quiet "${commit}^{commit}")" || die "cannot resolve $commit"
    rc=0; node_content "$sha" || rc=$?
    if [ "$rc" -eq 1 ]; then say "refused: the node content of $sha (named above); nothing was cut"; exit 1; fi
    [ "$rc" -eq 0 ] || die "the node content of $sha could not be judged (exit $rc)"
  else
    rc=0; sha="$(batch "$t" "$dry" "$base")" || rc=$?
    if [ "$rc" -eq 1 ]; then say "refused: the cut's commit (named above); nothing reached main"; exit 1; fi
    [ "$rc" -eq 0 ] || die "the cut's commit could not be made (release-cut batch exit $rc)"
    fetch || die "git fetch origin failed"
  fi
  if ! git merge-base --is-ancestor "$sha" refs/remotes/origin/main; then
    if [ -n "$commit" ] || [ "$dry" -eq 0 ]; then die "commit $sha is not on origin/main"; fi
    pushed=0
  fi
  # Before the coherence check, which copies absent images to the origin, and before rc/<id>.
  if [ -n "$commit" ]; then
    rc=0; guards "$sha" || rc=$?
    if [ "$rc" -eq 1 ]; then say "refused: a release guard on $sha (named above); nothing was cut"; exit 1; fi
    [ "$rc" -eq 0 ] || die "the release guards could not run on $sha (exit $rc)"
  fi
  # The products' images that another build made, each signed by its listed digest (product-images).
  if [ "$dry" -eq 0 ]; then
    rc=0; release_cut product-images -repo "$ROOT" -commit "$sha" -sign -sign-key "${RC_SIGN_KEY:-}" >&2 || rc=$?
    if [ "$rc" -eq 1 ]; then say "refused: a product image of $sha (named above); no candidate was made"; exit 1; fi
    [ "$rc" -eq 0 ] || die "the product images of $sha could not be signed (exit $rc)"
  fi
  # A commit of the cut carries its time; a rerun after a lost step gets the same id.
  cut="$(git log -1 --format='%(trailers:key=Candidate-Cut,valueonly)' "$sha")"
  cut="${cut%%$'\n'*}"
  if [[ "$cut" =~ ^[0-9]{8}T[0-9]{6}Z$ ]]; then t="$cut"; fi
  id="$t-${sha:0:7}"
  say "candidate rc/$id at commit $sha"

  rc=0
  if [ "$pushed" -eq 0 ]; then
    say "dry run: the commit of the cut is not pushed, so the versions it would publish are not in the registry: each chart pin it does not publish was read above; the coherence checks that read the registry and the origin run when it is pushed"
  else
    coherence "$sha" "$((1 - dry))" || rc=$?
    [ "$COHERENCE_RAN" -eq 1 ] || die "the coherence command could not run at $sha"
  fi
  if [ "$rc" -eq 2 ]; then
    say "refused: the pins at $sha could not all be measured (coherence exit 2, CANNOT READ): not a missing or incoherent pin; nothing was cut; cut again"
    exit 5
  fi
  if [ "$rc" -ne 0 ]; then say "refused: the pins at $sha are not coherent (exit $rc)"; exit 1; fi
  rc=0; content_after_version "$sha" || rc=$?
  if [ "$rc" -eq 1 ]; then
    say "refused: a chart's files at $sha changed after its version was set, so the published version lacks them (named above)"
    exit 6
  fi
  [ "$rc" -eq 0 ] || die "the chart history at $sha could not be judged (exit $rc)"

  new="$(kernel "$sha")" || die "cannot read the kernel versions at $sha"
  printf '%s\n' "$new" | libraries "$sha" \
    || die "refused: a kernel chart at $sha has a file:// dependency that is not a library chart of this repository (named above)"
  if printf '%s\n' "$new" | awk '$2 == "-" {print; n++} END {exit n == 0}' >&2; then die "the kernel version above cannot be read at $sha"; fi
  prev="$(candidates | { grep -v -x -F "$id" || true; } | tail -n 1)"
  if [ -z "$prev" ]; then
    say "no earlier candidate: nothing to compare the kernel versions with"
  else
    old="$(kernel "refs/remotes/origin/rc/$prev")" || die "cannot read the kernel versions of rc/$prev"
    moved="$(awk 'NR == FNR {v[$1] = $2; next} v[$1] != $2 {print $1 " (" v[$1] " -> " $2 ")"}' \
      <(printf '%s\n' "$old") <(printf '%s\n' "$new"))"
    n="$(printf '%s' "$moved" | grep -c . || true)"
    if [ "$n" -gt 1 ]; then
      # One accepted decision record at the commit may allow exactly this transition (ADR-0040).
      bin="$(mktemp -d)"; rc=0; why=""
      (cd "$HERE/../tools/guards" && go build -o "$bin/kernel-exception" ./cmd/kernel-exception) >&2 || rc=2
      [ "$rc" -ne 0 ] || why="$(printf '%s\n' "$moved" | "$bin/kernel-exception" -root "$ROOT" -rev "$sha" -after "rc/$prev")" || rc=$?
      rm -rf "$bin"
      if [ "$rc" -ne 0 ]; then
        say "refused: $n kernel components moved since rc/$prev, at most one may:"
        printf '%s\n' "$moved" | sed 's/^/  /' >&2
        [ -z "$why" ] || printf '%s\n' "$why" | sed 's/^/  /' >&2
        exit 2
      fi
      say "$why"
    fi
    say "kernel components moved since rc/$prev: ${moved:-none}"
  fi

  rc=0; git ls-remote --exit-code origin "refs/heads/rc/$id" >/dev/null || rc=$?
  if [ "$rc" -eq 0 ]; then say "refused: rc/$id exists"; exit 3; fi
  [ "$rc" -eq 2 ] || die "cannot read the refs of origin"
  if [ "$dry" -eq 1 ]; then
    say "dry run: rc/$id would point at $sha; nothing pushed"
  else
    git push --quiet --force-with-lease="refs/heads/rc/$id:" origin "$sha:refs/heads/rc/$id" >&2 \
      || die "the push of rc/$id was refused"
    say "created rc/$id"
  fi
  echo "$id"
}

cmd_verify() {
  local id="${1:-}" sha rc
  [ "$#" -eq 1 ] || { say "usage: verify <id>"; exit 1; }
  [[ "$id" =~ $ID_RE ]] || { say "not a candidate identifier: $id"; exit 1; }
  fetch || { say "git fetch origin failed"; exit 1; }
  sha="$(git rev-parse --verify --quiet "refs/remotes/origin/rc/$id^{commit}")" \
    || { say "rc/$id does not exist"; exit 1; }
  [ "${sha:0:7}" = "${id##*-}" ] || { say "rc/$id points at $sha, which does not end the id"; exit 1; }
  git merge-base --is-ancestor "$sha" refs/remotes/origin/main \
    || { say "rc/$id points at $sha, which is not on origin/main"; exit 1; }
  rc=0; coherence "$sha" || rc=$?
  [ "$rc" -ne 2 ] || { say "the pins at $sha could not all be measured (coherence exit 2, CANNOT READ); verify again"; exit 1; }
  [ "$rc" -eq 0 ] || { say "the pins at $sha are not coherent (exit $rc)"; exit 1; }
  rc=0; content_after_version "$sha" || rc=$?
  [ "$rc" -ne 1 ] || { say "a chart's files at $sha changed after its version was set, so the published version lacks them (named above)"; exit 1; }
  [ "$rc" -eq 0 ] || { say "the chart history at $sha could not be judged (exit $rc)"; exit 1; }
  say "rc/$id verified"
  echo "$sha"
}

cmd_prune() {
  local dry=0 named all keep x
  case "${1:-}" in
    "") ;;
    --dry-run) dry=1 ;;
    *) die "unknown argument to prune: $1" ;;
  esac
  fetch || die "git fetch origin failed"
  named="$(python3 - <<'PY'
import json, subprocess, sys
ref, top = "refs/remotes/origin/main", "docs/ledger/acceptance/"
names = subprocess.run(["git", "ls-tree", "--name-only", ref, top], capture_output=True, text=True, check=True).stdout.split()
for f in names:
    if f.endswith(".json"):
        try:
            rec = json.loads(subprocess.run(["git", "show", f"{ref}:{f}"], capture_output=True, text=True, check=True).stdout)
        except (json.JSONDecodeError, subprocess.CalledProcessError):
            sys.exit(f"release-candidate: cannot read the gate record {f}")
        cand = rec.get("candidate") if isinstance(rec, dict) else None
        if isinstance(cand, dict) and cand.get("id"):
            print(cand["id"])
PY
)" || die "refused to prune: a gate record cannot be read"
  all="$(candidates)"
  keep="$(printf '%s\n' "$all" | tail -n "$KEEP")"
  for x in $all; do
    if printf '%s\n' "$keep" "$named" | grep -x -F -c "$x" >/dev/null; then continue; fi
    if [ "$dry" -eq 1 ]; then
      say "dry run: would delete rc/$x"
    else
      git push --quiet origin --delete "refs/heads/rc/$x" >&2 || die "the deletion of rc/$x was refused"
      say "deleted rc/$x"
    fi
    echo "$x"
  done
}

case "${1:-}" in
  cut) shift; cmd_cut "$@" ;;
  verify) shift; cmd_verify "$@" ;;
  prune) shift; cmd_prune "$@" ;;
  -h|--help) sed -n '2,/^# Kernel components/{/^# Kernel components/!p}' "$0" ;;
  *) say "usage: release-candidate.sh cut [--commit <sha> | --base <sha>] [--dry-run] | verify <id> | prune [--dry-run]"; exit 4 ;;
esac
