#!/bin/sh
# values-image-pins.sh - the first-party image pins of chart values files, one ref a line.
#
# The registry warm-up (.github/workflows/warmup-bastion-harbor.yaml) copies, besides the list of
# a fresh install, the images an Organization installs later: every image block of a platform/**
# or products/** values.yaml whose repository: is ghcr.io/openova-io/openova/<name>, quoted or
# not. Each such block gives one ref, made ONLY of the keys of that block:
#   a digest: (with or without a tag:)                   <repository>@<digest>
#   a tag: only                                          <repository>:<tag>
#   a tag: that is empty, latest or a placeholder, and
#   no digest:                                           no ref (not a pin, as the warm-up always had it)
#   neither a tag: nor a digest:                         an error naming file, line and repository
# A digest is the reference whenever the block has one, the tree's rule for a tag with a digest:
# the cutover's harbor-prewarm turns name:tag@digest into name@digest before skopeo, which refuses a ref with
# both (#4955, normalize_ref of 03-harbor-prewarm-job.yaml; containerd pulls such a ref by its
# digest); tools/guards/cmd/image-path (splitRef) probes it by the digest.
#
# The block is the mapping that holds the repository: key: it ends at the first line of a lower
# indentation, or at the next list item ("- ") of its own indentation. A repository is never
# paired with a key outside its block; a comment is never read. Until 1 Dec 2026 the warm-up's
# own pattern took the FIRST tag: after the repository: line wherever it stood: the meter of
# bp-model-gateway, pinned by digest only (#9249), took v1.7.0, the tag of the proxy image below
# it, and every warm-up failed on services-model-meter:v1.7.0, a tag ghcr never had.
#
# Usage: values-image-pins.sh FILE...     the refs to stdout, in the order of their blocks; exit 1
#                                         when a block of a first-party repository could not be
#                                         read (stderr names it; the other refs are still printed)
#        values-image-pins.sh --self-test  the cases below, no network
set -u

