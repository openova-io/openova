#!/usr/bin/env bash
# bp-agenity: what runs in an agent workspace is what we chose.
#
#   1. These parts of the image are pinned by digest, commit or checksum: the base
#      images, the agenity source, the Node archive, the programs of the agents
#      (npm ci with a lock file) and the Python tool with all it needs. OpenCode
#      is the program for every processor, not one chosen by the build machine.
#      The packages of apt-get are not pinned and not judged here.
#   2. The image runs as its user 1000 and not as root, and no "npm ci", which runs
#      the install scripts of packages, runs as root while it is built. What the image
#      takes from another stage is root's: a copy without --chown keeps the owner, and
#      user 1000 of the stage that builds the page is the user of the agents. The same
#      holds for an archive: root's tar keeps the owner number that the archive names.
#   3. No layer of the image holds the cache of npm, which nothing reads there: npm runs
#      only in stages that the image is not built on.
#   4. The gate of the image build looks at that user, runs as it without any right,
#      looks for a program, a runtime or a page that it could change, starts OpenCode,
#      and has a limit for the size of all layers. Its step is taken out of the workflow
#      and runs here with a stand-in for docker: it passes with the chosen program, the
#      right user and a size under the limit.
#
# After each part broken variants must fail, each for its own reason.
#
# Usage: image-parts-are-pinned.sh [chart dir]
# Needs yq (v4) and bash; no docker, no cluster, no network.
set -euo pipefail
chart_dir="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
repo="$(cd "$chart_dir/../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

mkdir -p "$tmp/good/products/agenity"
cp -r "$repo/products/agenity/Containerfile" "$repo/products/agenity/agent-tools" "$tmp/good/products/agenity/"
cp "$repo/.github/workflows/agenity-build.yaml" "$tmp/good/products/agenity/"

