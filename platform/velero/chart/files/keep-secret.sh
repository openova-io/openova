#!/bin/sh
# keep-secret.sh - the pre-upgrade hook of bp-velero (SEC-247): it marks the
# credentials Secret the release rendered up to chart 1.2.3 with
# helm.sh/resource-policy: keep, so that the upgrade which drops the Secret
# from the release leaves it in place. Helm deletes an object that left the
# manifest unless the live object carries that annotation; the
# ExternalSecret of the same name then takes the Secret over once the store
# path its writer writes holds the value, and until then Velero reads the
# Secret it always read.
#
# Environment (all required):
#   KUBE_API        the Kubernetes API, https://kubernetes.default.svc
#   KUBE_NAMESPACE  the release's namespace
#   KUBE_DIR        the projected token (token) and the cluster CA (ca.crt)
#   SECRET_NAME     the Secret to keep
#
# Exit 0: the Secret is marked, or it does not exist (nothing to keep: a
# release that never rendered it). Exit 1: any other answer of the API; the
# upgrade stops before Helm deletes anything. The token passes only through
# a pipe, never an argument, the environment or the log.
set -u
: "${KUBE_API:?}" "${KUBE_NAMESPACE:?}" "${KUBE_DIR:?}" "${SECRET_NAME:?}"
url="$KUBE_API/api/v1/namespaces/$KUBE_NAMESPACE/secrets/$SECRET_NAME"
auth() { printf 'Authorization: Bearer %s\n' "$(cat "$KUBE_DIR/token")"; }
# call <curl args>: the HTTP status of one request to $url (000: no answer).
call() {
  auth | curl -sS --max-time 20 --retry 3 --retry-connrefused --cacert "$KUBE_DIR/ca.crt" \
    -H @- -o /dev/null -w '%{http_code}' "$@" "$url" || true
}
[ -r "$KUBE_DIR/token" ] || { echo "keep-secret: the API token $KUBE_DIR/token is not mounted" >&2; exit 1; }
code="$(call -X GET)"
case "$code" in
  404) echo "keep-secret: Secret $KUBE_NAMESPACE/$SECRET_NAME does not exist: nothing to keep"; exit 0 ;;
  200) ;;
  *) echo "keep-secret: reading Secret $KUBE_NAMESPACE/$SECRET_NAME failed (HTTP $code)" >&2; exit 1 ;;
esac
code="$(call -X PATCH -H 'Content-Type: application/merge-patch+json' \
  --data-raw '{"metadata":{"annotations":{"helm.sh/resource-policy":"keep"}}}')"
case "$code" in
  200) echo "keep-secret: Secret $KUBE_NAMESPACE/$SECRET_NAME carries helm.sh/resource-policy: keep" ;;
  *) echo "keep-secret: marking Secret $KUBE_NAMESPACE/$SECRET_NAME failed (HTTP $code)" >&2; exit 1 ;;
esac
