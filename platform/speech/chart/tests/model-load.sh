#!/usr/bin/env bash
# Real run of bp-speech's init containers and server, as the chart renders them, with no stand-in.
#
#  1. hf:// (the default values): the rendered fetch, in the server image at its digest, as
#     the Pod's user with a read-only root, downloads the model at its pinned revision from
#     the model hub into an empty weights volume and points refs/main at it. The server, with
#     the rendered environment, working folder, user, read-only root and memory limit, the
#     weights read-only, the hub switched off and the release's alias file mounted, then
#     transcribes the bundled five-second sample for model.servedName, the rendered function
#     test's script passes against it, and a model the alias file does not name answers 404.
#  2. oci://: the fetched files are packed as a model image (README.md "Model image"), pushed
#     to a registry and removed locally; the rendered layout and the rendered copy, which
#     pulls the image by digest from that registry, write a second empty volume, twice, and
#     the files are byte for byte the packed ones. The server, rendered for the oci://
#     source, transcribes the same sample.
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm, yq, jq, curl,
# base64, a container runtime (docker; DOCKER=podman for a rootless podman) and the internet
# (the model hub, ghcr.io, Docker Hub). It fails, never skips, when one is missing.
#
# The runtime's daemon may see another file system than this script: on the CI runners the
# script runs in a job container that talks to the host's daemon through its socket, so a path
# of this script's file system does not exist where the daemon looks for it. No such path is
# ever bound into a container: a file goes in through a container's standard input into a
# volume of this run, comes out by the runtime's copy, and reaches the server's file mount
# from the folder the daemon itself reports for that volume, as kubelet hands a subPath. The
# daemon must share this script's network, though: the script calls the ports it publishes on
# 127.0.0.1 (on the runners the job container runs on the host's network).
#
# Every container, volume and image of a run carries the labels io.openova.ci.test and
# io.openova.ci.run, and the run removes each by its exact name, the registry's storage
# included (a named volume of the run, never one the runtime makes for the image's VOLUME). A
# run killed without a trap (the job's time limit ends it with SIGKILL) still leaves what it
# made; the labels are how a sweep finds those objects.
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
D="${DOCKER:-docker}"
BUSYBOX=docker.io/library/busybox:1.36.1-musl
REGISTRY_IMAGE=docker.io/library/registry:2.8.3
fail() { echo "FAIL: $1" >&2; exit 1; }
# Self-check, before anything is made: every volume argument of this script names a volume of
# this run, the volumes are made only as such, the only bind mount takes its source from the
# folder the daemon reported for such a volume (daemon_path), the run's name is set once and
# only read after, and every container, volume and image the script makes carries the labels.
SELF="${BASH_SOURCE[0]}"
ARGS="$(grep -n -o -E -- '(^|[[:space:]("])(-[[:alpha:]]*[v]|--volume)([[:space:]]*|=)[^[:space:]]+' "$SELF")" || fail "self-check: no volume argument found in $SELF"
BAD="$(printf '%s\n' "$ARGS" | grep --invert-match -E -- '^[0-9]+:[[:space:]("]?(-[v]|--volume)([[:space:]]*|=)"\$R[U]N-' || true)"
[ -z "$BAD" ] || fail "self-check: a volume argument that is not a volume of this run: $BAD"
BAD="$(grep -n -E -- '(^|[^[:alnum:]_])volume[[:space:]]+create([^[:alnum:]_]|$)' "$SELF" | grep --invert-match -x -E -- '[0-9]+:[[:space:]]*"\$D" volume[ ]create "\$\{LABEL\[@\]\}" "\$R[U]N-\$1" >/dev/null' || true)"
[ -z "$BAD" ] || fail "self-check: a volume made otherwise than as a labelled volume of this run: $BAD"
BAD="$(grep -n -o -E -- '(^|[[:space:]("])--mount([[:space:]]*|=)[^[:space:]]+' "$SELF" | grep --invert-match -x -E -- '[0-9]+:[[:space:]]--mount "type=bind,src=\$v[d]ir/\$\{dst##\*/\},dst=\$dst,readonly"' || true)"
[ -z "$BAD" ] || fail "self-check: a mount other than the one bind of a volume folder the daemon reported: $BAD"
BAD="$(grep -n -w -E -- 'v[d]ir' "$SELF" | grep --invert-match -x -E -- '[0-9]+:[[:space:]]*(local v[d]ir|v[d]ir="\$\(daemon_path "\$R[U]N-\$2-aliases"\)"|--mount "type=bind,src=\$v[d]ir/\$\{dst##\*/\},dst=\$dst,readonly" \\)' || true)"
[ -z "$BAD" ] && [ "$(grep -c -w -E -- 'v[d]ir' "$SELF")" = 3 ] || fail "self-check: the bind mount's source folder is set or used elsewhere: $BAD"
BAD="$(grep -n -o -E -- '(^|[^[:alnum:]_])R[U]N([^[:alnum:]_]|$)' "$SELF" | grep --invert-match -E -- '^[0-9]+:\$R[U]N([^[:alnum:]_=]|$)' || true)"
[[ "$BAD" =~ ^[0-9]+:R[U]N=$ ]] && [ "$(grep -c -x -F -- 'R''UN="speech-model-load-$$-${TMP##*.}"' "$SELF")" = 1 ] \
  || fail "self-check: the run's name is set otherwise than once, from the process number and the temporary folder: $BAD"
BAD="$(grep -n -o -E -- '"\$D"[[:space:]]+((container|image|volume)[[:space:]]+)?(run|create|build)([^[:alnum:]_-][^[:space:]]*)?' "$SELF" | grep --invert-match -E -- '^[0-9]+:"\$D" ((volume )?create|run|build) "\$\{LABEL\[@\]\}"$' || true)"
[ -z "$BAD" ] || fail "self-check: a container, volume or image made without the run's labels: $BAD"
TMP="$(mktemp -d)"
# The process number alone repeats between job containers that share one daemon.
RUN="speech-model-load-$$-${TMP##*.}"
LABEL=(--label io.openova.ci.test=speech-model-load --label "io.openova.ci.run=$RUN")
PULLED=""
BUILT=""
cleanup() {
  local c i v
  # A container's removal takes its unnamed volumes too (the test makes none; this keeps it so).
  for c in init put ctx hf oci registry; do "$D" rm -f -v "$RUN-$c" >/dev/null 2>&1 || true; done
  for i in "$PULLED" "$BUILT"; do if [ -n "$i" ]; then "$D" rmi -f "$i" >/dev/null 2>&1 || true; fi; done
  for v in hf hf-tmp hf-aliases oci oci-tmp oci-aliases registry; do "$D" volume rm -f "$RUN-$v" >/dev/null 2>&1 || true; done
  rm -rf "$TMP"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
for tool in helm yq jq curl base64 "$D"; do type -P "$tool" >/dev/null || fail "$tool is required"; done
"$D" info >/dev/null 2>&1 || fail "the container runtime $D does not answer"
# unnamed: how many unnamed volumes (64 hex characters) no container uses. Printed before and after the run, not
# compared: other jobs on a shared daemon (the CI runners run several at once) make and leave such volumes too.
unnamed() {
  local l
  l="$("$D" volume ls -q --filter dangling=true)" || fail "the runtime does not list its volumes"
  printf '%s\n' "$l" | grep -c -E '^[0-9a-f]{64}$' || true
}
UNNAMED_BEFORE="$(unnamed)"
PODMAN=false
if "$D" --version 2>/dev/null | grep -i podman >/dev/null; then PODMAN=true; fi
TLS=()
if $PODMAN; then TLS=(--tls-verify=false); fi

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi
SERVE=(--set home=true --set enabled=true --set networkPolicy.hubEgress=true)
helm template speech . --namespace model-serving "${SERVE[@]}" --show-only templates/deployment.yaml > "$TMP/hf.yaml"
helm template speech . --namespace model-serving "${SERVE[@]}" --show-only templates/configmap.yaml > "$TMP/cm.yaml"
yq '.data."model_aliases.json"' "$TMP/cm.yaml" > "$TMP/hf-aliases.json"
yq '.binaryData."function-test-sample"' "$TMP/cm.yaml" | base64 -d > "$TMP/sample.ogg"
# The function test's script as Kubernetes hands it to the shell, with its /tmp moved under $TMP/ft.
helm template speech . --namespace model-serving "${SERVE[@]}" --show-only templates/tests/function-test.yaml \
  | yq '.spec.template.spec.containers[0].args[0]' | sed -e "s#/tmp/#$TMP/ft/#g" > "$TMP/ft.sh"
NAME="$(yq '.model.servedName' values.yaml)"
SRC="$(yq '.model.source' values.yaml | sed 's#^hf://##')"
REV="$(yq '.model.revision' values.yaml)"
UID_GID="$(yq '.spec.template.spec.securityContext.runAsUser' "$TMP/hf.yaml"):$(yq '.spec.template.spec.securityContext.runAsGroup' "$TMP/hf.yaml")"
# The digest names the image; a runtime that refuses a tag beside a digest gets the digest alone.
image_of() { yq "$1" "$2" | sed -E 's#:[^/@]+@sha256:#@sha256:#'; }

# volume <suffix>: an empty volume $RUN-<suffix> the Pod's group may write, as fsGroup makes it.
volume() {
  "$D" volume create "${LABEL[@]}" "$RUN-$1" >/dev/null
  "$D" run "${LABEL[@]}" --rm -v "$RUN-$1:/v" "$BUSYBOX" chown "$UID_GID" /v
}
# put_in <suffix> <name> <file>: the file of this script, sent on the standard input, as <name> in a new volume $RUN-<suffix>.
put_in() {
  "$D" volume create "${LABEL[@]}" "$RUN-$1" >/dev/null
  "$D" run "${LABEL[@]}" --rm -i --name "$RUN-put" -v "$RUN-$1:/v" "$BUSYBOX" sh -c 'cat > "/v/$1" && chmod a+r "/v/$1"' put_in "$2" < "$3"
}
# own_volumes <container>: every volume the container mounts is a volume of this run, by its name; none is one the
# runtime made for a VOLUME of the image (an unnamed volume, which a removal by name would miss).
own_volumes() {
  local m n=0
  while IFS= read -r m; do
    [ -n "$m" ] || continue
    case "$m" in "$RUN"-*) n=$((n + 1)) ;; *) fail "the container $1 mounts a volume that is not one of this run: $m" ;; esac
  done < <("$D" inspect -f '{{range .Mounts}}{{if eq .Type "volume"}}{{println .Name}}{{end}}{{end}}' "$1")
  [ "$n" -gt 0 ] || fail "the runtime reports no volume of the container $1"
}
# daemon_path <volume>: the folder of a volume of this run on the daemon's own host.
daemon_path() {
  local p
  case "$1" in "$RUN"-*) ;; *) fail "daemon_path: $1 is not a volume of this run" ;; esac
  p="$("$D" volume inspect -f '{{.Mountpoint}}' "$1")"
  [[ "$p" == /* ]] || fail "daemon_path: the runtime reports no folder for the volume $1: $p"
  printf '%s\n' "$p"
}
# init <render> <index> <suffix> [runtime args...]: one init container as the render describes it: its image,
# command, arguments, environment, user and read-only root, with the weights volume $RUN-<suffix> and /tmp.
init() {
  local r=$1 k=".spec.template.spec.initContainers[$2]" vol=$3 line env=() cmd=() f j
  shift 3
  [ "$(yq "$k.securityContext.readOnlyRootFilesystem" "$r")" = "true" ] || fail "init container $2 no longer runs on a read-only root"
  while IFS= read -r line; do env+=(-e "$line"); done < <(yq "($k.env // [])[] | .name + \"=\" + .value" "$r")
  # One word per element: an argument may be a script of several lines.
  for f in command args; do
    for ((j = 0; j < $(yq "($k.$f // []) | length" "$r"); j++)); do cmd+=("$(yq "${k}.${f}[${j}]" "$r")"); done
  done
  "$D" run "${LABEL[@]}" --rm --name "$RUN-init" "$@" --read-only -v "$RUN-$vol-tmp:/tmp" -v "$RUN-$vol:/models" --cap-drop ALL --security-opt no-new-privileges --user "$UID_GID" \
    "${env[@]}" --entrypoint "${cmd[0]}" "$(image_of "$k.image" "$r")" "${cmd[@]:1}"
}
# serve <render> <suffix> <aliases file>: the server container $RUN-<suffix> as the render describes it, with the weights
# volume $RUN-<suffix> read-only. The alias file sits in the volume $RUN-<suffix>-aliases and is bound, from the folder the
# daemon reports for that volume, to the one path the render mounts it at.
serve() {
  local r=$1 c='.spec.template.spec.containers[0]' env=() line dst
  local vdir
  while IFS= read -r line; do env+=(-e "$line"); done < <(yq "$c.env[] | .name + \"=\" + .value" "$r")
  [ "$(yq "$c.securityContext.readOnlyRootFilesystem" "$r")" = "true" ] || fail "the render no longer asks for a read-only root"
  [ "$(yq "$c.volumeMounts[0].readOnly" "$r")" = "true" ] || fail "the render no longer mounts the weights read-only"
  dst="$(yq "$c.volumeMounts[2].mountPath" "$r")"
  put_in "$2-aliases" "${dst##*/}" "$3"
  vdir="$(daemon_path "$RUN-$2-aliases")"
  "$D" run "${LABEL[@]}" -d --name "$RUN-$2" --read-only -v "$RUN-$2-tmp:/tmp" -v "$RUN-$2:$(yq "$c.volumeMounts[0].mountPath" "$r"):ro" \
    --mount "type=bind,src=$vdir/${dst##*/},dst=$dst,readonly" \
    --memory "$(yq "$c.resources.limits.memory" "$r" | sed "s/Gi$/g/")" --cap-drop ALL --security-opt no-new-privileges --user "$UID_GID" \
    -w "$(yq "$c.workingDir" "$r")" -p "127.0.0.1::$(yq "$c.ports[0].containerPort" "$r")" "${env[@]}" "$(image_of "$c.image" "$r")" >/dev/null
  own_volumes "$RUN-$2"
}
# judge <container> <what> <render>: waits up to 600 seconds for the start-up probe's path, then transcribes the sample.
judge() {
  local c=$1 what=$2 port url code="" probe t0 text
  port="$("$D" port "$c" 8000/tcp)"
  port="${port%%$'\n'*}"
  port="${port##*:}"
  url="http://127.0.0.1:$port/v1/audio/transcriptions"
  probe="http://127.0.0.1:$port$(yq '.spec.template.spec.containers[0].startupProbe.httpGet.path' "$3")"
  for _ in $(seq 120); do
    if [ "$("$D" inspect -f '{{.State.Running}}' "$c")" != "true" ]; then
      "$D" logs --tail 40 "$c" >&2 2>&1 || true
      fail "$what: the server exited ($("$D" inspect -f 'exit code {{.State.ExitCode}}, killed for memory {{.State.OOMKilled}}' "$c"))"
    fi
    code="$(curl -s -o /dev/null -w '%{http_code}' "$probe" || true)"
    [ "$code" = "200" ] && break
    sleep 5
  done
  [ "$code" = "200" ] || { "$D" logs --tail 40 "$c" >&2 2>&1 || true; fail "$what: GET $probe (the start-up probe) did not answer 200 within 600 seconds"; }
  t0=$SECONDS
  code="$(curl -sS --max-time 300 -o "$TMP/answer.json" -w '%{http_code}' -F "file=@$TMP/sample.ogg;type=audio/ogg" -F "model=$NAME" -F language=en -F response_format=json "$url")"
  [ "$code" = "200" ] || { "$D" logs --tail 40 "$c" >&2 2>&1 || true; fail "$what: POST /v1/audio/transcriptions for $NAME answered $code: $(head -c 300 "$TMP/answer.json")"; }
  text="$(jq -r 'if (.text | type) == "string" then .text else "" end' "$TMP/answer.json")"
  printf '%s' "$text" | tr '[:upper:]' '[:lower:]' | grep -F americans >/dev/null || fail "$what: the transcription lacks the sample's word (americans): $(head -c 300 "$TMP/answer.json")"
  echo "  $what: $NAME transcribed the sample in $((SECONDS - t0)) seconds, the model load included: $text"
  # The rendered function test, run as its Pod runs it, against this server: it must pass.
  mkdir -p "$TMP/ft"
  env BASE_URL="http://127.0.0.1:$port/v1" HEALTH_URL="$probe" MODEL="$NAME" SAMPLE="$TMP/sample.ogg" bash "$TMP/ft.sh" > "$TMP/ft.out" 2>&1 \
    || fail "$what: the rendered function test failed against the server: $(tail -n 1 "$TMP/ft.out")"
  grep -q "^FUNCTION-TEST pass bp-speech $NAME " "$TMP/ft.out" || fail "$what: the rendered function test printed no pass line: $(tail -n 1 "$TMP/ft.out")"
  echo "  $what: $(tail -n 1 "$TMP/ft.out")"
  code="$(curl -sS --max-time 60 -o "$TMP/other.json" -w '%{http_code}' -F "file=@$TMP/sample.ogg;type=audio/ogg" -F "model=whisper-1" "$url")"
  [ "$code" = "404" ] || fail "$what: a model the alias file does not name answered $code, not 404: $(head -c 300 "$TMP/other.json")"
}

echo "[model-load] Case 1: the hf:// model fetched at its revision by the rendered init container, then served"
volume hf
volume hf-tmp
"$D" run "${LABEL[@]}" --rm -v "$RUN-hf-tmp:/v" "$BUSYBOX" chmod 1777 /v
[ "$(yq '.spec.template.spec.initContainers[0].name' "$TMP/hf.yaml")" = "model" ] || fail "the hf:// render has no fetch"
init "$TMP/hf.yaml" 0 hf || fail "the rendered fetch failed"
DIR="models--${SRC%%/*}--${SRC#*/}"
[ "$("$D" run "${LABEL[@]}" --rm -v "$RUN-hf:/m:ro" "$BUSYBOX" cat "/m/hf/$DIR/refs/main")" = "$REV" ] || fail "refs/main does not name the pinned revision $REV"
"$D" run "${LABEL[@]}" --rm -v "$RUN-hf:/m:ro" "$BUSYBOX" sh -c "cd /m/hf/$DIR/snapshots && ls" > "$TMP/snapshots.txt"
[ "$(cat "$TMP/snapshots.txt")" = "$REV" ] || fail "the cache holds other snapshots than $REV: $(tr '\n' ' ' < "$TMP/snapshots.txt")"
serve "$TMP/hf.yaml" hf "$TMP/hf-aliases.json"
judge "$RUN-hf" "hf://" "$TMP/hf.yaml"
"$D" rm -f -v "$RUN-hf" >/dev/null
"$D" volume rm -f "$RUN-hf-aliases" >/dev/null

echo "[model-load] Case 2: an oci:// model image pulled by digest from a registry, laid out, copied, then served read-only"
# The registry image declares a VOLUME for its storage: given none, the runtime would make an unnamed volume that
# holds the pushed model and outlives the container. It gets a volume of this run, removed by its name.
volume registry
"$D" run "${LABEL[@]}" -d --name "$RUN-registry" -v "$RUN-registry:/var/lib/registry" -p 127.0.0.1::5000 "$REGISTRY_IMAGE" >/dev/null
[ "$("$D" inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/registry"}}{{.Type}} {{.Name}}{{end}}{{end}}' "$RUN-registry")" = "volume $RUN-registry" ] \
  || fail "the registry's storage is not the volume $RUN-registry"