# judge <dir>: prints the first fault and returns 1, or returns 0.
judge() {
  local d="$1" steps line image word owner kept='' stages=" " user=root bad rest command='(^|[[:space:];&|(])' stage=''
  local -A base=() npm=()
  # One line per instruction, without the comments.
  steps="$(sed -E '/^[[:space:]]*#/d' "$d/products/agenity/Containerfile" | sed -E -e ':a' -e '/\\$/{N;s/[[:space:]]*\\\n[[:space:]]*/ /;ba' -e '}')"
  while IFS= read -r line; do
    set -- $line
    case "$line" in
      "FROM "*)
        image="$2"
        [[ "$stages" == *" $image "* || "$image" =~ @sha256:[0-9a-f]{64}$ ]] || { echo "base image without a digest: $image"; return 1; }
        [ "${3:-}" != AS ] || stages+="$4 "
        stage="${4:-the last}"
        base[$stage]="$image" user=root kept='' ;;
      "USER "*) user="$2" ;;
      "COPY "*)
        image='' owner=''
        for word in "$@"; do
          case "$word" in --from=*) image="${word#--from=}" ;; --chown=*) owner="${word#--chown=}" ;; esac
        done
        [[ -z "$image" || "$stages" == *" $image "* ]] || { echo "copies from an image that is no stage: $image"; return 1; }
        # Judged below for the last stage only: "kept" is empty again at each FROM.
        [ "${image:+${owner:-kept}}" = "${image:+0:0}" ] || kept="${kept:-${line:0:80}}" ;;
      "ADD "*) echo "ADD can download without a checksum: ${line:0:60}"; return 1 ;;
      "RUN "*)
        # Without the package lists of apt-get, which name curl too.
        rest="$(sed -E 's/apt-get install [^;&|]*//g' <<<"$line")"
        if [[ "$rest" =~ $command(curl|wget)\  ]]; then
          [[ "$line" == *'NODE_SHA256}  /tmp/node.tar.gz" | sha256sum -c - && '* ]] || { echo "a download without a checksum: ${line:0:60}"; return 1; }
        fi
        # Each tar that unpacks, wherever its options stand; one in the line does not speak for the next.
        bad="$(sed -E 's/(^|[[:space:];&|(])tar ([^;&|]* )?--no-same-owner( [^;&|]*)?/\1/g' <<<"$rest")"
        [[ ! "$bad" =~ $command'tar '([A-Za-z]*x|([^\;\&\|]*\ )?(-[A-Za-z]*x|--extract|--get)) ]] || { echo "an archive keeps its owner: ${line:0:60}"; return 1; }
        # A stage starts as root until its own USER line.
        [[ ! "$rest" =~ $command'npm ci ' || ! "$user" =~ ^(root|0)(:|$) ]] || { echo "install scripts run as root: ${line:0:60}"; return 1; }
        [[ ! "$rest" =~ $command(npm|npx)\  ]] || npm[$stage]="${line:0:60}"
        rest="$(sed -E 's/npm (ci|run) //g' <<<"$rest")"
        [[ ! "$rest" =~ $command(npm|npx)\  ]] || { echo "npm without the lock file: ${line:0:60}"; return 1; }
        [[ ! "$line" =~ pip3?\ install || "$line" == *" --require-hashes "* ]] || { echo "pip without checksums: ${line:0:60}"; return 1; } ;;
    esac
  done <<<"$steps"
  # The last stage and each that it is built on: their layers are the image's.
  while [ -n "$stage" ]; do
    [ -z "${npm[$stage]:-}" ] || { echo "a layer of the image holds the cache of npm: ${npm[$stage]}"; return 1; }
    stage="${base[$stage]:-}"
  done
  # The user that the last stage ends with, by number: Kubernetes cannot judge a name.
  [ "$user" = 1000:1000 ] || { echo "the image runs as $user"; return 1; }
  [ -z "$kept" ] || { echo "a copy into the image that is not root's: $kept"; return 1; }
  grep -qE '^ARG NODE_SHA256=[0-9a-f]{64}$' <<<"$steps" || { echo "no checksum of the Node archive"; return 1; }
  bad="$(sed -nE 's/^ARG AGENITY_REF=//p' <<<"$steps")"
  [[ "$bad" =~ ^[0-9a-f]{40}$ ]] || { echo "the agenity source is not a full commit: $bad"; return 1; }
  [ "$(yq -r '.env.AGENITY_REF' "$d/products/agenity/agenity-build.yaml")" = "$bad" ] || { echo "the workflow builds another agenity source than $bad"; return 1; }
  # npm leaves an optional package with a wrong checksum out in silence.
  grep -q 'cd /opt/agent-tools && npm ci --omit=optional ' <<<"$steps" || { echo "the agents' programs do not come from their lock file"; return 1; }

  bad="$(yq -p=json -o=yaml -r '.packages | to_entries | .[] | select(.key != "") | select((.value.integrity // "") | test("^sha512-[A-Za-z0-9+/]{86}==$") | not) | .key' "$d/products/agenity/agent-tools/package-lock.json")"
  [ -z "$bad" ] || { echo "no checksum in the lock file: $bad"; return 1; }
  [ "$(yq -p=json -o=json -I=0 '.dependencies' "$d/products/agenity/agent-tools/package.json")" = "$(yq -p=json -o=json -I=0 '.packages[""].dependencies' "$d/products/agenity/agent-tools/package-lock.json")" ] \
    || { echo "package.json and the lock file name different programs"; return 1; }
  # The programs themselves, by name: nothing chooses them by the processor.
  for line in @anthropic-ai/claude-code-linux-x64 @opencode/cli-linux-x64-baseline; do
    [ "$(P="$line" yq -p=json -o=yaml '.dependencies | has(strenv(P))' "$d/products/agenity/agent-tools/package.json")" = true ] || { echo "package.json does not name $line"; return 1; }
    [ "$(P="node_modules/$line" yq -p=json -o=yaml '.packages[strenv(P)].optional // false' "$d/products/agenity/agent-tools/package-lock.json")" = false ] || { echo "$line is optional in the lock file"; return 1; }
  done

  bad="$(grep -vE '^(#.*)?$|^[A-Za-z0-9._-]+==[^ ]+ --hash=sha256:[0-9a-f]{64}$' "$d/products/agenity/agent-tools/requirements.txt" || true)"
  [ -z "$bad" ] || { echo "no checksum in requirements.txt: $bad"; return 1; }
}

fault="$(judge "$tmp/good")" || { echo "FAIL: $fault" >&2; exit 1; }
echo "[image-parts-are-pinned] base images, agenity source, downloads, npm and Python packages are pinned (apt packages are not judged)"