pins() {
  awk -v Q="'" '
    function indent(s) { match(s, /^ */); return RLENGTH }
    function clean(v) { gsub("[\"" Q "]", "", v); sub(/[ \t]*#.*$/, "", v); gsub(/[ \t]/, "", v); return v }
    # closeabove x: every open mapping of an indentation above x ends.
    function closeabove(x,   j) { for (j in open) if (j + 0 > x) { fin(open[j]); delete open[j] } }
    function fin(id,   r, t, g) {
      if (!(id in repo)) return
      r = repo[id]; g = dig[id]; t = tag[id]
      if (g != "") {
        if (g ~ /^sha256:[0-9a-f]+$/ && length(g) == 71) res[id] = r "@" g
        else err[id] = where[id] ": the digest of " r " is \"" g "\", not sha256:<64 hex digits>"
      } else if (id in hastag) {
        if (t != "" && t != "latest" && t !~ /placeholder/) res[id] = r ":" t
      } else if (!(id in hasdig)) {
        err[id] = where[id] ": the image block of " r " has neither a tag: nor a digest:"
      }
    }
    BEGIN {
      n = 0; keyre = "^[\"" Q "]?[A-Za-z0-9_./-]+[\"" Q "]?[ \t]*:([ \t]|$)"
      fprepo = "repository:[ \t]*[\"" Q "]?ghcr\\.io/openova-io/openova/"
    }
    FNR == 1 { closeabove(-1) }
    {
      line = $0; sub(/\r$/, "", line)
      if (line ~ /^[ \t]*(#.*)?$/) next
      if (line ~ /^(---|\.\.\.)([ \t]|$)/) { closeabove(-1); next }
      d = indent(line); rest = substr(line, d + 1); k = d; item = 0
      if (rest ~ /^-([ \t]|$)/) { item = 1; match(rest, /^-[ \t]*/); k = d + RLENGTH; rest = substr(rest, RLENGTH + 1) }
      iskey = match(rest, keyre)
      key = iskey ? substr(rest, 1, RLENGTH) : ""; sub(/[ \t]*:([ \t])*$/, "", key); gsub("[\"" Q "]", "", key)
      restnc = rest; sub(/[ \t]+#.*$/, "", restnc)
      if (key != "repository" && restnc ~ fprepo) {
        # A first-party repository: that is not the key of its line (a flow mapping, a list of
        # one line) has no block this reader can bound: named, never guessed.
        err[++n] = FILENAME ":" FNR ": a first-party repository: that is not a key of a block of its own (a flow mapping?): " rest
      }
      if (!iskey) { closeabove(d); next }
      closeabove(item ? d : k)
      if (!(k in open)) open[k] = ++n
      id = open[k]
      val = clean(substr(rest, RLENGTH + 1))
      if (key == "repository") {
        if (val ~ /^ghcr\.io\/openova-io\/openova\/[A-Za-z0-9._\/-]+$/) { repo[id] = val; where[id] = FILENAME ":" FNR }
        else if (val ~ /^ghcr\.io\/openova-io\/openova\//) err[id] = FILENAME ":" FNR ": the repository " val " is not a bare name (a tag or a digest is its own key)"
      } else if (key == "tag") { tag[id] = val; hastag[id] = 1 }
      else if (key == "digest") { dig[id] = val; hasdig[id] = 1 }
    }
    END {
      closeabove(-1); bad = 0
      for (i = 1; i <= n; i++) {
        if (i in res) print res[i]
        if (i in err) { print err[i] > "/dev/stderr"; bad = 1 }
      }
      exit bad
    }' "$@"
}

self_test() {
  T=$(mktemp -d) || exit 2
  trap 'rm -rf "$T"' EXIT
  fail=0
  case_() { # case_ <label> <want-rc> <file> <stdout-want, one ref a line or empty> [<stderr-must-contain>]
    rc=0; pins "$3" >"$T/out" 2>"$T/err" || rc=$?
    out=$(sort "$T/out"); want=$(printf '%s' "$4" | sort)
    if [ "$rc" = "$2" ] && [ "$out" = "$want" ] && { [ -z "${5:-}" ] || grep -qF -- "$5" "$T/err"; }; then
      echo "  ok   $1"
    else
      echo "  FAIL $1 (rc=$rc want $2)"; echo "       stdout: $(printf '%s' "$out" | tr '\n' ' ')"
      echo "       want:   $(printf '%s' "$want" | tr '\n' ' ')"; sed 's/^/       stderr: /' "$T/err"; fail=1
    fi
  }
  D=sha256:23698cf723447ff5b147b7e0d2c5ec7036327e8ac212b1895df2c42f55142662
  P=sha256:60216aafb03d37f94e952ff3d51d2f630a65b10ecaebdc0a864882f92610c45b
  echo "== self-test: each block gives the ref of its own keys =="
  # The shape of platform/model-gateway/chart/values.yaml: the meter by digest only, then an
  # image of another registry with a tag and a digest.
  cat >"$T/model-gateway.yaml" <<EOF
meter:
  spoolSize: 1Gi
  # The image of core/services/model-meter, by digest.
  image:
    repository: ghcr.io/openova-io/openova/services-model-meter
    digest: $D

openbao:
  address: http://openbao.openbao.svc.cluster.local:8200

imagePullSecrets:
  - name: ghcr-pull

proxy:
  image:
    registry: harbor.openova.io/proxy-ghcr/agentgateway
    repository: agentgateway
    tag: v1.7.0
    digest: $P
EOF
  case_ "a digest-only image followed by another image's tag -> by digest, never that tag" 0 "$T/model-gateway.yaml" \
    "ghcr.io/openova-io/openova/services-model-meter@$D"
  cat >"$T/quoted.yaml" <<EOF
image:
  tag: "1.2.0"   # the tag stands above the repository in its block
  repository: "ghcr.io/openova-io/openova/continuum-controller"
sidecar:
  repository: 'ghcr.io/openova-io/openova/services-metering-sidecar'
  tag: '41e02c8'
other:
  tag: "9.9.9"
EOF
  case_ "a quoted repository takes the tag of its own block, above or below it" 0 "$T/quoted.yaml" \
    "ghcr.io/openova-io/openova/continuum-controller:1.2.0
ghcr.io/openova-io/openova/services-metering-sidecar:41e02c8"
  cat >"$T/both.yaml" <<EOF
image:
  repository: ghcr.io/openova-io/openova/catalyst-catalog
  tag: 1e624f7
  digest: "$D"
EOF
  case_ "a tag and a digest together -> the digest is the reference" 0 "$T/both.yaml" \
    "ghcr.io/openova-io/openova/catalyst-catalog@$D"
  cat >"$T/neither.yaml" <<EOF
controller:
  image:
    repository: ghcr.io/openova-io/openova/organization-controller
    pullPolicy: IfNotPresent
  replicas: 1
worker:
  image:
    repository: ghcr.io/openova-io/openova/projector
    tag: b62be17
EOF
  case_ "a block with neither a tag nor a digest is an error by name, the other pins still listed" 1 "$T/neither.yaml" \
    "ghcr.io/openova-io/openova/projector:b62be17" \
    "neither.yaml:3: the image block of ghcr.io/openova-io/openova/organization-controller has neither a tag: nor a digest:"
  cat >"$T/items.yaml" <<EOF
images:
  - repository: ghcr.io/openova-io/openova/openclaw-runtime
    tag: 08a0bb3
  - repository: ghcr.io/openova-io/openova/openclaw-controller
    resources:
      tag: nested
  -   name: x
    tag: be9eb70
EOF
  case_ "a list item ends the block before it; a nested tag is not the block's" 1 "$T/items.yaml" \
    "ghcr.io/openova-io/openova/openclaw-runtime:08a0bb3" \
    "the image block of ghcr.io/openova-io/openova/openclaw-controller has neither"
  cat >"$T/skip.yaml" <<EOF
# repository: ghcr.io/openova-io/openova/commented-out
a:
  repository: ghcr.io/openova-io/openova/k8s-ws-proxy
  tag: ""
b:
  repository: ghcr.io/openova-io/openova/newapi-mirror
  tag: latest
c:
  repository: ghcr.io/openova-io/openova/wordpress-tenant-pg
  tag: "REPLACE-placeholder"
d:
  tag: 1.0
EOF
  case_ "an empty, latest or placeholder tag is no pin; a comment is never read" 0 "$T/skip.yaml" ""
  cat >"$T/bad.yaml" <<EOF
a:
  repository: ghcr.io/openova-io/openova/catalyst-api
  digest: sha256:0123
b: {repository: ghcr.io/openova-io/openova/useraccess-controller, tag: 5fa410d}
EOF
  case_ "a digest that is not sha256:<64 hex> and a flow mapping are errors by name" 1 "$T/bad.yaml" "" \
    "the digest of ghcr.io/openova-io/openova/catalyst-api is \"sha256:0123\""
  case_ "  and the flow mapping is named" 1 "$T/bad.yaml" "" "bad.yaml:4: a first-party repository: that is not a key of a block of its own"
  if [ "$fail" -ne 0 ]; then echo "SELF-TEST FAILED"; exit 1; fi
  echo "SELF-TEST PASSED - every block gives the ref of its own keys: a digest as <repository>@<digest>, a tag as <repository>:<tag>, never another block's tag, and a block with neither is an error by name."
}

case "${1:-}" in
  --self-test) self_test ;;
  ""|-h|--help) sed -n '2,28p' "$0"; [ -n "${1:-}" ] ;;
  *) pins "$@" ;;
esac