own_volumes "$RUN-registry"
RP="$("$D" port "$RUN-registry" 5000/tcp)"
RP="${RP%%$'\n'*}"
RP="${RP##*:}"
# The fetched snapshot, its links resolved, inside a container, then out of it by the runtime's copy.
"$D" run "${LABEL[@]}" --name "$RUN-ctx" -v "$RUN-hf:/models:ro" "$BUSYBOX" \
  sh -c "mkdir /out && cp -RL /models/hf/$DIR/snapshots/$REV /out/model && chmod -R a+rX /out/model"
own_volumes "$RUN-ctx"
mkdir -p "$TMP/ctx"
"$D" cp "$RUN-ctx:/out/model" "$TMP/ctx/model"
"$D" rm -f -v "$RUN-ctx" >/dev/null
"$D" volume rm -f "$RUN-hf" >/dev/null
printf 'FROM %s AS tools\nFROM scratch\nCOPY --from=tools /bin/busybox /bin/cp\nCOPY model /model\n' "$BUSYBOX" > "$TMP/ctx/Containerfile"
BUILT="127.0.0.1:$RP/speech-test/whisper:packed"
"$D" build "${LABEL[@]}" -q -f "$TMP/ctx/Containerfile" -t "$BUILT" "$TMP/ctx" >/dev/null
(cd "$TMP/ctx/model" && find . -type f | LC_ALL=C sort | xargs md5sum) > "$TMP/packed.sums"
rm -rf "$TMP/ctx"
"$D" push -q "${TLS[@]}" "$BUILT" >/dev/null
# A runtime with the containerd image store pushes an image index (the image and its attestation): the registry
# answers a manifest request only for the kinds the Accept header names, so it names the index kinds too.
DIGEST="$(curl -sI -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
  "http://127.0.0.1:$RP/v2/speech-test/whisper/manifests/packed" | tr -d '\r' | sed -n 's/^[Dd]ocker-[Cc]ontent-[Dd]igest: //p')"