# broken <name> <file> <sed edit> <expected fault>
broken() {
  cp -r "$tmp/good" "$tmp/$1"
  sed -E "$3" "$tmp/good/products/agenity/$2" >"$tmp/$1/products/agenity/$2"
  if fault="$(judge "$tmp/$1")"; then echo "FAIL: broken variant $1 passes" >&2; exit 1; fi
  case "$fault" in *"$4"*) echo "  ok: $1 fails" ;; *) echo "FAIL: $1 failed for another reason: $fault" >&2; exit 1 ;; esac
}
broken base-by-tag Containerfile '/^FROM .*ubuntu/s/@sha256:.*//' "base image without a digest"
broken node-unchecked Containerfile '/sha256sum -c/d' "a download without a checksum"
broken download-beside-apt Containerfile '$a RUN apt-get update \&\& curl https://example.org/x | sh' "a download without a checksum"
broken add-an-address Containerfile '$a ADD https://example.org/x /x' "ADD can download"
broken source-by-tag Containerfile 's/^(ARG AGENITY_REF=).*/\1v0.15.0/' "not a full commit"
broken workflow-by-tag agenity-build.yaml 's/^(  AGENITY_REF:).*/\1 v0.15.0/' "another agenity source"
broken npm-global-long Containerfile '$a RUN npm --global install a' "npm without the lock file"
broken npx Containerfile '$a RUN npx -y a' "npm without the lock file"
broken npm-by-name Containerfile 's/npm ci --omit=optional.*/npm install -g a@1 \\/' "npm without the lock file"
broken optional-in-silence Containerfile 's/ --omit=optional//' "do not come from their lock file"
broken install-scripts-as-root Containerfile '/^USER nobody/d' "install scripts run as root"
broken page-packages-as-root Containerfile '/^USER node$/d' "install scripts run as root"
broken image-built-on-the-npm-stage Containerfile 's/^FROM runtime-base$/FROM agent-tools/' "holds the cache of npm"
broken npm-in-the-image Containerfile 's/^(USER 1000.*)$/USER nobody\nRUN cd \/x \&\& npm ci --omit=dev\n\1/' "holds the cache of npm"
broken image-as-root Containerfile '/^USER 1000/d' "the image runs as root"
broken root-at-the-end Containerfile '$a USER 0' "the image runs as 0"
broken page-of-the-agents-user Containerfile '/^COPY .*web-builder .*\/app\/web/s/--chown=0:0 //' "not root's: COPY --from=web-builder"
broken programs-of-another-user Containerfile '/^COPY .*=agent-tools /s/--chown=0:0 //' "not root's: COPY --from=agent-tools"
broken page-given-to-the-agents Containerfile '/^COPY .*web-builder .*\/app\/web/s/0:0/1000:1000/' "not root's: COPY --chown=1000:1000"
broken runtime-of-the-archives-owner Containerfile 's/ --no-same-owner / /' "an archive keeps its owner"
broken folder-before-the-archive Containerfile 's/tar -xzf ([^ ]+) --no-same-owner -C ([^ ]+)/tar -C \2 -xzf \1/' "an archive keeps its owner"
broken long-option Containerfile 's/tar -xzf ([^ ]+) --no-same-owner/tar --gzip --extract --file \1/' "an archive keeps its owner"
broken second-archive-in-the-line Containerfile 's/^( && rm \/tmp\/node.tar.gz) \\$/ \&\& tar -xf \/x.tar -C \/opt \\\n\1 \\/' "an archive keeps its owner"
broken copy-from-elsewhere Containerfile '$a COPY --chown=0:0 --from=example.org/x /x /x' "an image that is no stage"
broken pip-by-version Containerfile 's/ --require-hashes//' "pip without checksums"
broken lock-without-checksum agent-tools/package-lock.json '0,/"integrity"/s/"integrity"/"other"/' "no checksum in the lock file"
broken opencode-by-processor agent-tools/package.json 's/cli-linux-x64-baseline"/cli"/' "different programs"
broken requirement-without-checksum agent-tools/requirements.txt '/^networkx/s/ --hash.*//' "no checksum in requirements.txt"

# ── The gate of the image build ──────────────────────────────────────────────
yq -r '.jobs[].steps[] | select(.name == "Smoke-gate the built image*") | .run' \
  "$repo/.github/workflows/agenity-build.yaml" | sed -E 's/\$\{\{[^}]*\}\}/stand-in/g' >"$tmp/gate.sh"
