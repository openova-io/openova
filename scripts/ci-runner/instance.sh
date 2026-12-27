# shellcheck shell=sh
# instance.sh: which repository this machine's runner serves. Sourced by run-pr.sh, run-push.sh,
# run-workflow.sh and poll.sh once $here is set. Without an instance file everything is this
# repository's, as on its own machines. One machine serves ONE repository: the mirror, the locks,
# the caches, the unit names and the sweeps of a machine are shared by all it runs.
#
# /etc/ownci/instance.env (OWNCI_INSTANCE_FILE names another), written by the machine's owner:
#   OWNCI_REPO=<owner>/<name>   the repository
#   OWNCI_FETCH_URL=<url>       where its commits are fetched from; for a private repository a bare
#                               repository of the machine itself (a path, root's own), which
#                               whoever starts the run fills by a git push before it: the machine
#                               holds no key, token or login of the repository whose code it runs
#   OWNCI_LISTS=<folder>        its own lists (push-run.txt, push-secrets.txt, not-run.txt, ...); a
#                               list it does not have is empty, never this repository's
#   OWNCI_OFFLINE=<folder>      no GitHub token is on the machine: repo.json and pull-<n>.json, as
#                               the API gives them, are put there from outside by whoever starts
#                               the run, reads its results.tsv and writes the statuses
#   OWNCI_ROLE=check|publish    what the machine is for; run-pr.sh refuses on one that publishes
INSTANCE_FILE="${OWNCI_INSTANCE_FILE:-/etc/ownci/instance.env}"
if [ -f "$INSTANCE_FILE" ]; then . "$INSTANCE_FILE"; fi
PLATFORM_REPO=openova-io/openova
REPO="${OWNCI_REPO:-$PLATFORM_REPO}"
FETCH_URL="${OWNCI_FETCH_URL:-https://github.com/$REPO.git}"
LISTS="${OWNCI_LISTS:-$here}"
OWNCI_OFFLINE="${OWNCI_OFFLINE:-}"
if [ "$REPO" != "$PLATFORM_REPO" ]; then
  # The lists here name this repository's workflows, secrets and publishing jobs.
  if [ "$LISTS" = "$here" ] || [ ! -d "$LISTS" ]; then
    echo "instance.sh: $REPO needs a folder of its own lists (OWNCI_LISTS)" >&2
    exit 2
  fi
  for list in heavy-workflows host-jobs job-drop-push job-secrets not-run push-run push-secrets push-vars step-drop uses-map; do
    if [ ! -f "$LISTS/$list.txt" ]; then
      echo "instance.sh: $LISTS has no $list.txt (an empty file is the empty list)" >&2
      exit 2
    fi
  done
fi
if [ -n "$OWNCI_OFFLINE" ]; then
  OWNCI_DRY=true
  export OWNCI_DRY
fi

# api <path>: one read of the GitHub API, or of the files that stand for it (OWNCI_OFFLINE).
api() {
  if [ -z "$OWNCI_OFFLINE" ]; then
    curl -fsS --retry 3 -H @"$HEADER_FILE" -H 'Accept: application/vnd.github+json' "https://api.github.com/$1"
    return
  fi
  case "$1" in
    "repos/$REPO") cat "$OWNCI_OFFLINE/repo.json" ;;
    "repos/$REPO/pulls/"*[!0-9]*)
      echo "instance.sh: no file stands for $1" >&2
      return 1
      ;;
    "repos/$REPO/pulls/"*) cat "$OWNCI_OFFLINE/pull-${1##*/}.json" ;;
    *)
      echo "instance.sh: no file stands for $1" >&2
      return 1
      ;;
  esac
}
