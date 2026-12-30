#!/bin/sh
# gh of the job image. Outside the runner's push mode it is the GitHub CLI (gh.real).
# In push mode (OWNCI_DISPATCH_DIR set; scripts/ci-runner/run-push.sh) GitHub Actions is
# disabled and the runner is the Actions of the run, so:
#   - `gh workflow run ...` is recorded in OWNCI_DISPATCH_DIR, and the runner starts that
#     workflow after this one;
#   - `gh api` of the Actions runs (this run, its jobs, the runs of a workflow) is answered by
#     the runner: this run started now and its only job is the one asking (the runner runs one
#     release at a time, and act gives every job of a run the same run id); no other run of
#     the workflow is going on. --jq applies to that answer as gh applies it;
#   - `gh api ownci/capabilities` names what this file can do, one word a line. A program that
#     depends on one asks first: the file is in the job image, and an image built before it could
#     do that has no answer (the GitHub CLI's error). tags-every-page: the versions of a container
#     package are those of every page of the registry's tag list, or an error.
# Every other command goes to the GitHub CLI.
if [ -n "${OWNCI_DISPATCH_DIR:-}" ]; then
  if [ "${1:-}" = workflow ] && [ "${2:-}" = run ]; then
    f="$OWNCI_DISPATCH_DIR/$(date +%s%N)-$$.args"
    for a in "$@"; do printf '%s\n' "$a"; done > "$f"
    echo "ownci: the dispatch '$*' is recorded for the runner, which starts it after this workflow" >&2
    exit 0
  fi
  if [ "${1:-}" = api ]; then
    # read_api_args <args after "api">: the path and --jq of a read; any other flag (a write,
    # a field) leaves the path empty, so that the call goes to the GitHub CLI.
    read_api_args() {
      path=""
      jqexpr="."
      while [ $# -gt 0 ]; do
        case "$1" in
          --jq | -q) jqexpr="$2"; shift 2 ;;
          --paginate) shift ;;
          -*) path=""; return 0 ;;
          *) [ -z "$path" ] && path="$1"; shift ;;
        esac
      done
    }
    shift
    read_api_args "$@"
    set -- api "$@"
    p="${path#/}"
    p="${p%%\?*}"
    case "$p" in
      ownci/capabilities)
        echo tags-every-page
        exit 0
        ;;
      repos/*/actions/runs/*/jobs)
        jq -n --arg n "${SELF_JOB_NAME:-${GITHUB_JOB:-job}}" '{total_count: 1, jobs: [{name: $n, status: "in_progress", conclusion: null}]}' | jq -rc "$jqexpr"
        echo "ownci: gh api $path answered by the runner: one job, this one" >&2
        exit 0
        ;;
      repos/*/actions/runs/*)
        jq -n --arg t "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --arg id "${GITHUB_RUN_ID:-0}" '{id: ($id | tonumber), created_at: $t, status: "in_progress"}' | jq -rc "$jqexpr"
        echo "ownci: gh api $path answered by the runner: this run, started now" >&2
        exit 0
        ;;
      repos/*/actions/workflows/*/runs)
        jq -n '{total_count: 0, workflow_runs: []}' | jq -rc "$jqexpr"
        echo "ownci: gh api $path answered by the runner: no other run (one release at a time)" >&2
        exit 0
        ;;
      orgs/*/packages/container/*/versions)
        # The versions of a container package: the runner's API token has no read:packages,
        # and the registry credential is a registry login only. So the tags come from the
        # registry itself (ghcr.io/v2/<org>/<name>/tags/list) with the job's registry login
        # (docker/login-action or helm registry login), as one version holding every tag.
        org="${p#orgs/}"
        org="${org%%/*}"
        name="${p#orgs/*/packages/container/}"
        name="${name%/versions}"
        auth=""
        for c in "$HOME/.docker/config.json" "$HOME/.config/helm/registry/config.json"; do
          [ -n "$auth" ] || auth="$(jq -r '.auths["ghcr.io"].auth // empty' "$c" 2> /dev/null)"
        done
        if [ -z "$auth" ]; then
          echo "ownci: gh api $path: this job has no registry login for ghcr.io to read the tags with (HTTP 401)" >&2
          exit 1
        fi
        cfg="$(mktemp)"
        printf 'header = "Authorization: Basic %s"\n' "$auth" > "$cfg"
        tok="$(curl -sS -K "$cfg" "https://ghcr.io/token?service=ghcr.io&scope=repository:${org}/${name}:pull" | jq -r '.token // empty')"
        printf 'header = "Authorization: Bearer %s"\n' "$tok" > "$cfg"
        body="$(mktemp)"
        head="$(mktemp)"
        tags="$(mktemp)"
        # The registry gives at most 1000 tags a page, whatever n asks, and names the next page
        # in the Link header: every page is read, or a chart with more versions looks unpublished.
        # A page counts only whole (the transfer ended well) and of the registry's shape: one JSON
        # object whose tags are a list of words, or null. Anything else fails the whole read, never
        # a shorter list. Only the first page may say that the package does not exist.
        next="/v2/${org}/${name}/tags/list?n=1000"
        page=0
        bad=""
        while [ -n "$next" ]; do
          page=$((page + 1))
          got=0
          code="$(curl -sS -D "$head" -o "$body" -w '%{http_code}' -K "$cfg" "https://ghcr.io${next#https://ghcr.io}")" || got=$?
          if [ "$got" -ne 0 ]; then bad="page $page did not arrive whole (curl exit $got)"; break; fi
          if [ "$code" != 200 ]; then
            { [ "$code" = 404 ] && [ "$page" -eq 1 ]; } || bad="page $page answered HTTP $code"
            break
          fi
          if ! jq -se 'length == 1 and (.[0] | type == "object" and has("tags") and (.tags == null or (.tags | type == "array" and all(.[]; type == "string"))))' "$body" > /dev/null 2>&1; then
            bad="page $page is not a tag list"
            break
          fi
          jq -r '(.tags // [])[]' "$body" >> "$tags" || { bad="page $page could not be kept"; break; }
          was="$next"
          next="$(sed -n 's/^[Ll][Ii][Nn][Kk]: *<\([^>]*\)>.*rel="\{0,1\}next.*/\1/p' "$head")"
          if [ -z "$next" ] && grep -i '^link:' "$head" | grep -q -i 'next'; then bad="page $page names a next page that cannot be read"; break; fi
          if [ "$next" = "$was" ]; then bad="page $page names itself as the next page"; break; fi
        done
        rm -f "$cfg" "$head"
        if [ -n "$bad" ]; then
          echo "ownci: gh api $path: the registry's tag list of ${org}/${name} could not be read: $bad" >&2
          rm -f "$body" "$tags"
          exit 1
        fi
        case "$code" in
          200)
            if ! jq -Rnc '[{metadata: {container: {tags: [inputs]}}}]' "$tags" > "$body" || ! jq -rc "$jqexpr" "$body"; then
              echo "ownci: gh api $path: the tags of ${org}/${name} could not be given" >&2
              rm -f "$body" "$tags"
              exit 1
            fi
            echo "ownci: gh api $path answered by the runner from the registry's tag list of ${org}/${name}" >&2
            rm -f "$body" "$tags"
            exit 0
            ;;
          404)
            echo "gh: Not Found (HTTP 404)" >&2
            rm -f "$body" "$tags"
            exit 1
            ;;
        esac
        ;;
    esac
  fi
fi
exec /usr/local/bin/gh.real "$@"
