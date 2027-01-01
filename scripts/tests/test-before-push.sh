#!/usr/bin/env bash
# test-before-push.sh - every verdict of scripts/before-push.sh, on throw-away repositories.
#
# Each case is a small repository with the real script, the real guard against names, a Go
# module, a chart and an npm package; a commit on top of its main is the change. Go and Helm
# are real. golangci-lint and npm are stand-ins that read the outcome from the changed files:
# the job that runs this test has neither.
#
# Usage: bash scripts/tests/test-before-push.sh      Exit: 0 all cases hold, 1 one does not.
set -euo pipefail

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
mkdir "$T/bin"
export PATH="$T/bin:$PATH"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

cat > "$T/bin/golangci-lint" << 'END'
#!/usr/bin/env bash
[ -z "${LINT_MISSING:-}" ] || exit 127
[[ " $* " == *" --new-from-merge-base "* ]] || { echo "without the merge base old findings fail a change"; exit 1; }
if grep -rn LINT-FINDING --include='*.go' .; then exit 1; fi
END
cat > "$T/bin/npm" << 'END'
#!/usr/bin/env bash
case "$1" in
  root) echo "$PWD/node_modules" ;;
  prefix) echo "$PWD" ;;
  ci) if grep -q BROKEN package-lock.json; then exit 1; fi; mkdir -p node_modules; touch node_modules/.package-lock.json ;;
  run) ! grep -rn TYPE-ERROR src ;;
  exec) echo "$*" ;;
  test) ! grep -rn TEST-ERROR src ;;
esac
END
chmod +x "$T/bin/golangci-lint" "$T/bin/npm"

save() { git add -A && git -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false commit -q -m "$1"; }

# --- the main of every case
M="$T/main"
mkdir -p "$M/scripts" "$M/tools/guards/cmd" "$M/svc/a" "$M/svc/b" "$M/platform/x/chart/templates" "$M/platform/x/chart/tests" "$M/web/src"
cd "$M"
git init -q -b main .
cp "$SRC/scripts/before-push.sh" "$SRC/scripts/helm-dep.sh" scripts/
cp "$SRC/.golangci.yml" .
cp "$SRC/tools/guards/go.mod" tools/guards/
cp -r "$SRC/tools/guards/internal" tools/guards/
cp -r "$SRC/tools/guards/cmd/installation-literals" tools/guards/cmd/
printf 'node_modules/\n' > .gitignore
printf 'module example.invalid/svc\n\ngo 1.24\n' > svc/go.mod
printf 'package a\n\n// N is one.\nfunc N() int { return 1 }\n' > svc/a/a.go
printf 'package a\n\nimport "testing"\n\nfunc TestN(t *testing.T) {\n\tif N() < 1 {\n\t\tt.Fatal("N")\n\t}\n}\n' > svc/a/a_test.go
printf 'package b\n\nimport (\n\t"testing"\n\n\t"example.invalid/svc/a"\n)\n\nfunc TestUser(t *testing.T) {\n\tif a.N() != 1 {\n\t\tt.Fatal("b needs N to be 1")\n\t}\n}\n' > svc/b/b_test.go
printf 'apiVersion: v2\nname: x\nversion: 0.1.0\n' > platform/x/chart/Chart.yaml
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  key: {{ .Values.key | quote }}\n' > platform/x/chart/templates/x.yaml
printf 'key: good\n' > platform/x/chart/values.yaml
printf '#!/usr/bin/env bash\nhelm template "$1" | grep -q "key: \\"good\\""\n' > platform/x/chart/tests/key.sh
printf '{"name": "web", "scripts": {"test": "vitest run", "typecheck": "tsc"}}\n' > web/package.json
printf '{}\n' > web/package-lock.json
printf 'export const n = 1\n' > web/src/n.ts
save main
(cd tools/guards && go run ./cmd/installation-literals -root "$M" -write) > "$T/write.log" 2>&1 || { cat "$T/write.log"; exit 1; }
save guard

