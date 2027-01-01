#!/usr/bin/env bash
# upgrade-filled-registry.sh - an upgrade of Harbor keeps what a registry holds
# (INF-638), and so does the way back from it (INF-648, docs/RUNBOOKS.md 2.42).
# It needs a running registry, so no chart test runs it: the acceptance of an
# environment calls it, `fill` before the upgrade, `verify` after it, and `back`
# after the way back.
#
#   fill    writes a project of its own with an image, a robot, a tag retention
#           rule and an immutable tag rule, pulls the image back, and records
#           every project, robot and rule of the registry in <state dir>.
#   verify  reads them again: none is missing or changed; the image of `fill` is
#           pulled with the login of the robot of `fill`, a new image is pushed
#           and pulled, and the version is the one asked for.
#   back    the registry runs the version of `fill` again, and the same holds: each
#           project, robot and rule, the image of `fill` with the robot's login, a
#           new image. What `verify` pushed after the restored time has no record.
#   clean   removes what `fill` wrote.
#
# Usage: HARBOR_URL=https://<registry> HARBOR_LOGIN_FILE=<file> \
#          bash upgrade-filled-registry.sh fill|verify|back|clean <state dir> [version]
#   HARBOR_LOGIN_FILE is a curl configuration with the administrator's login,
#   one line `user = "admin:..."`; it is never printed. <state dir> holds the
#   robot's login: keep it private, remove it after `clean`.
# Exit: 0 proven; 1 something is lost, changed or refused; 2 usage.
set -euo pipefail