[[ "$DIGEST" =~ ^sha256:[a-f0-9]{64}$ ]] || fail "the registry gave no digest for the model image"
# The runtime finds the run's objects that exist now by the run's label, else the check by label at the end proves nothing.
[ "$("$D" ps -a --filter "label=io.openova.ci.run=$RUN" --format '{{.Names}}')" = "$RUN-registry" ] || fail "the runtime does not find the registry container by the run's label"
[ "$("$D" volume ls -q --filter "label=io.openova.ci.run=$RUN" | LC_ALL=C sort | tr '\n' ' ')" = "$RUN-hf-tmp $RUN-registry " ] || fail "the runtime does not find the run's two volumes, and only them, by its label"
[ "$("$D" images --filter "label=io.openova.ci.run=$RUN" --format '{{.Repository}}:{{.Tag}}' | grep -c -x -F -- "$BUILT")" = 1 ] || fail "the runtime does not find the model image by the run's label"
"$D" rmi -f "$BUILT" >/dev/null
BUILT=""
helm template speech . --namespace model-serving --set home=true --set enabled=true \
  --set "model.source=oci://localhost/speech-test/whisper@$DIGEST" --set model.revision=null \
  --show-only templates/deployment.yaml > "$TMP/oci.yaml"
helm template speech . --namespace model-serving --set home=true --set enabled=true \
  --set "model.source=oci://localhost/speech-test/whisper@$DIGEST" --set model.revision=null \
  --show-only templates/configmap.yaml | yq '.data."model_aliases.json"' > "$TMP/oci-aliases.json"
