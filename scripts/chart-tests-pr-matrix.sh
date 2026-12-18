#!/usr/bin/env bash
# chart-tests-pr-matrix.sh — which charts must run chart/tests/*.sh on THIS PR.
#
# WHY THIS IS A SCRIPT AND NOT INLINE YAML — Refs #6235
# ------------------------------------------------------
# `.github/workflows/chart-tests-pr.yaml` used to compute its matrix inline, and
# its trigger was `platform/*/chart/tests/**` ONLY. A PR that changed chart
# TEMPLATES without touching a test file therefore ran no chart suite at PR
# time: the gate could not fire on the change it exists to gate, which is the
# same class as the fail-open predicate that motivated #6235. The trigger now
# mirrors blueprint-release.yaml (`platform/*/chart/**`, `products/*/chart/**`),
# so the PR gate covers exactly the edits the post-merge gate covers.
#
# Widening the trigger alone would have multiplied CI load: the deploy-bots bump
# `products/catalyst/chart/Chart.yaml` on essentially every PR (41 open PRs carry
# the umbrella at the time of writing), so `products/*/chart/**` would fire the
# 10-script catalyst suite on all of them for a change that cannot alter a
# render. So a chart is dropped from the matrix when its ONLY changed file is
# `chart/Chart.yaml` AND that file's diff touches nothing but `version:` /
# `appVersion:` — which is exactly and only what `scripts/bump-chart-version.sh`
# writes. Any other Chart.yaml edit (a dependency pin, a rename, an annotation)
# keeps the chart in the matrix.
#
# A chart test can also read a file outside its chart (a Go constant the chart
# must agree with). SOV-270 (#10835) moved such constants into
# core/controllers/pkg/mailsettings and changed no file of the catalyst chart,
# so its pull request never ran the catalyst suite and main went red. So a
# changed file outside every chart directory also selects each chart whose
# tests/*.sh names that file's repo path. The path must have two segments at
# least and stand whole on a line that is not a comment: `"$REPO/core/x.go"`
# names core/x.go, `core/x.go.golden` does not, and neither does a top-level
# README.md inside platform/a/README.md. A test that builds the path in two
# parts names it too, when its code names the folder (two segments at least)
# and the file name whole: vars="$repo/tests/fixtures/variables" then
# "$vars/today.env". A plain substring match let one edit of docs/RUNBOOKS.md
# run some 39 suites through the comment line 3 of their
# function-test-render.sh, platform/bge among them. A false match still only
# runs a suite more, never one less.
#
# Living in a script rather than in a `run:` block is what makes the predicate
# testable: `--self-test` builds real git fixtures and asserts the three cases
# against THIS code, not against a re-implementation of it.
#
# Usage:
#   chart-tests-pr-matrix.sh --base <ref-or-sha> [--head <ref-or-sha>] [--root <dir>]
#   chart-tests-pr-matrix.sh --self-test
#
# Prints the GitHub Actions matrix JSON on stdout, e.g.
#   {"include":[{"path":"platform/gitea"}]}
# Exit: 0 = computed (possibly empty), 2 = usage/setup error.

set -euo pipefail

BASE=""
HEAD_REF="HEAD"
ROOT="${ROOT:-.}"
SELF_TEST=0

while [ $# -gt 0 ]; do
  case "$1" in
    --base)      BASE="$2"; shift 2 ;;
    --head)      HEAD_REF="$2"; shift 2 ;;
    --root)      ROOT="$2"; shift 2 ;;
    --self-test) SELF_TEST=1; shift ;;
    *) echo "Unknown arg: $1" >&2
       echo "Usage: $0 --base <ref> [--head <ref>] [--root <dir>] | $0 --self-test" >&2
       exit 2 ;;
  esac
done

# ── The predicates, factored out so --self-test exercises the SAME code the
#    real run uses. A self-test over a re-implementation proves nothing.

# changed_chart_files <root> <base> <head> — PR-owned changes under a chart dir.
#
# NOTE: `git diff --name-only ... | grep -E ...` and NOT `grep -qE`. Refs #6235:
# `grep -q` exits on the first match and SIGPIPEs the producer, which under
# `set -o pipefail` reports a FOUND match as non-zero. `grep -E` without `-q`
# reads to EOF, so the producer always finishes.
changed_chart_files() {
  local root="$1" base="$2" head="$3"
  git -C "$root" diff --name-only "${base}...${head}" \
    | grep -E '^(platform|products)/[^/]+/chart/' || true
}