usage() { sed -n '/^# Usage/,/^# Exit/s/^# \{0,1\}//p' "$0" >&2; exit 2; }
[ $# -ge 2 ] || usage
step="$1" state="$2" version="${3:-}"
: "${HARBOR_URL:?}" "${HARBOR_LOGIN_FILE:?}"
[ -r "$HARBOR_LOGIN_FILE" ] || usage
umask 077
mkdir -p "$state"
api="$HARBOR_URL/api/v2.0"
project=inf638-upgrade
failed=0
die() { echo "FAIL: $*" >&2; exit 1; }
fail() { echo "FAIL: $*" >&2; failed=1; }
pass() { echo "PASS: $*"; }

admin() { curl -sS --fail-with-body --max-time 60 --config "$HARBOR_LOGIN_FILE" -H 'Content-Type: application/json' "$@"; }

# Every item of a list, over all its pages, as one JSON array.
all() { # <path with a query>
  local page=1 got
  : > "$state/pages"
  while :; do
    got="$(admin "$api/$1&page=$page&page_size=100")" || return 1
    printf '%s\n' "$got" >> "$state/pages"
    [ "$(jq length <<< "$got")" -eq 100 ] || break
    page=$((page + 1))
  done
  jq -s 'add // []' "$state/pages"
}

# What must survive: no time stamp, no count and no field that a later version adds.
record() { # <file>
  local name id retention
  all 'projects?with_detail=true' > "$state/projects" || die "the projects cannot be read"
  all 'robots?sort=id' > "$state/robots" || die "the robots cannot be read"
  : > "$state/rules"
  while read -r id name retention; do
    admin "$api/projects/$id/immutabletagrules?page_size=100" |
      jq -c --arg p "$name" '{project: $p, immutable: [.[] | {id, disabled: (.disabled // false), action, template, tag_selectors, scope_selectors}]}' >> "$state/rules" ||
      die "the immutable rules of $name cannot be read"
    [ "$retention" = - ] || admin "$api/retentions/$retention" |
      jq -c --arg p "$name" '{project: $p, retention: {id, algorithm, trigger: {kind: .trigger.kind, cron: .trigger.settings.cron}, rules: [.rules[] | {disabled: (.disabled // false), action, template, params, tag_selectors, scope_selectors}]}}' >> "$state/rules" ||
      die "the retention rule of $name cannot be read"
  done < <(jq -r '.[] | "\(.project_id) \(.name) \(.metadata.retention_id // "-")"' "$state/projects")
  jq -n --slurpfile p "$state/projects" --slurpfile r "$state/robots" --slurpfile u "$state/rules" '
    ([$p[0][] | {("project " + .name): {id: .project_id, registry: (.registry_id // 0), public: .metadata.public}}]
     + [$r[0][] | {("robot " + .name): {id, level, disable: (.disable // false), expires_at,
          permissions: ([.permissions[]? | {kind, namespace, access: ([.access[] | .resource + ":" + .action] | sort)}] | sort_by(.kind, .namespace))}}]
     + [$u[] | {("rules " + .project + (if .immutable then " immutable" else " retention" end)): .}]) | add // {}' > "$1"
}

token() { # <curl config with a login> <repository> <actions>: a curl config with the token
  curl -sS --fail-with-body --max-time 60 --config "$1" "$HARBOR_URL/service/token?service=harbor-registry&scope=repository:$2:$3" |
    jq -er '"header = \"Authorization: Bearer \(.token)\""'
}

# Pushes an image of one small layer, as every client does: blobs, then the manifest.
push() { # <repository> <tag>
  local file digest place mark
  token "$HARBOR_LOGIN_FILE" "$1" pull,push > "$state/push" || return 1
  printf 'layer of %s:%s\n' "$1" "$2" > "$state/layer"
  printf '{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":["sha256:%s"]}}' \
    "$(sha256sum "$state/layer" | cut -d' ' -f1)" > "$state/config"
  for file in layer config; do
    digest="sha256:$(sha256sum "$state/$file" | cut -d' ' -f1)"
    place="$(curl -sS --fail --max-time 60 --config "$state/push" -X POST -o /dev/null -D - "$HARBOR_URL/v2/$1/blobs/uploads/" |
      tr -d '\r' | sed -n 's/^[Ll]ocation: //p')"
    [ -n "$place" ] || return 1
    case "$place" in /*) place="$HARBOR_URL$place" ;; esac
    case "$place" in *\?*) mark='&' ;; *) mark='?' ;; esac
    curl -sS --fail-with-body --max-time 60 --config "$state/push" -X PUT -H 'Content-Type: application/octet-stream' \
      --data-binary "@$state/$file" "$place${mark}digest=$digest" || return 1
  done
  jq -nc --arg l "sha256:$(sha256sum "$state/layer" | cut -d' ' -f1)" --argjson ls "$(stat -c %s "$state/layer")" \
    --arg c "sha256:$(sha256sum "$state/config" | cut -d' ' -f1)" --argjson cs "$(stat -c %s "$state/config")" \
    '{schemaVersion: 2, mediaType: "application/vnd.oci.image.manifest.v1+json",
      config: {mediaType: "application/vnd.oci.image.config.v1+json", digest: $c, size: $cs},
      layers: [{mediaType: "application/vnd.oci.image.layer.v1.tar", digest: $l, size: $ls}]}' > "$state/manifest"
  curl -sS --fail-with-body --max-time 60 --config "$state/push" -X PUT -H 'Content-Type: application/vnd.oci.image.manifest.v1+json' \
    --data-binary "@$state/manifest" "$HARBOR_URL/v2/$1/manifests/$2"
}

# Pulls an image with a login: the manifest and each blob, every one by its digest.
pull() { # <curl config with a login> <repository> <tag>
  local digest
  token "$1" "$2" pull > "$state/pull" || return 1
  curl -sS --fail-with-body --max-time 60 --config "$state/pull" -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
    "$HARBOR_URL/v2/$2/manifests/$3" > "$state/pulled" || return 1
  while read -r digest; do
    curl -sSL --fail --max-time 60 --config "$state/pull" "$HARBOR_URL/v2/$2/blobs/$digest" > "$state/blob" || return 1
    [ "sha256:$(sha256sum "$state/blob" | cut -d' ' -f1)" = "$digest" ] || return 1
  done < <(jq -r '.config.digest, .layers[].digest' "$state/pulled")
}

case "$step" in
fill)
  [ ! -e "$state/before.json" ] || die "$state holds a record already"
  admin -X POST "$api/projects" --data "{\"project_name\":\"$project\",\"metadata\":{\"public\":\"false\"}}" || die "no project"
  id="$(admin "$api/projects/$project" | jq -er .project_id)"
  push "$project/kept" one || die "the image is not pushed"
  admin -X POST "$api/robots" --data "{\"name\":\"$project\",\"level\":\"system\",\"duration\":-1,\"permissions\":[{\"kind\":\"project\",\"namespace\":\"$project\",\"access\":[{\"resource\":\"repository\",\"action\":\"pull\"}]}]}" |
    jq -er '"user = \"\(.name):\(.secret)\""' > "$state/robot" || die "no robot"
  admin -X POST "$api/projects/$id/immutabletagrules" --data '{"disabled":false,"action":"immutable","template":"immutable_template","tag_selectors":[{"kind":"doublestar","decoration":"matches","pattern":"one"}],"scope_selectors":{"repository":[{"kind":"doublestar","decoration":"repoMatches","pattern":"**"}]}}' ||
    die "no immutable rule"
  admin -X POST "$api/retentions" --data "{\"algorithm\":\"or\",\"trigger\":{\"kind\":\"Schedule\",\"settings\":{\"cron\":\"0 0 3 * * *\"}},\"scope\":{\"level\":\"project\",\"ref\":$id},\"rules\":[{\"action\":\"retain\",\"template\":\"always\",\"tag_selectors\":[{\"kind\":\"doublestar\",\"decoration\":\"matches\",\"pattern\":\"**\"}],\"scope_selectors\":{\"repository\":[{\"kind\":\"doublestar\",\"decoration\":\"repoMatches\",\"pattern\":\"**\"}]}}]}" ||
    die "no retention rule"
  pull "$state/robot" "$project/kept" one || die "the image is not pulled before the upgrade"
  admin "$api/systeminfo" | jq -er .harbor_version > "$state/version"
  record "$state/before.json"
  for what in "project $project" "robot robot\$$project" "rules $project immutable" "rules $project retention"; do
    jq -e --arg k "$what" 'has($k)' "$state/before.json" > /dev/null || die "the record lacks '$what'"
  done
  pass "$(jq length "$state/before.json") projects, robots and rules recorded on $(cat "$state/version")"
  ;;
verify | back)
  [ -s "$state/before.json" ] || die "$state holds no record of fill"
  now="$(admin "$api/systeminfo" | jq -er .harbor_version)" || die "the registry does not answer"
  # Each step pushes a repository of its own, so that either can be run again.
  pushed=new
  if [ "$step" = back ]; then
    pushed=back
    version="$(cat "$state/version")"
    later="$(admin -o /dev/null -w '%{http_code}' "$api/projects/$project/repositories/new" 2> /dev/null)" || true
    case "$later" in
      404) pass "the push of after the upgrade has no record, as the guide says" ;;
      *) fail "the repository 'new' answers ${later:-nothing}, not 404: this is not the database of before the upgrade" ;;
    esac
  else
    [ "$now" != "$(cat "$state/version")" ] || fail "the registry still runs $now: nothing was upgraded"
  fi
  case "$now" in "$version"*) pass "the registry runs $now" ;; *) fail "the registry runs $now, not $version" ;; esac
  record "$state/after.json"
  lost="$(jq -rn --slurpfile b "$state/before.json" --slurpfile a "$state/after.json" \
    '$b[0] | to_entries[] | select($a[0][.key] != .value) | .key')" || die "the two records cannot be compared"
  if [ -z "$lost" ]; then pass "each of $(jq length "$state/before.json") projects, robots and rules is as before"
  else fail "missing or changed since fill:"; sed "s,^,  ," <<< "$lost" >&2; fi
  if pull "$state/robot" "$project/kept" one; then pass "the image of before is pulled with the login of before"
  else fail "the image of before is not pulled with the login of before"; fi
  if push "$project/kept" one > "$state/refusal" 2>&1; then fail "the immutable tag is overwritten: the rule is not in force"
  elif grep -qi immutable "$state/refusal"; then pass "the immutable rule is in force"
  else fail "the push over the immutable tag failed for another reason"; fi
  if push "$project/$pushed" two && pull "$HARBOR_LOGIN_FILE" "$project/$pushed" two; then pass "a new image is pushed and pulled"
  else fail "a new image is not pushed and pulled"; fi
  ;;
clean)
  robot="$(all 'robots?sort=id' | jq -r --arg n "robot\$$project" '.[] | select(.name == $n) | .id')"
  [ -z "$robot" ] || admin -X DELETE "$api/robots/$robot"
  id="$(admin "$api/projects/$project" | jq -er .project_id)"
  for rule in $(admin "$api/projects/$id/immutabletagrules" | jq -r '.[].id'); do
    admin -X DELETE "$api/projects/$id/immutabletagrules/$rule"
  done
  for repository in $(admin "$api/projects/$project/repositories" | jq -r '.[].name | sub("^[^/]*/"; "")'); do
    admin -X DELETE "$api/projects/$project/repositories/$repository"
  done
  admin -X DELETE "$api/projects/$project"
  pass "the test project is removed"
  ;;
*) usage ;;
esac
exit "$failed"