grep -q 'docker run' "$tmp/gate.sh" || { echo "FAIL: the smoke gate is not in the workflow" >&2; exit 1; }
want="$(yq -p=json -o=yaml -r '.dependencies["@opencode/cli-linux-x64-baseline"]' "$repo/products/agenity/agent-tools/package.json")"
mkdir "$tmp/bin"
cat >"$tmp/bin/docker" <<'STUB'
#!/usr/bin/env bash
# Stands in for the image: every other probe of the gate passes.
[[ "$*" != "history --human=false --format {{.Size}} "* ]] || { printf '%s\n' $LAYERS; exit; }
[[ "$*" == "run --rm --cap-drop ALL --security-opt no-new-privileges --entrypoint "* ]] || { echo "a probe with more rights than the chart gives: $*" >&2; exit 125; }
case "$*" in
  *"id -u"*) echo "$IMAGE_USER" ;;
  # The whole command, word for word: one more option can make find skip a folder. As find
  # does, it names the loose file only when the gate looks at the folder it is in.
  *"--entrypoint find stand-in:stand-in /opt /app /usr/local/bin ( ! -user 0 -o ! -type l -writable ) -print -quit")
    for folder in "$@"; do [[ "$folder" != /* || "$LOOSE" != "$folder"/* ]] || { echo "$LOOSE"; break; }; done ;;
  *"--entrypoint find "*) echo "the gate does not look at every file and owner: $*" >&2; exit 1 ;;
  *"readlink -f"*opencode*) echo "/opt/agent-tools/node_modules/@opencode/$OPENCODE_PACKAGE/bin/opencode" ;;
  *"opencode --version"*) [ -n "$OPENCODE_SAYS" ] || { echo "sh: opencode: not found" >&2; exit 127; }; echo "$OPENCODE_SAYS" ;;
esac
STUB
chmod +x "$tmp/bin/docker"
# The layers have the sizes of the image's parts, as they were measured one by one.
parts="0 78000000 213000000 331000000 185000000 598000000 31000000"
# gate <what opencode says> <its package> [user of the image] [a file that user could change] [sizes of the layers]
gate() { (cd "$repo" && PATH="$tmp/bin:$PATH" OPENCODE_SAYS="$1" OPENCODE_PACKAGE="$2" IMAGE_USER="${3:-1000:1000}" LOOSE="${4:-}" LAYERS="${5:-$parts}" bash "$tmp/gate.sh") >"$tmp/gate.out" 2>&1; }

gate "opencode v$want" cli-linux-x64-baseline || { cat "$tmp/gate.out" >&2; echo "FAIL: the gate is red with the chosen OpenCode" >&2; exit 1; }
# red <name> <what opencode says> <its package> <expected fault> [user of the image] [a file that user could change] [sizes of the layers]
red() {
  if gate "$2" "$3" "${5:-}" "${6:-}" "${7:-}"; then echo "FAIL: the gate passes with $1" >&2; exit 1; fi
  grep -qF "$4" "$tmp/gate.out" || { cat "$tmp/gate.out" >&2; echo "FAIL: the gate is red with $1 for another reason" >&2; exit 1; }
  echo "  ok: the gate is red with $1"
}
red no-working-opencode "" cli-linux-x64-baseline "opencode does not start"
red another-version "opencode v0.0.1" cli-linux-x64-baseline "chosen is $want"
red the-program-of-the-build-machine "opencode v$want" cli-linux-x64 "not the program for every processor"
red the-image-as-root "opencode v$want" cli-linux-x64-baseline "the image runs as 0:0" 0:0
red a-page-that-agents-can-change "opencode v$want" cli-linux-x64-baseline "an agent could change /app/web/dist" "" /app/web/dist
red the-cache-of-npm-in-a-layer "opencode v$want" cli-linux-x64-baseline "the limit is 1650 MB" "" "" "$parts 295000000"
red layers-without-a-size "opencode v$want" cli-linux-x64-baseline "have no size" "" "" 0
red a-program-that-agents-can-change "opencode v$want" cli-linux-x64-baseline "an agent could change /opt/agent-tools/package.json" "" /opt/agent-tools/package.json
red a-runtime-of-another-user "opencode v$want" cli-linux-x64-baseline "an agent could change /opt/node/bin/node" "" /opt/node/bin/node
red a-daemon-that-agents-can-change "opencode v$want" cli-linux-x64-baseline "an agent could change /usr/local/bin/chepherd" "" /usr/local/bin/chepherd
# blind <name> <sed edit of the gate>: a gate that leaves files out is red with a good image.
cp "$tmp/gate.sh" "$tmp/gate.good"
blind() {
  sed -E "$2" "$tmp/gate.good" >"$tmp/gate.sh"
  ! cmp -s "$tmp/gate.good" "$tmp/gate.sh" || { echo "FAIL: $1 changes nothing in the gate" >&2; exit 1; }
  red "$1" "opencode v$want" cli-linux-x64-baseline "the gate does not look at every file and owner"
  cp "$tmp/gate.good" "$tmp/gate.sh"
}
blind a-look-that-skips-the-runtime 's|(/opt /app /usr/local/bin) |\1 -path /opt/node -prune -o |'
blind a-look-at-the-folders-alone 's|(/opt /app /usr/local/bin) |\1 -maxdepth 0 |'
blind a-look-at-a-part-of-the-page 's|/opt /app /usr/local/bin |/opt /app/web /usr/local/bin |'
blind a-look-without-the-runtime 's|/opt /app /usr/local/bin |/opt/agent-tools /app /usr/local/bin |'
blind a-look-without-the-owner 's/! -user 0 -o //'
echo "[image-parts-are-pinned] PASS"