failed=0
# change <name>: a fresh repository on a branch. verdict <exit code> <text of the output>... ends it.
change() {
  CASE="$1"
  git clone -q "$M" "$T/$1"
  cd "$T/$1"
  git checkout -q -b change
}
verdict() {
  local want="$1" rc=0
  shift
  save change
  bash scripts/before-push.sh --limit "${LIMIT:-110}" > "$T/$CASE.log" 2>&1 || rc=$?
  judge "$want" "$rc" "$@"
}
judge() {
  local want="$1" rc="$2" ok=yes text
  shift 2
  [ "$rc" = "$want" ] || ok="exit $rc, want $want"
  for text in "$@"; do
    grep -Eq -- "$text" "$T/$CASE.log" || ok="no line matches: $text"
  done
  if [ "$ok" = yes ]; then echo "ok   $CASE"; return 0; fi
  echo "FAIL $CASE: $ok"
  sed 's/^/     | /' "$T/$CASE.log"
  failed=1
}

change green
printf '\n// M is two.\nfunc M() int { return 2 }\n' >> svc/a/a.go
printf 'export const m = 2\n' > web/src/m.ts
printf 'other: value\n' >> platform/x/chart/values.yaml
verdict 0 '^ok .* names' '^ok .* format' '^ok .* lint svc' '^ok .* test svc' '^ok .* types web' '^ok .* test web' '^ok .* chart platform/x/chart'

change test-of-another-package
printf 'package a\n\n// N is two.\nfunc N() int { return 2 }\n' > svc/a/a.go
verdict 1 '^RED .* test svc' 'b needs N to be 1' '^ok .* names'

change format
printf '\nfunc  m() int { return 2 }\n\nvar _ = m\n' >> svc/a/a.go
verdict 1 '^RED .* format' '^format: svc/a/a.go'

change shell-syntax
printf 'if true; then\n' > scripts/half.sh
verdict 1 '^format: scripts/half.sh' 'note: 1 changed files are in no'

change lint
printf '\n// LINT-FINDING\n' >> svc/a/a.go
verdict 1 '^RED .* lint svc'

change lint-tool-missing
printf '\n// M is two.\nfunc M() int { return 2 }\n' >> svc/a/a.go
LINT_MISSING=1 verdict 2 '^NO VERDICT .* lint svc' 'do not push'

# The name is put together here, so that this file holds none.
change name-of-an-installation
printf '\n// made for hw%s\nvar _ = 1\n' 123 >> svc/a/a.go
verdict 1 '^RED .* names' 'FAIL .*svc/a/a.go'

change chart
printf 'key: bad\n' > platform/x/chart/values.yaml
verdict 1 '^RED .* chart platform/x/chart' '^-- platform/x/chart/tests/key.sh'

change npm-types
printf '// TYPE-ERROR\n' >> web/src/n.ts
verdict 1 '^RED .* types web' '^ok .* test web'

change npm-install
printf 'BROKEN\n' > web/package-lock.json
verdict 1 '^RED .* types web' '^RED .* test web'

change not-committed
printf '\n// M is two.\nfunc M() int { return 2 }\n' >> svc/a/a.go
save change
printf '\n' >> svc/a/a.go
rc=0
bash scripts/before-push.sh > "$T/$CASE.log" 2>&1 || rc=$?
judge 2 "$rc" 'commit it first'

change no-change
rc=0
bash scripts/before-push.sh > "$T/$CASE.log" 2>&1 || rc=$?
judge 2 "$rc" 'HEAD changes nothing'

# The end of the time. The guard against names must have its verdict before it on a busy
# machine too, hence not a few seconds.
slow='package b\n\nimport (\n\t"testing"\n\t"time"\n)\n\nfunc TestSlow(t *testing.T) { time.Sleep(5 * time.Minute) }\n'
change time-is-over
printf '\n// M is two.\nfunc M() int { return 2 }\n' >> svc/a/a.go
mkdir svc/c
printf "${slow/package b/package c}" > svc/c/slow_test.go
save slow
# The slow test is on main, in a package that has nothing to do with the changed one.
git update-ref refs/remotes/origin/main HEAD
printf '\n// O is three.\nfunc O() int { return 3 }\n' >> svc/a/a.go
LIMIT=45 verdict 3 '^NOT FINISHED .* test svc  \(the changed packages and those that import them are green' '^ok .* names' 'the round finishes'

change red-before-the-time-is-over
printf 'package a\n\n// N is zero.\nfunc N() int { return 0 }\n' > svc/a/a.go
mkdir svc/c
printf "${slow/package b/package c}" > svc/c/slow_test.go
LIMIT=45 verdict 1 '^RED .* test svc' '^--- FAIL: TestN'

[ "$failed" = 0 ] || exit 1
echo "test-before-push: every case holds"
