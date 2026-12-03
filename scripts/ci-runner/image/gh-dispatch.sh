#!/bin/sh
# gh of the job image. Outside the runner's push mode it is the GitHub CLI (gh.real).
# In push mode (OWNCI_DISPATCH_DIR set; scripts/ci-runner/run-push.sh) GitHub Actions is
# disabled and the runner is the Actions of the run, so:
#   - `gh workflow run ...` is recorded in OWNCI_DISPATCH_DIR, and the runner starts that
#     workflow after this one;
#   - `gh api` of the Actions runs (this run, its jobs, the runs of a workflow) is answered by
#     the runner: this run started now and its only job is the one asking (the runner runs one
#     release at a time, and act gives every job of a run the same run id); no other run of
#     the workflow is going on. --jq applies to that answer as gh applies it.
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
    esac
  fi
fi
exec /usr/local/bin/gh.real "$@"