SNAP="${DIGEST#sha256:}"
SNAP="${SNAP:0:40}"
volume oci
volume oci-tmp
"$D" run "${LABEL[@]}" --rm -v "$RUN-oci-tmp:/v" "$BUSYBOX" chmod 1777 /v
[ "$(yq '.spec.template.spec.initContainers[0].name' "$TMP/oci.yaml")" = "model-layout" ] || fail "the oci:// render has no layout"
[ "$(yq '.spec.template.spec.initContainers[1].image' "$TMP/oci.yaml")" = "localhost/speech-test/whisper@$DIGEST" ] || fail "the copy does not pull the model image by digest"
# The rendered copy, with the registry host given its port: the digest names the same image.
sed -i "s#image: \"localhost/#image: \"127.0.0.1:$RP/#" "$TMP/oci.yaml"
PULLED="127.0.0.1:$RP/speech-test/whisper@$DIGEST"
for pass in first second; do
  init "$TMP/oci.yaml" 0 oci || fail "the $pass layout failed"
  init "$TMP/oci.yaml" 1 oci "${TLS[@]}" || fail "the $pass copy of the model image failed"
done
[ "$("$D" run "${LABEL[@]}" --rm -v "$RUN-oci:/m:ro" "$BUSYBOX" cat /m/hf/models--oci--model/refs/main)" = "$SNAP" ] || fail "refs/main does not name the snapshot $SNAP"
"$D" run "${LABEL[@]}" --rm -v "$RUN-oci:/m:ro" "$BUSYBOX" sh -c "cd /m/hf/models--oci--model/snapshots/$SNAP && find . -type f | sort | xargs md5sum" > "$TMP/copied.sums"
cmp -s "$TMP/packed.sums" "$TMP/copied.sums" || fail "the copied files differ from the packed ones"
echo "  $(wc -l < "$TMP/copied.sums") files copied from $DIGEST"
serve "$TMP/oci.yaml" oci "$TMP/oci-aliases.json"
judge "$RUN-oci" "oci://" "$TMP/oci.yaml"