# version_only_chart_yaml <root> <base> <head> <path> — is this Chart.yaml diff
# nothing but a version bump? Content lines only: the +++/--- headers and the
# @@ hunk markers are not content, and a rename/mode change is not either.
version_only_chart_yaml() {
  local root="$1" base="$2" head="$3" path="$4" line
  local saw=0
  while IFS= read -r line; do
    case "$line" in
      '+++'*|'---'*) continue ;;
      '+'*|'-'*)
        saw=1
        # strip the leading +/- then require the key to be version/appVersion
        case "${line#?}" in
          version:*|appVersion:*) ;;
          *) return 1 ;;
        esac
        ;;
    esac
  done < <(git -C "$root" diff -U0 "${base}...${head}" -- "$path")
  [ "$saw" -eq 1 ]
}

# named_by_tests <root> <base> <head> — the charts (platform/x, products/y)
# whose tests/*.sh name a changed file that lies outside every chart directory
# and has two path segments at least. One awk over all suites. A line that is a
# comment (first non-blank character `#`) names nothing. A name counts only
# whole: the character before it is none or one outside [A-Za-z0-9._-] (so `/`
# may precede, as in "$REPO/core/x.go"), the character after it none or one
# outside [A-Za-z0-9._/-]. A test names a file when its code names the whole
# path, or names the file's folder (two segments at least; `/` may follow it)
# and, on any code line, the file's name: vars="$repo/tests/fixtures/variables"
# then "$vars/today.env" names tests/fixtures/variables/today.env. The tests
# read are those of <root>'s work tree, which is <head> in the workflow and in
# --self-test.
named_by_tests() {
  local root="$1" base="$2" head="$3" pats
  pats="$(git -C "$root" diff --name-only "${base}...${head}" \
    | grep -v -E '^(platform|products)/[^/]+/chart/' | grep -F / || true)"
  [ -n "$pats" ] || return 0
  ( cd "$root" || exit 0
    shopt -s nullglob
    set -- platform/*/chart/tests/*.sh products/*/chart/tests/*.sh
    [ "$#" -gt 0 ] || exit 0
    PATS="$pats" awk '
      function whole(line, t, notafter,    s, off, k, at, before, after) {
        s = line; off = 0
        while ((k = index(s, t)) > 0) {
          at = off + k
          before = at > 1 ? substr(line, at - 1, 1) : ""
          after = substr(line, at + length(t), 1)
          if (before !~ "[A-Za-z0-9._-]" && after !~ notafter) return 1
          s = substr(s, k + 1); off = at
        }
        return 0
      }
      BEGIN {
        n = split(ENVIRON["PATS"], p, "\n")
        for (i = 1; i <= n; i++) {
          match(p[i], "/[^/]*$")
          dir[i] = substr(p[i], 1, RSTART - 1); name[i] = substr(p[i], RSTART + 1)
          if (dir[i] !~ "/") dir[i] = ""
        }
      }
      (FILENAME in hit) || /^[ \t]*#/ { next }
      {
        for (i = 1; i <= n; i++) {
          if (p[i] == "") continue
          if (whole($0, p[i], "[A-Za-z0-9._/-]")) { hit[FILENAME] = 1; print FILENAME; next }
          if (dir[i] == "") continue
          if (whole($0, dir[i], "[A-Za-z0-9._-]")) seendir[FILENAME, i] = 1
          if (whole($0, name[i], "[A-Za-z0-9._/-]")) seenname[FILENAME, i] = 1
          if (((FILENAME, i) in seendir) && ((FILENAME, i) in seenname)) { hit[FILENAME] = 1; print FILENAME; next }
        }
      }' "$@" || true ) \
    | cut -d/ -f1-2 | sort -u
}

# compute_matrix <root> <base> <head> — the whole decision, one function.
compute_matrix() {
  local root="$1" base="$2" head="$3" f chart
  local -a files=()
  while IFS= read -r f; do [ -n "$f" ] && files+=("$f"); done < <(changed_chart_files "$root" "$base" "$head")

  local -a charts=()
  for f in "${files[@]+"${files[@]}"}"; do
    chart="$(printf '%s' "$f" | cut -d/ -f1-2)"
    case " ${charts[*]-} " in *" $chart "*) ;; *) charts+=("$chart") ;; esac
  done

  local -a keep=()
  for chart in "${charts[@]+"${charts[@]}"}"; do
    # this chart's own changed files
    local -a own=()
    for f in "${files[@]+"${files[@]}"}"; do
      case "$f" in "$chart"/chart/*) own+=("$f") ;; esac
    done
    if [ "${#own[@]}" -eq 1 ] && [ "${own[0]}" = "$chart/chart/Chart.yaml" ] \
       && version_only_chart_yaml "$root" "$base" "$head" "${own[0]}"; then
      # A pure version bump cannot change a render. Skip.
      continue
    fi
    # Nothing to run if the chart has no tests/ directory.
    [ -d "$root/$chart/chart/tests" ] || continue
    keep+=("$chart")
  done

  # charts whose tests read a changed file outside the chart directories
  while IFS= read -r chart; do
    [ -n "$chart" ] || continue
    case " ${keep[*]-} " in *" $chart "*) ;; *) keep+=("$chart") ;; esac
  done < <(named_by_tests "$root" "$base" "$head")

  if [ "${#keep[@]}" -eq 0 ]; then
    printf '{"include":[]}\n'
  else
    printf '%s\n' "${keep[@]}" | jq -R -s -c '{include: (split("\n") | map(select(length>0)) | map({path: .}))}'
  fi
}

# ── Self-test — real git fixtures, no network, no cluster ────────────────────
if [ "$SELF_TEST" -eq 1 ]; then
  command -v jq >/dev/null 2>&1 || { echo "SELF-TEST SETUP: jq is required" >&2; exit 2; }
  T="$(mktemp -d)"
  trap 'rm -rf "$T"' EXIT
  RC=0
  chk() { # <label> <want> <got>
    if [ "$2" = "$3" ]; then echo "  ok   $1"
    else echo "  FAIL $1"; echo "         want: $2"; echo "         got : $3"; RC=1; fi
  }

  g() { git -C "$T" "$@" >/dev/null 2>&1; }
  g init -q -b main
  g config user.email t@t.t
  g config user.name t
  # A global commit.gpgsign=true would make every fixture commit fail on a
  # machine that has one, and the self-test would read as a code defect rather
  # than an environment difference. Pin it off for the fixture repo only.
  g config commit.gpgsign false
  g config tag.gpgsign false
  mkdir -p "$T/platform/alpha/chart/templates" "$T/platform/alpha/chart/tests" \
           "$T/products/umbrella/chart/templates" "$T/products/umbrella/chart/tests" \
           "$T/platform/notests/chart/templates"
  printf 'version: 1.0.0\nappVersion: 1.0.0\nname: alpha\n'    > "$T/platform/alpha/chart/Chart.yaml"
  printf 'kind: Deployment\n'                                  > "$T/platform/alpha/chart/templates/d.yaml"
  printf '#!/usr/bin/env bash\n'                               > "$T/platform/alpha/chart/tests/t.sh"
  printf 'version: 1.4.1400\nappVersion: 1.4.1400\nname: u\n'  > "$T/products/umbrella/chart/Chart.yaml"
  printf 'kind: Service\n'                                     > "$T/products/umbrella/chart/templates/s.yaml"
  printf '#!/usr/bin/env bash\ngrep -q x "$REPO/core/pkg/shared/shared.go"\n' \
                                                               > "$T/products/umbrella/chart/tests/t.sh"
  printf 'version: 0.1.0\nname: notests\n'                     > "$T/platform/notests/chart/Chart.yaml"
  printf 'kind: ConfigMap\n'                                   > "$T/platform/notests/chart/templates/c.yaml"
  mkdir -p "$T/core/pkg/shared"
  printf 'package shared\nconst X = "x"\n'                     > "$T/core/pkg/shared/shared.go"
  printf 'package shared\nconst Y = "y"\n'                     > "$T/core/pkg/shared/other.go"
  printf 'package shared\nconst Z = "z"\n'                     > "$T/core/pkg/shared/table.go"
  printf '#!/usr/bin/env bash\n# The contract is docs/RUNBOOKS.md section 4.5.\ngrep -q y "$REPO/platform/alpha/README.md"\ncmp "$REPO/core/pkg/shared/table.go.golden" "$1"\ntest -f "$REPO/etc/today.env"\n' \
                                                               > "$T/platform/alpha/chart/tests/names.sh"
  printf '#!/usr/bin/env bash\nvars="$REPO/tests/fixtures/variables"\n. "$vars/today.env"\n' \
                                                               > "$T/products/umbrella/chart/tests/vars.sh"
  mkdir -p "$T/docs" "$T/tests/fixtures/variables"
  for f in docs/RUNBOOKS.md README.md platform/alpha/README.md \
           tests/fixtures/variables/today.env tests/fixtures/variables/other.env; do printf 'x\n' > "$T/$f"; done
  g add -A; g commit -qm base
  BASE_SHA="$(git -C "$T" rev-parse HEAD)"

  echo "== chart-tests-pr-matrix self-test (git fixtures, no cluster) =="

  # (a) THE DEFECT THIS FIXES: a template-only change must produce a matrix.
  g checkout -q -b a
  printf 'kind: Deployment\n# edited\n' > "$T/platform/alpha/chart/templates/d.yaml"
  g add -A; g commit -qm tmpl
  chk "template-only edit selects the chart" \
      '{"include":[{"path":"platform/alpha"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (b) the load carve-out: a pure version bump selects nothing.
  g checkout -q main; g checkout -q -b b
  printf 'version: 1.4.1401\nappVersion: 1.4.1401\nname: u\n' > "$T/products/umbrella/chart/Chart.yaml"
  g add -A; g commit -qm bump
  chk "version-only Chart.yaml bump selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (c) CONTROL for (b) — the carve-out must not swallow a real Chart.yaml edit.
  #     Without this, (b) would also pass for a guard that ignored Chart.yaml
  #     entirely, which is a different and much worse rule.
  g checkout -q main; g checkout -q -b c
  printf 'version: 1.4.1402\nappVersion: 1.4.1402\nname: u\ndependencies:\n  - name: x\n' \
      > "$T/products/umbrella/chart/Chart.yaml"
  g add -A; g commit -qm dep
  chk "Chart.yaml edit beyond version: still selects the chart" \
      '{"include":[{"path":"products/umbrella"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (c2) TIGHTER CONTROL for (c). Case (c) adds `dependencies:` AND its child
  #      `  - name: x`; the child alone keeps the chart in the matrix, so (c)
  #      still passes for a carve-out that had been widened to allow
  #      `dependencies:` itself. This case changes exactly ONE other key, on one
  #      line, so nothing but the key test can decide it. Without (c2) the
  #      allow-list could be widened key-by-key and every case above stays green.
  g checkout -q main; g checkout -q -b c2
  printf 'version: 1.4.1404\nappVersion: 1.4.1404\nname: u\ndependencies: []\n' \
      > "$T/products/umbrella/chart/Chart.yaml"
  g add -A; g commit -qm dep-oneline
  chk "one-line non-version key in Chart.yaml still selects the chart" \
      '{"include":[{"path":"products/umbrella"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (d) CONTROL for (a) — a version bump RIDING ALONG with a template edit must
  #     still select. The carve-out keys on "Chart.yaml is the ONLY change".
  g checkout -q main; g checkout -q -b d
  printf 'version: 1.4.1403\nappVersion: 1.4.1403\nname: u\n' > "$T/products/umbrella/chart/Chart.yaml"
  printf 'kind: Service\n# edited\n' > "$T/products/umbrella/chart/templates/s.yaml"
  g add -A; g commit -qm both
  chk "template edit + version bump still selects the chart" \
      '{"include":[{"path":"products/umbrella"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (e) a tests-only change — the case the OLD filter covered — must still work.
  g checkout -q main; g checkout -q -b e
  printf '#!/usr/bin/env bash\n# edited\n' > "$T/platform/alpha/chart/tests/t.sh"
  g add -A; g commit -qm tests
  chk "tests-only edit still selects the chart (no regression)" \
      '{"include":[{"path":"platform/alpha"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (f) a chart with NO tests/ dir has nothing to run.
  g checkout -q main; g checkout -q -b f
  printf 'kind: ConfigMap\n# edited\n' > "$T/platform/notests/chart/templates/c.yaml"
  g add -A; g commit -qm notests
  chk "chart without tests/ selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (g) non-chart change selects nothing.
  g checkout -q main; g checkout -q -b g
  mkdir -p "$T/docs"; printf 'x\n' > "$T/docs/x.md"
  g add -A; g commit -qm docs
  chk "non-chart change selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (h) THE SOV-270 CASE: a file outside every chart that a chart's test reads
  #     changes, and no chart file does. The chart whose test names it runs.
  g checkout -q main; g checkout -q -b h
  printf 'package shared\nconst X = "moved"\n' > "$T/core/pkg/shared/shared.go"
  g add -A; g commit -qm shared
  chk "a file a chart test names selects that chart" \
      '{"include":[{"path":"products/umbrella"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (h2) CONTROL for (h) — a sibling file that no test names selects nothing,
  #      so (h) cannot pass for a rule that selects on any non-chart change.
  g checkout -q main; g checkout -q -b h2
  printf 'package shared\nconst Y = "moved"\n' > "$T/core/pkg/shared/other.go"
  g add -A; g commit -qm other
  chk "a file no chart test names selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (i) a path a test names only in a comment selects nothing: the plain
  #     substring rule ran the platform/bge suite for an edit of docs/RUNBOOKS.md.
  g checkout -q main; g checkout -q -b i
  printf 'y\n' > "$T/docs/RUNBOOKS.md"
  g add -A; g commit -qm runbooks
  chk "a path named only in a comment selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (j) a one-segment path selects nothing, though it ends a path a test reads.
  g checkout -q main; g checkout -q -b j
  printf 'y\n' > "$T/README.md"
  g add -A; g commit -qm readme
  chk "a top-level file selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (j2) CONTROL for (i) and (j) — the path the same test reads on a code line
  #      selects the chart, so (i) and (j) cannot pass for a rule that never selects.
  g checkout -q main; g checkout -q -b j2
  printf 'y\n' > "$T/platform/alpha/README.md"
  g add -A; g commit -qm alpha-readme
  chk "a path a test reads on a code line selects the chart" \
      '{"include":[{"path":"platform/alpha"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (k) a path that is only the start of a longer one the test names selects nothing.
  g checkout -q main; g checkout -q -b k
  printf 'package shared\nconst Z = "moved"\n' > "$T/core/pkg/shared/table.go"
  g add -A; g commit -qm table
  chk "a path inside a longer path selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (l) a test that names the folder and then the file name reads the file: the
  #     openbao and reloader suites read today.env that way. A test that names
  #     the same file name in another folder (alpha) is not selected.
  g checkout -q main; g checkout -q -b l
  printf 'y\n' > "$T/tests/fixtures/variables/today.env"
  g add -A; g commit -qm today
  chk "a folder and a file name on code lines select the chart" \
      '{"include":[{"path":"products/umbrella"}]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  # (l2) CONTROL for (l) — another file of the same folder selects nothing, so
  #      (l) cannot pass for a rule that selects on the folder alone.
  g checkout -q main; g checkout -q -b l2
  printf 'y\n' > "$T/tests/fixtures/variables/other.env"
  g add -A; g commit -qm other-env
  chk "a folder named without the file name selects nothing" \
      '{"include":[]}' "$(compute_matrix "$T" "$BASE_SHA" HEAD)"

  if [ "$RC" -eq 0 ]; then echo "SELF-TEST PASS (16 cases, git fixtures only — no cluster, no network)"
  else echo "SELF-TEST FAIL"; fi
  exit "$RC"
fi

[ -n "$BASE" ] || { echo "--base is required (or use --self-test)" >&2; exit 2; }
compute_matrix "$ROOT" "$BASE" "$HEAD_REF"