echo "[model-load] Clean-up: nothing of the run is left, by name or by label"
cleanup
# By name: every container and volume of the run is named $RUN-<suffix>. By label: the images too (the model image
# carries the run's labels from its build, so the copy pulled by digest does as well).
for kind in container volume image; do
  case $kind in
    container) NAMES="$("$D" ps -a --format '{{.Names}}')" && BY_LABEL="$("$D" ps -a -q --filter "label=io.openova.ci.run=$RUN")" ;;
    volume) NAMES="$("$D" volume ls -q)" && BY_LABEL="$("$D" volume ls -q --filter "label=io.openova.ci.run=$RUN")" ;;
    image) NAMES="" && BY_LABEL="$("$D" images -q --filter "label=io.openova.ci.run=$RUN")" ;;
  esac || fail "the runtime does not list its ${kind}s"
  LEFT="$(printf '%s\n' "$NAMES" | grep -F -- "$RUN" || true)"
  [ -z "$LEFT" ] || fail "a $kind of the run is left: $(printf '%s' "$LEFT" | tr '\n' ' ')"
  [ -z "$BY_LABEL" ] || fail "a $kind labelled with the run is left: $(printf '%s' "$BY_LABEL" | tr '\n' ' ')"
done
echo "  no container, volume or image of the run is left; unnamed volumes no container uses: $UNNAMED_BEFORE before the run, $(unnamed) after"
echo "model-load: all cases passed"
