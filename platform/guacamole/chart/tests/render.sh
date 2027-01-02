#!/usr/bin/env bash
# bp-guacamole render test (ACC-103, ADR-0033). The chart renders the access
# controller, its Service, its rights, the writer lock of the kinds and the
# bootstrap-owned Application:
#   1. with no digest of the controller's image (CI writes it after the first
#      build) the values of kit slot 52 render no controller: the Service, the
#      writer lock and the Application, and default values the first two;
#   2. the values of kit slot 52, substituted as Flux does, with a digest,
#      render exactly the objects of the access plane and the Application;
#   3. the Deployment: image by digest, flags with the slot's values, one
#      replica (Recreate), the pull secret ghcr-pull, the hardened container, probes;
#      global.imageRegistry moves it;
#      the images of the session pods (ACC-106) as ACCESS_IMAGE_GUACD and
#      ACCESS_IMAGE_AGENT, and of a session of kind database (ACC-132) as
#      ACCESS_IMAGE_DB_PROXY and ACCESS_IMAGE_TOOL_PSQL, and of a session of
#      kind web (ACC-211) as ACCESS_IMAGE_BROWSER, and the graphical client
#      of a database (ACC-213) as ACCESS_IMAGE_TOOL_DB_DESKTOP, each once its
#      digest is set, moved the same way; every render sets the six digests, a case
#      for each image unsets it or sets it alone, and every expectation is
#      built from what the case set, never from values.yaml (the build writes
#      its digests there);
#      the exec proxy's authority: the key ca.crt alone of its mirrored Secret;
#      the recordings (ACC-111): the binding's files and the OpenBao token;
#      the review rules (ACC-202): files/review-rules.yaml as it is in the
#      ConfigMap the flag's file is mounted from, and its checksum on the pod;
#      the review tools (ACC-203): their flags, port 8082 on the pod and on
#      the ClusterIP Service, and a Role on the one model alias only once set;
#      no fallback for their values: an empty model namespace renders empty,
#      and the render fails without access.review in the values;
#      access.rdp.accounts (ACC-222), empty by default and not mounted;
#      one account listed for two namespaces, in any case, fails the render;
#   4. a digest that is not sha256:<64 hex digits> fails the render;
#   5. the ClusterRole reads the targets and grants, writes their status, the
#      targets alone (their finalizer, ACC-131) and the sessions, reads pods and
#      namespaces, and creates and deletes a session's pod, mount class and
#      policy in any namespace (a session of kind ssh runs beside its target),
#      and creates token reviews (the callers of the review tools, ACC-203);
#      the namespaced Role holds the lease, the events and, by name alone, the
#      ConfigMap of the accounts (get, list and watch);
#   6. the writer lock names Flux, the controller and helm-controller (for a
#      target of a node in the release namespace, ACC-240), and its binding
#      denies;
#   7. access.enabled=false renders only the Application;
#   8. the top-level keys of values.yaml, and the access values of slot 52;
#   9. crds/ holds exactly the definitions of AccessGrant, AccessSession and
#      AccessTarget; the session's end reasons are the controller's (ACC-104);
#  10. the fence of the session pods (ACC-108): slot 52 turns both objects on,
#      and they render from its values in either region; each value off
#      removes its object, and the chart's default is on; the admission
#      policy fails closed, reads no parameter, matches every update path of
#      a pod, names the controller, and holds the session images the render
#      set as literals ('' for one with no digest), moved by
#      global.imageRegistry; its binding denies; the
#      network policy selects the session label and allows DNS and the
#      controller's port 8081 alone. The evaluation of the policy is
#      core/cmd/cert-manager-dynadot-webhook/accesssessionpods.
#  11. slot 13c through the oidc-gate chart and its post-render patch (kubectl kustomize, as Flux): only
#      oidc-gate-guacamole passes the bearer and refreshes, below its client's token life (ACC-107).
#  12. the recordings bucket's binding (ACC-111): the mount class mounts the
#      six keys of the binding slot 63 writes for namespace guacamole, through
#      role workload, with no Secret; a binding of another form, or no OpenBao
#      address, fails the render.
#  13. the disposition of a finding (ACC-204): the flag --disposition-account
#      names catalyst-api's account in the namespace of slot 13, and the value
#      access.review.dispositionAccount moves it; allow-guacamole of
#      platform/network-policies admits on the controller's port 8081 the
#      session pods and catalyst-api alone (catalyst-api's own egress is rule
#      3e of bp-catalyst-platform's baseline-default-deny and the catalyst-api
#      pods rule of allow-catalyst-system).
#  14. the nodes of the cluster (ACC-240): access.nodes is empty in values.yaml
#      and slot 52 sets none, so no AccessTarget renders; a list renders one
#      target of kind ssh per node in the release namespace, with ssh.node
#      true, the node's IPv4 host and the one principal catalyst, with no
#      static key, and only where the controller renders; a name or host
#      listed twice, a host that is not an IPv4 address, a name that is not a
#      DNS label, or a value that is not a list fails the render. The writer
#      lock's evaluation is
#      core/cmd/cert-manager-dynadot-webhook/accesssessionpods.
# Usage: bash tests/render.sh. Needs helm, yq and kubectl (CI: the versions of
# .github/workflows/blueprint-release.yaml).

set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
repo_root="$(cd "$chart_dir/../../.." && pwd)"
slot="$repo_root/clusters/_template/bootstrap-kit/52-bp-guacamole.yaml"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

fail() { echo "FAIL: $*"; exit 1; }
# same <what> <got> <want>
same() {
  [ "$2" = "$3" ] || fail "$1 is [$2], want [$3]"
  echo "PASS: $1 is [$3]"
}
# objects <render file>: "<kind> <namespace>/<name>" per object, sorted.
objects() {
  yq -N '.kind + " " + (.metadata.namespace // "") + "/" + .metadata.name' "$1" | LC_ALL=C sort
}

[ -f "$slot" ] || fail "the slot file $slot does not exist"
if [ -z "$(ls -A "$chart_dir/charts" 2>/dev/null)" ]; then
  helm dependency build "$chart_dir" > /dev/null || fail "helm dependency build failed: nothing was rendered"
fi

APIS=(--api-versions apps.openova.io/v1 --api-versions cilium.io/v2 --api-versions batch/v1)
DIGEST="sha256:$(printf '0123456789abcdef%.0s' 1 2 3 4)"
REPO="ghcr.io/openova-io/openova/access-controller"
# The digests of the six session images (ACC-106, ACC-132, ACC-211, ACC-213).
# render sets all six unless a case sets one again (the later --set wins), and every
# expectation is built from these variables: none reads values.yaml, whose
# digests the build writes.
GUACD="sha256:$(printf 'fedcba9876543210%.0s' 1 2 3 4)"
AGENT="sha256:$(printf '0011223344556677%.0s' 1 2 3 4)"
DBPROXY="sha256:$(printf '8899aabbccddeeff%.0s' 1 2 3 4)"
PSQL="sha256:$(printf '76543210fedcba98%.0s' 1 2 3 4)"
BROWSER="sha256:$(printf '13579bdf02468ace%.0s' 1 2 3 4)"
DESKTOP="sha256:$(printf '2468ace013579bdf%.0s' 1 2 3 4)"
SESSION=(--set "access.session.images.guacd.digest=$GUACD" --set "access.session.images.agent.digest=$AGENT"
  --set "access.session.images.dbProxy.digest=$DBPROXY" --set "access.session.images.toolPsql.digest=$PSQL"
  --set "access.session.images.browser.digest=$BROWSER" --set "access.session.images.toolDbDesktop.digest=$DESKTOP")

# The values of slot 52, substituted as Flux does.
sed -e 's/\${SOVEREIGN_FQDN}/t1.omani.works/g' -e 's/\${SOVEREIGN_REGION_CANONICAL_LABEL:-}/region-a/g' \
  -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' "$slot" > "$TMP/slot.yaml"
yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-guacamole") | .spec.values' "$TMP/slot.yaml" > "$TMP/slot-values.yaml"
same "bootstrapOwned.enabled of slot 52" "$(yq '.bootstrapOwned.enabled' "$TMP/slot-values.yaml")" "true"
render() { # <out> [helm args...]; the renderer's digest the build writes is pinned empty
  local out="$1"
  shift
  helm template guacamole "$chart_dir" --namespace guacamole -f "$TMP/slot-values.yaml" "${APIS[@]}" \
    --set "access.controller.image.digest=$DIGEST" --set access.frameRenderer.image.digest= "${SESSION[@]}" "$@" > "$out"
}
STUB="$(printf '%s\n' "CiliumClusterwideNetworkPolicy /access-session-base" "Service guacamole/access-controller" \
  "ValidatingAdmissionPolicy /access-kinds-writers" "ValidatingAdmissionPolicy /access-session-pods" \
  "ValidatingAdmissionPolicy /access-session-token" "ValidatingAdmissionPolicyBinding /access-kinds-writers" \
  "ValidatingAdmissionPolicyBinding /access-session-pods" "ValidatingAdmissionPolicyBinding /access-session-token")"
# 1. No digest yet.
render "$TMP/no-digest.yaml" --set access.controller.image.digest=
same "the objects of slot 52 with no digest" "$(objects "$TMP/no-digest.yaml")" "$(printf '%s\n' "Application guacamole/guacamole" "$STUB" | LC_ALL=C sort)"
helm template guacamole "$chart_dir" --namespace guacamole "${APIS[@]}" --set access.controller.image.digest= > "$TMP/default.yaml"
same "the objects of default values with no digest" "$(objects "$TMP/default.yaml")" "$STUB"
# 2. With a digest.
render "$TMP/slot-render.yaml"
same "the objects of the values of slot 52" "$(objects "$TMP/slot-render.yaml")" "$(printf '%s\n' \
  "Application guacamole/guacamole" "CiliumClusterwideNetworkPolicy /access-session-base" "ClusterRole /bp-guacamole-access-controller" \
  "ClusterRoleBinding /bp-guacamole-access-controller" "ConfigMap guacamole/access-rdp-accounts" "ConfigMap guacamole/access-review-rules" \
  "Deployment guacamole/access-controller" "Role guacamole/access-controller-leader-election" "RoleBinding guacamole/access-controller-leader-election" \
  "SecretProviderClass guacamole/access-controller-bus-e1" "SecretProviderClass guacamole/access-recordings" \
  "Service guacamole/access-controller" "ServiceAccount guacamole/access-controller" \
  "ValidatingAdmissionPolicy /access-kinds-writers" "ValidatingAdmissionPolicy /access-session-pods" \
  "ValidatingAdmissionPolicy /access-session-token" "ValidatingAdmissionPolicyBinding /access-kinds-writers" \
  "ValidatingAdmissionPolicyBinding /access-session-pods" "ValidatingAdmissionPolicyBinding /access-session-token")"
same "the HelmRelease the Application names" \
  "$(yq -N 'select(.kind == "Application") | .spec.helmRelease.namespace + "/" + .spec.helmRelease.name' "$TMP/slot-render.yaml")" \
  "flux-system/bp-guacamole"

# 3. The Deployment. Slot 52 sets the kit's default stage both-clients-plain
# (SEC-330), so the store address is the plain one; section 12 renders each stage.
yq 'select(.kind == "Deployment")' "$TMP/slot-render.yaml" > "$TMP/deploy.yaml"
pod() { yq -N -o=json -I=0 ".spec.template.spec$1" "$TMP/deploy.yaml"; }
same "the image" "$(pod '.containers[0].image')" "\"$REPO@$DIGEST\""
same "the flags" "$(pod '.containers[0].args')" "$(printf '%s' '["--http-address=:8080","--sovereign-fqdn=t1.omani.works",' \
  '"--region-id=region-a","--nats-url=nats://nats-jetstream.nats-system.svc.cluster.local:4222",' \
  '"--session-namespace=guacamole","--denied-target-namespaces=openbao,kube-system,flux-system,guacamole","--internal-address=:8081",' \
  '"--session-object-ttl-days=30","--recording-volume-size-limit=2Gi","--proxy-ca-file=/etc/access/proxy-ca/ca.crt",' \
  '"--max-concurrent-per-grant=2","--idle-timeout-minutes=15","--break-glass-group=sovereign-admins",' \
  '"--token-issuer=https://auth.t1.omani.works/realms/sovereign","--token-audience=guacamole-gate",' \
  '"--token-keys-url=https://auth.t1.omani.works/realms/sovereign/protocol/openid-connect/certs","--leader-elect=true",' \
  '"--recording-binding-dir=/bindings/recordings","--openbao-address=http://openbao.openbao.svc.cluster.local:8200",' \
  '"--openbao-role=access-binder","--openbao-token-file=/var/run/secrets/openbao/token",' \
  '"--openbao-ca-file=/etc/openbao-listener-ca/ca.crt","--transit-key=access-recordings",' \
  '"--review-rules-file=/etc/access/review/rules.yaml","--review-address=:8082","--review-model-alias=",' \
  '"--review-model-namespace=model-gateway","--review-agent-namespace=","--review-agent-service-account=",' \
  '"--disposition-account=system:serviceaccount:catalyst-system:catalyst-api-cutover-driver"]')"
# The review tools (ACC-203): with no model alias and no agent every call is
# refused and no Role reads a model; set, the flags carry them and a Role gets
# that one alias alone, by name, in the namespace of the model gateway.
render "$TMP/review.yaml" --set access.review.modelAlias=review-small --set access.review.modelNamespace=models-b \
  --set access.review.agent.namespace=agenity --set access.review.agent.serviceAccount=access-review
same "the review flags" "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--review-(address|model|agent)"))' "$TMP/review.yaml")" \
  "$(printf '%s\n' --review-address=:8082 --review-model-alias=review-small --review-model-namespace=models-b \
    --review-agent-namespace=agenity --review-agent-service-account=access-review)"
same "the objects a model alias adds" "$(diff <(objects "$TMP/slot-render.yaml") <(objects "$TMP/review.yaml") | { grep '^[<>]' || true; })" \
  "$(printf '%s\n' "> Role models-b/access-controller-review-model" "> RoleBinding models-b/access-controller-review-model")"
same "the rules of the model Role" "$(yq -N -o=json -I=0 'select(.kind == "Role" and .metadata.name == "access-controller-review-model") | .rules' "$TMP/review.yaml")" \
  '[{"apiGroups":["agentgateway.dev"],"resources":["agentgatewaymodels"],"resourceNames":["review-small"],"verbs":["get"]}]'
yq 'select(.kind == "RoleBinding" and .metadata.name == "access-controller-review-model")' "$TMP/review.yaml" > "$TMP/review-binding.yaml"
same "the role of the model binding" "$(yq -N -o=json -I=0 '.roleRef' "$TMP/review-binding.yaml")" \
  '{"apiGroup":"rbac.authorization.k8s.io","kind":"Role","name":"access-controller-review-model"}'
same "the subjects of the model binding" "$(yq -N -o=json -I=0 '.subjects' "$TMP/review-binding.yaml")" \
  '[{"kind":"ServiceAccount","name":"access-controller","namespace":"guacamole"}]'
# No fallback in the templates for a value values.yaml sets: an empty model
# namespace renders empty (the controller then refuses to start), and the
# render fails when access.review is removed from the values.
render "$TMP/review-empty.yaml" --set access.review.modelNamespace=
same "the model namespace flag set empty" "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--review-model-namespace"))' "$TMP/review-empty.yaml")" \
  "--review-model-namespace="
if render "$TMP/no-review.yaml" --set access.review=null 2> "$TMP/no-review.err"; then
  fail "the values without access.review rendered"
fi
grep -qF 'nil pointer evaluating interface {}.modelAlias' "$TMP/no-review.err" || fail "the values without access.review failed for another reason: $(cat "$TMP/no-review.err")"
render "$TMP/recording.yaml" --set access.recording.openbaoAddress=https://bao.example:8200 --set access.recording.openbaoRole=binder-b \
  --set access.recording.transitKey=key-b
same "the recording flags" "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--(openbao-address|openbao-role|transit-key)"))' "$TMP/recording.yaml")" \
  "$(printf '%s\n' --openbao-address=https://bao.example:8200 --openbao-role=binder-b --transit-key=key-b)"
render "$TMP/broker.yaml" --set access.session.maxConcurrentPerGrant=5 --set access.session.idleTimeoutMinutes=60 --set access.breakGlass.group=ops-break-glass
same "the broker's flags" "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--(max-concurrent|idle|break-glass)"))' "$TMP/broker.yaml")" \
  "$(printf '%s\n' --max-concurrent-per-grant=5 --idle-timeout-minutes=60 --break-glass-group=ops-break-glass)"
# The exec proxy's own authority: the key ca.crt alone of the Secret
# bp-k8s-ws-proxy mirrors here, never its tls.key, at the file the flag names.
# The recordings: the binding's files by the mount class access-recordings at
# the flag's directory, and a token of audience openbao at the flag's file.
same "the volumes" "$(pod '.volumes')" "$(printf '%s' \
  '[{"name":"bus-password","csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"access-controller-bus-e1"}}},' \
  '{"name":"proxy-ca","secret":{"secretName":"k8s-ws-proxy-authority","optional":true,"items":[{"key":"ca.crt","path":"ca.crt"}]}},' \
  '{"name":"recordings","csi":{"driver":"secrets-store.csi.k8s.io","readOnly":true,"volumeAttributes":{"secretProviderClass":"access-recordings"}}},' \
  '{"name":"openbao-token","projected":{"sources":[{"serviceAccountToken":{"audience":"openbao","expirationSeconds":600,"path":"token"}}]}},' \
  '{"name":"openbao-listener-ca","configMap":{"name":"openbao-listener-ca","optional":true}},' \
  '{"name":"review-rules","configMap":{"name":"access-review-rules"}}]')"
same "the mounts" "$(pod '.containers[0].volumeMounts')" "$(printf '%s' \
  '[{"name":"bus-password","mountPath":"/var/run/secrets/openova-bus","readOnly":true},' \
  '{"name":"proxy-ca","mountPath":"/etc/access/proxy-ca","readOnly":true},{"name":"recordings","mountPath":"/bindings/recordings","readOnly":true},' \
  '{"name":"openbao-token","mountPath":"/var/run/secrets/openbao","readOnly":true},{"name":"openbao-listener-ca","mountPath":"/etc/openbao-listener-ca","readOnly":true},' \
  '{"name":"review-rules","mountPath":"/etc/access/review","readOnly":true}]')"
# The review rules (ACC-202): the chart's rule file byte for byte at the key the
# flag's file is, and its checksum on the pod, which rolls it on a change.
yq 'select(.kind == "ConfigMap" and .metadata.name == "access-review-rules")' "$TMP/slot-render.yaml" > "$TMP/rules-cm.yaml"
same "the ConfigMap's rules.yaml is files/review-rules.yaml" \
  "$(yq -N ".data[\"rules.yaml\"] == load_str(\"$chart_dir/files/review-rules.yaml\")" "$TMP/rules-cm.yaml")" "true"
same "the keys of the rules ConfigMap" "$(yq -N -o=json -I=0 '.data | keys' "$TMP/rules-cm.yaml")" '["rules.yaml"]'
same "the pod's annotations" "$(yq -N -o=json -I=0 '.spec.template.metadata.annotations' "$TMP/deploy.yaml")" \
  "{\"checksum/review-rules\":\"$(sha256sum "$chart_dir/files/review-rules.yaml" | cut -d' ' -f1)\",\"secrets.openova.io/recordings-binding\":\"mounted/data/guacamole/shared/binding-recordings/e2\"}"
# The accounts each namespace may lend (ACC-222): empty by default (fails closed).
rdp_of() { yq -N 'select(.kind == "ConfigMap" and .metadata.name == "access-rdp-accounts") | .data["accounts.yaml"]' "$1"; }
same "the accounts.yaml of the values of slot 52" "$(rdp_of "$TMP/slot-render.yaml")" "{}"
same "access.rdp.accounts of values.yaml" "$(yq -N -o=json -I=0 '.access.rdp.accounts' "$chart_dir/values.yaml")" "{}"
same "the keys of the accounts ConfigMap" "$(yq -N -o=json -I=0 'select(.kind == "ConfigMap" and .metadata.name == "access-rdp-accounts") | .data | keys' "$TMP/slot-render.yaml")" '["accounts.yaml"]'
render "$TMP/rdp.yaml" --set-json 'access.rdp.accounts={"acme":["svc-desk-1","SVC-Desk-2"],"beta":["svc-beta"]}'
same "the accounts.yaml of a list" "$(rdp_of "$TMP/rdp.yaml" | yq -N -o=json -I=0 '.')" '{"acme":["svc-desk-1","SVC-Desk-2"],"beta":["svc-beta"]}'
! render "$TMP/rdp-twice.yaml" --set-json 'access.rdp.accounts={"acme":["svc-desk-1"],"beta":["SVC-DESK-1"]}' 2> "$TMP/rdp-twice.err" \
  || fail "one account listed for two namespaces rendered"
grep -qF 'access.rdp.accounts: the account SVC-DESK-1 is listed for namespace acme and namespace beta; an account may be lent by one namespace only' "$TMP/rdp-twice.err" \
  || fail "one account listed for two namespaces failed for another reason: $(cat "$TMP/rdp-twice.err")"
echo "PASS: one account listed for two namespaces fails the render"
! render "$TMP/rdp-flat.yaml" --set-json 'access.rdp.accounts={"acme":"svc-desk-1"}' 2> "$TMP/rdp-flat.err" \
  || fail "a namespace with no list of accounts rendered"
grep -qF 'access.rdp.accounts.acme: a list of account names' "$TMP/rdp-flat.err" || fail "a namespace with no list of accounts failed for another reason: $(cat "$TMP/rdp-flat.err")"
echo "PASS: a namespace with no list of accounts fails the render"
same "the replicas" "$(yq '.spec.replicas' "$TMP/deploy.yaml")" "1"
same "the update strategy" "$(yq -o=json -I=0 '.spec.strategy' "$TMP/deploy.yaml")" '{"type":"Recreate"}'
same "the service account" "$(pod '.serviceAccountName')" '"access-controller"'
# After the cutover the image comes from the private project openova-io of the
# Sovereign's registry; ghcr-pull carries its login (27 Nov 2026: ImagePullBackOff without it).
same "the pull secrets" "$(pod '.imagePullSecrets')" '[{"name":"ghcr-pull"}]'
same "the pod security context" "$(pod '.securityContext')" '{"runAsNonRoot":true,"runAsUser":10001,"runAsGroup":10001,"seccompProfile":{"type":"RuntimeDefault"}}'
same "the container security context" "$(pod '.containers[0].securityContext')" \
  '{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]}}'
same "the probes" "$(pod '.containers[0] | [.livenessProbe.httpGet, .readinessProbe.httpGet]')" \
  '[{"path":"/healthz","port":"http"},{"path":"/readyz","port":"http"}]'
same "the ports" "$(pod '.containers[0].ports')" \
  '[{"name":"http","containerPort":8080,"protocol":"TCP"},{"name":"internal","containerPort":8081,"protocol":"TCP"},{"name":"review","containerPort":8082,"protocol":"TCP"}]'
same "the ports of the Service" "$(yq -N -o=json -I=0 'select(.kind == "Service") | .spec.ports' "$TMP/slot-render.yaml")" \
  "$(printf '%s' '[{"name":"http","port":8080,"targetPort":"http","protocol":"TCP"},{"name":"internal","port":8081,"targetPort":"internal","protocol":"TCP"},' \
    '{"name":"review","port":8082,"targetPort":"review","protocol":"TCP"}]')"
# Inside the cluster only: a ClusterIP Service, never a node port.
same "the type of the Service" "$(yq -N 'select(.kind == "Service") | .spec.type' "$TMP/slot-render.yaml")" "ClusterIP"
same "the selector of the Service" "$(yq -N -o=json -I=0 'select(.kind == "Service") | .spec.selector' "$TMP/slot-render.yaml")" \
  "$(yq -N -o=json -I=0 '.spec.selector.matchLabels' "$TMP/deploy.yaml")"
render "$TMP/pivot.yaml" --set global.imageRegistry=registry.t1.omani.works
same "the image with global.imageRegistry" "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].image' "$TMP/pivot.yaml")" \
  "registry.t1.omani.works/openova-io/openova/access-controller@$DIGEST"
# The images of the session pods: render sets the six digests, a case unsets
# or replaces one, and the expectation is built from the variables it set.
env_of() { yq -N -o=json -I=0 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env' "$1"; }
NAMES=(guacd agent dbProxy toolPsql browser toolDbDesktop)
VARS=(GUACD AGENT DB_PROXY TOOL_PSQL BROWSER TOOL_DB_DESKTOP)
REPOS=(guacd access-session-agent access-db-proxy access-tool-psql access-browser access-tool-db-desktop)
DIGESTS=("$GUACD" "$AGENT" "$DBPROXY" "$PSQL" "$BROWSER" "$DESKTOP")
# ref <index> [registry]: the reference of that image the chart renders.
ref() { echo "${2:-ghcr.io}/openova-io/openova/${REPOS[$1]}@${DIGESTS[$1]}"; }
# envs [registry] <index>...: the controller's environment: its sign-in to the
# message bus (SEC-664), those images in that order, and after them the pull
# secrets of the session pods (PULL).
PULL=ghcr-pull
envs() {
  local reg="$1" out sep="," i
  out='{"name":"NATS_USER","value":"access-controller"},{"name":"NATS_SIGNIN_FILE","value":"/var/run/secrets/openova-bus/password"}'
  shift
  for i in "$@"; do
    out+="$sep{\"name\":\"ACCESS_IMAGE_${VARS[$i]}\",\"value\":\"$(ref "$i" "$reg")\"}"
    sep=","
  done
  [ -z "$PULL" ] || out+="$sep{\"name\":\"ACCESS_SESSION_PULL_SECRETS\",\"value\":\"$PULL\"}"
  echo "[$out]"
}
render "$TMP/images.yaml"
same "the session images of the controller" "$(env_of "$TMP/images.yaml")" "$(envs "" 0 1 2 3 4 5)"
render "$TMP/images-pivot.yaml" --set global.imageRegistry=registry.t1.omani.works
same "the session images with global.imageRegistry" "$(env_of "$TMP/images-pivot.yaml")" "$(envs registry.t1.omani.works 0 1 2 3 4 5)"
render "$TMP/db-images-pivot.yaml" --set global.imageRegistry=registry.t1.omani.works \
  --set access.session.images.guacd.digest= --set access.session.images.agent.digest= --set access.session.images.browser.digest=
same "the images of kind database alone, with global.imageRegistry" "$(env_of "$TMP/db-images-pivot.yaml")" "$(envs registry.t1.omani.works 2 3 5)"
# The pull secrets of the session pods: other names, in their order, and none.
render "$TMP/session-pull.yaml" --set-json 'access.session.imagePullSecrets=[{"name":"own-registry"},{"name":"second"}]'
same "the session pull secrets of another name" "$(env_of "$TMP/session-pull.yaml")" "$(PULL=own-registry,second && envs "" 0 1 2 3 4 5)"
same "the controller's own pull secret beside them" \
  "$(yq -N -o=json -I=0 'select(.kind == "Deployment") | .spec.template.spec.imagePullSecrets' "$TMP/session-pull.yaml")" '[{"name":"ghcr-pull"}]'
render "$TMP/session-no-pull.yaml" --set-json 'access.session.imagePullSecrets=[]'
same "the environment with no session pull secret" "$(env_of "$TMP/session-no-pull.yaml")" "$(PULL='' && envs "" 0 1 2 3 4 5)"
# A case for each image: with no digest of it the controller gets the other
# five, and with its digest alone that one.
for i in 0 1 2 3 4 5; do
  without=() alone=() rest=()
  for j in 0 1 2 3 4 5; do
    if [ "$j" = "$i" ]; then
      without+=(--set "access.session.images.${NAMES[$j]}.digest=")
    else
      alone+=(--set "access.session.images.${NAMES[$j]}.digest=")
      rest+=("$j")
    fi
  done
  render "$TMP/without-${NAMES[$i]}.yaml" "${without[@]}"
  same "the session images with no digest of ${NAMES[$i]}" "$(env_of "$TMP/without-${NAMES[$i]}.yaml")" "$(envs "" "${rest[@]}")"
  render "$TMP/alone-${NAMES[$i]}.yaml" "${alone[@]}"
  same "the session images with the digest of ${NAMES[$i]} alone" "$(env_of "$TMP/alone-${NAMES[$i]}.yaml")" "$(envs "" "$i")"
done
if render "$TMP/bad-psql.yaml" --set access.session.images.toolPsql.digest=latest 2> "$TMP/bad-psql.err"; then
  fail "the psql tool's digest latest rendered"
fi
grep -qF 'access.session.images.toolPsql.digest is "latest", not sha256:<64 hex digits>' "$TMP/bad-psql.err" || fail "the psql tool's digest latest failed for another reason: $(cat "$TMP/bad-psql.err")"
echo "PASS: the psql tool's digest latest fails the render"
if render "$TMP/bad-browser.yaml" --set access.session.images.browser.digest=latest 2> "$TMP/bad-browser.err"; then
  fail "the browser's digest latest rendered"
fi
grep -qF 'access.session.images.browser.digest is "latest", not sha256:<64 hex digits>' "$TMP/bad-browser.err" || fail "the browser's digest latest failed for another reason: $(cat "$TMP/bad-browser.err")"
echo "PASS: the browser's digest latest fails the render"
if render "$TMP/bad-desktop.yaml" --set access.session.images.toolDbDesktop.digest=latest 2> "$TMP/bad-desktop.err"; then
  fail "the desktop client's digest latest rendered"
fi
grep -qF 'access.session.images.toolDbDesktop.digest is "latest", not sha256:<64 hex digits>' "$TMP/bad-desktop.err" || fail "the desktop client's digest latest failed for another reason: $(cat "$TMP/bad-desktop.err")"
echo "PASS: the desktop client's digest latest fails the render"
render "$TMP/no-images.yaml" --set access.session.images.guacd.digest= --set access.session.images.agent.digest= \
  --set access.session.images.dbProxy.digest= --set access.session.images.toolPsql.digest= --set access.session.images.browser.digest= \
  --set access.session.images.toolDbDesktop.digest=
same "the environment with no digest of a session image" "$(env_of "$TMP/no-images.yaml")" "$(PULL='' && envs "")"
same "the Deployment with no digest of a session image, but for its environment" \
  "$(yq -N -o=json -I=0 'select(.kind == "Deployment") | del(.spec.template.spec.containers[0].env)' "$TMP/images.yaml")" \
  "$(yq -N -o=json -I=0 'select(.kind == "Deployment") | del(.spec.template.spec.containers[0].env)' "$TMP/no-images.yaml")"
if render "$TMP/bad-agent.yaml" --set access.session.images.agent.digest=latest 2> "$TMP/bad-agent.err"; then
  fail "the agent's digest latest rendered"
fi
grep -qF 'access.session.images.agent.digest is "latest", not sha256:<64 hex digits>' "$TMP/bad-agent.err" || fail "the agent's digest latest failed for another reason: $(cat "$TMP/bad-agent.err")"
echo "PASS: the agent's digest latest fails the render"

# 4. A digest of another form.
if render "$TMP/bad.yaml" --set access.controller.image.digest=latest 2> "$TMP/bad.err"; then
  fail "the digest latest rendered"
fi
grep -qF 'access.controller.image.digest is "latest", not sha256:<64 hex digits>' "$TMP/bad.err" || fail "the digest latest failed for another reason: $(cat "$TMP/bad.err")"
echo "PASS: the digest latest fails the render"

# 5. The ClusterRole.
same "the rules of the ClusterRole" "$(yq -N 'select(.kind == "ClusterRole") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.verbs | join(","))' "$TMP/slot-render.yaml")" \
  "$(printf '%s\n' "access.openova.io|accesstargets,accessgrants|get,list,watch" \
    "access.openova.io|accesstargets/status,accessgrants/status|get,update,patch" "access.openova.io|accesstargets|patch" \
    "|serviceaccounts|get,create" "access.openova.io|accesssessions,accesssessions/status|*" "|pods|get,list,watch" \
    "|pods|create,delete" "secrets-store.csi.x-k8s.io|secretproviderclasses|get,create,delete" \
    "cilium.io|ciliumnetworkpolicies|get,create,delete" "|namespaces|get" "authentication.k8s.io|tokenreviews|create" \
    "machines.openova.io|machines|get")"
same "the rules of the Role" "$(yq -N 'select(.kind == "Role") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.verbs | join(",")) + "|" + ((.resourceNames // []) | join(","))' "$TMP/slot-render.yaml")" \
  "$(printf '%s\n' "coordination.k8s.io|leases|get,list,watch,create,update,patch|" "|events|create,patch|" "|configmaps|get,list,watch|access-rdp-accounts")"

# 6. The writer lock.
yq 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "access-kinds-writers")' "$TMP/slot-render.yaml" > "$TMP/vap.yaml"
same "the resources the lock matches" "$(yq -N -o=json -I=0 '.spec.matchConstraints.resourceRules' "$TMP/vap.yaml")" \
  '[{"apiGroups":["access.openova.io"],"apiVersions":["*"],"operations":["CREATE","UPDATE","DELETE"],"resources":["accesstargets","accessgrants","accesssessions"]}]'
same "the writers the lock names" "$(yq -N '.spec.variables[] | select(.name == "isFlux" or .name == "isController" or .name == "isHelm") | .expression' "$TMP/vap.yaml")" \
  "$(printf '%s\n' "variables.user == 'system:serviceaccount:flux-system:kustomize-controller'" \
    "variables.user == 'system:serviceaccount:guacamole:access-controller'" \
    "variables.user == 'system:serviceaccount:flux-system:helm-controller'")"
same "the namespace of the node targets helm-controller writes" \
  "$(yq -N '.spec.variables[] | select(.name == "isNodeTarget") | .expression | test("request.namespace == .guacamole. &&")' "$TMP/vap.yaml")" "true"
same "the clause that admits helm-controller" "$(yq -N '.spec.validations[0].expression | test("[|][|] [(]variables.isHelm && variables.isNodeTarget[)]$")' "$TMP/vap.yaml")" "true"
same "the failure policy of the lock" "$(yq '.spec.failurePolicy' "$TMP/vap.yaml")" "Fail"
# A web target names a Service of its own namespace alone (ACC-211); the
# package accesssessionpods evaluates the rule (access_kinds_test.go).
same "the sentences of the lock" "$(yq -N '.spec.validations[] | (.message // "by messageExpression")' "$TMP/vap.yaml")" \
  "$(printf '%s\n' "by messageExpression" "a target of kind web names a Service of its own namespace alone")"
same "the binding of the lock" "$(yq -N -o=json -I=0 'select(.kind == "ValidatingAdmissionPolicyBinding" and .metadata.name == "access-kinds-writers") | .spec' "$TMP/slot-render.yaml")" \
  '{"policyName":"access-kinds-writers","validationActions":["Deny"]}'

# 7. access.enabled=false.
render "$TMP/off.yaml" --set access.enabled=false
same "the objects with access.enabled=false" "$(objects "$TMP/off.yaml")" "Application guacamole/guacamole"

# 8. The values and the slot.
same "the top-level keys of values.yaml" "$(yq -N 'keys | sort | join(",")' "$chart_dir/values.yaml")" "access,bootstrapOwned,catalystBlueprint,global"
same "access.enabled of values.yaml" "$(yq '.access.enabled' "$chart_dir/values.yaml")" "true"
same "the repositories of the session images in values.yaml" \
  "$(yq -N '.access.session.images | to_entries | .[] | .key + " " + .value.repository' "$chart_dir/values.yaml")" \
  "$(printf '%s\n' "guacd ghcr.io/openova-io/openova/guacd" "agent ghcr.io/openova-io/openova/access-session-agent" \
    "dbProxy ghcr.io/openova-io/openova/access-db-proxy" "toolPsql ghcr.io/openova-io/openova/access-tool-psql" \
    "browser ghcr.io/openova-io/openova/access-browser" "toolDbDesktop ghcr.io/openova-io/openova/access-tool-db-desktop")"
yq 'select(.kind == "HelmRelease" and .metadata.name == "bp-guacamole") | .spec.values' "$slot" > "$TMP/raw-values.yaml"
same "the access values of slot 52" "$(yq -N -o=json -I=0 '.access' "$TMP/raw-values.yaml")" "$(printf '%s' \
  '{"sovereignFQDN":"${SOVEREIGN_FQDN}","regionID":"${SOVEREIGN_REGION_CANONICAL_LABEL:-}","crossRegion":' \
  '{"enabled":"${SOVEREIGN_ENABLE_CNPG_PAIR:=false}","regions":"${SOVEREIGN_REGIONS_JSON:-}","role":"${SOVEREIGN_REGION_ROLE:=primary}","writerRegion":"${SOVEREIGN_WRITER_REGION_ID:=${SOVEREIGN_PRIMARY_REGION:=}}","peerClusters":"${SOVEREIGN_PEER_CLUSTERMESH_NAMES:=[]}"},' \
  '"session":{"admissionPolicy":true,"basePolicy":true}}')"
same "the top-level keys of the values of slot 52" "$(yq -N 'keys | sort | join(",")' "$TMP/raw-values.yaml")" "access,bootstrapOwned,global"

# 9. The definitions.
same "the files of crds/" "$(cd "$chart_dir/crds" && ls | LC_ALL=C sort | tr '\n' ' ')" "accessgrant.yaml accesssession.yaml accesstarget.yaml "
same "the definitions" "$(yq -N '.metadata.name + " " + .spec.scope + " " + .spec.versions[0].name' "$chart_dir"/crds/*.yaml)" \
  "$(printf '%s\n' "accessgrants.access.openova.io Namespaced v1alpha1" "accesssessions.access.openova.io Namespaced v1alpha1" "accesstargets.access.openova.io Namespaced v1alpha1")"
same "the session status the controller writes" "$(yq -N '.spec.versions[0].schema.openAPIV3Schema.properties.status.properties | keys | join(",")' "$chart_dir/crds/accesssession.yaml")" \
  "phase,targetPod,podRef,podIP,credentialID,tokenAccessor,startedAt,endedAt,endReason,connections,recording,review,conditions"
same "the finding severities of the definition and of the controller" "$(yq -N '.spec.versions[0].schema.openAPIV3Schema.properties.status.properties.review.properties.findings.items.properties.severity.enum | join(",")' "$chart_dir/crds/accesssession.yaml")" \
  "$(grep '^var Severities' "$repo_root/core/controllers/access/api/v1alpha1/types.go" | grep -o '"[a-z]*"' | tr -d '"' | paste -sd, -)"
same "the recording states of the definition and of the controller" "$(yq -N '.spec.versions[0].schema.openAPIV3Schema.properties.status.properties.recording.properties.state.enum | join(",")' "$chart_dir/crds/accesssession.yaml")" \
  "$(grep -E '^\s+Recording[A-Z][a-z]+ +=' "$repo_root/core/controllers/access/api/v1alpha1/types.go" | grep -o '"[a-z]*"' | tr -d '"' | paste -sd, -)"
same "the end reasons of the definition and of the controller" "$(yq -N '.spec.versions[0].schema.openAPIV3Schema.properties.status.properties.endReason.enum | join(",")' "$chart_dir/crds/accesssession.yaml")" \
  "$(grep -A2 '^var EndReasons' "$repo_root/core/controllers/access/api/v1alpha1/types.go" | grep -o '"[a-z-]*"' | tr -d '"' | paste -sd, -)"

# 10. The fence of the session pods (ACC-108).
FENCE="$(printf '%s\n' "CiliumClusterwideNetworkPolicy /access-session-base" "ValidatingAdmissionPolicy /access-session-pods" \
  "ValidatingAdmissionPolicy /access-session-token" "ValidatingAdmissionPolicyBinding /access-session-pods" \
  "ValidatingAdmissionPolicyBinding /access-session-token")"
# fence <render file>: the objects of the fence in it.
fence() { objects "$1" | { grep -E ' /access-session-(base|pods|token)$' || true; }; }
same "the fence values of slot 52" "$(yq -N -o=json -I=0 '.access.session' "$TMP/raw-values.yaml")" '{"admissionPolicy":true,"basePolicy":true}'
same "the fence values of values.yaml" \
  "$(yq -N -o=json -I=0 '.access.session | {"admissionPolicy": .admissionPolicy, "basePolicy": .basePolicy}' "$chart_dir/values.yaml")" \
  '{"admissionPolicy":true,"basePolicy":true}'
# The slot's own values turn the fence on: they win over a chart that has it off.
printf '%s\n' "access:" "  session:" "    admissionPolicy: false" "    basePolicy: false" > "$TMP/chart-off.yaml"
helm template guacamole "$chart_dir" --namespace guacamole -f "$TMP/chart-off.yaml" -f "$TMP/slot-values.yaml" "${APIS[@]}" > "$TMP/slot-over-off.yaml"
same "the fence from the values of slot 52 over a chart that has it off" "$(fence "$TMP/slot-over-off.yaml")" "$FENCE"
helm template guacamole "$chart_dir" --namespace guacamole -f "$TMP/chart-off.yaml" "${APIS[@]}" > "$TMP/chart-off-render.yaml"
same "the fence of a chart that has it off, without the slot" "$(fence "$TMP/chart-off-render.yaml")" ""
render "$TMP/no-admission.yaml" --set access.session.admissionPolicy=false
same "the fence with admissionPolicy false" "$(fence "$TMP/no-admission.yaml")" "CiliumClusterwideNetworkPolicy /access-session-base"
render "$TMP/no-base.yaml" --set access.session.basePolicy=false
same "the fence with basePolicy false" "$(fence "$TMP/no-base.yaml")" \
  "$(printf '%s\n' "ValidatingAdmissionPolicy /access-session-pods" "ValidatingAdmissionPolicy /access-session-token" \
    "ValidatingAdmissionPolicyBinding /access-session-pods" "ValidatingAdmissionPolicyBinding /access-session-token")"
render "$TMP/fence-secondary.yaml" --set access.crossRegion.enabled=true --set access.crossRegion.role=secondary
same "the fence in a mesh secondary" "$(fence "$TMP/fence-secondary.yaml")" "$FENCE"
# The admission policy: fails closed, no parameter, every update path of a pod, the controller by name.
yq 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "access-session-pods")' "$TMP/slot-render.yaml" > "$TMP/pods-vap.yaml"
same "the failure policy of the session-pod policy" "$(yq '.spec.failurePolicy' "$TMP/pods-vap.yaml")" "Fail"
same "the parameter of the fence" "$(yq -N '.. | select(has("paramKind") or has("paramRef")) | path | join(".")' "$TMP/slot-render.yaml")" ""
same "the requests the session-pod policy matches" "$(yq -N -o=json -I=0 '.spec.matchConstraints' "$TMP/pods-vap.yaml")" \
  '{"resourceRules":[{"apiGroups":[""],"apiVersions":["v1"],"operations":["CREATE","UPDATE"],"resources":["pods","pods/status","pods/ephemeralcontainers","pods/resize"]}]}'
same "the controller the session-pod policy names" "$(yq -N '.spec.variables[] | select(.name == "byController") | .expression' "$TMP/pods-vap.yaml")" \
  "request.userInfo.username == 'system:serviceaccount:guacamole:access-controller'"
same "the binding of the session-pod policy" \
  "$(yq -N -o=json -I=0 'select(.kind == "ValidatingAdmissionPolicyBinding" and .metadata.name == "access-session-pods") | .spec' "$TMP/slot-render.yaml")" \
  '{"policyName":"access-session-pods","validationActions":["Deny"]}'
# The policy of the session account's token (ACC-131): fails closed, CREATE of the token of every account.
yq 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "access-session-token")' "$TMP/slot-render.yaml" > "$TMP/token-vap.yaml"
same "the failure policy of the session-token policy" "$(yq '.spec.failurePolicy' "$TMP/token-vap.yaml")" "Fail"
same "the requests the session-token policy matches" "$(yq -N -o=json -I=0 '.spec.matchConstraints' "$TMP/token-vap.yaml")" \
  '{"resourceRules":[{"apiGroups":[""],"apiVersions":["v1"],"operations":["CREATE"],"resources":["serviceaccounts/token"]}]}'
same "the binding of the session-token policy" \
  "$(yq -N -o=json -I=0 'select(.kind == "ValidatingAdmissionPolicyBinding" and .metadata.name == "access-session-token") | .spec' "$TMP/slot-render.yaml")" \
  '{"policyName":"access-session-token","validationActions":["Deny"]}'
# The session images, literals of the expression, the ones the controller gets;
# an image with no digest is the literal ''.
images_rule() { yq -N 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "access-session-pods") | .spec.validations[] | select(.message == "every container of a session pod runs the image the chart names for it") | .expression' "$1"; }
# <guacd> <agent> <db-proxy> <tool> <browser> <desktop>: the expression with
# those literals; the tool may run the desktop client's image only once its
# digest is set (ACC-213).
rule() {
  local desktop=""
  [ -z "$6" ] || desktop="(c.name == 'tool' && c.image == '$6') || "
  echo "!variables.shape || object.spec.containers.all(c, ${desktop}c.image == (c.name == 'guacd' ? '$1' : c.name == 'db-proxy' ? '$3' : c.name == 'tool' ? '$4' : c.name == 'browser' ? '$5' : '$2'))"
}
same "the images of the session-pod policy with those of kind database and web" "$(images_rule "$TMP/slot-render.yaml")" "$(rule "$(ref 0)" "$(ref 1)" "$(ref 2)" "$(ref 3)" "$(ref 4)" "$(ref 5)")"
P=registry.t1.omani.works
render "$TMP/fence-pivot.yaml" --set global.imageRegistry=$P
same "the images of the session-pod policy with global.imageRegistry" "$(images_rule "$TMP/fence-pivot.yaml")" \
  "$(rule "$(ref 0 $P)" "$(ref 1 $P)" "$(ref 2 $P)" "$(ref 3 $P)" "$(ref 4 $P)" "$(ref 5 $P)")"
same "the images of the session-pod policy with no digest of dbProxy" "$(images_rule "$TMP/without-dbProxy.yaml")" "$(rule "$(ref 0)" "$(ref 1)" "" "$(ref 3)" "$(ref 4)" "$(ref 5)")"
same "the images of the session-pod policy with no digest of toolPsql" "$(images_rule "$TMP/without-toolPsql.yaml")" "$(rule "$(ref 0)" "$(ref 1)" "$(ref 2)" "" "$(ref 4)" "$(ref 5)")"
same "the images of the session-pod policy with no digest of browser" "$(images_rule "$TMP/without-browser.yaml")" "$(rule "$(ref 0)" "$(ref 1)" "$(ref 2)" "$(ref 3)" "" "$(ref 5)")"
same "the images of the session-pod policy with no digest of toolDbDesktop" "$(images_rule "$TMP/without-toolDbDesktop.yaml")" "$(rule "$(ref 0)" "$(ref 1)" "$(ref 2)" "$(ref 3)" "$(ref 4)" "")"
same "the containers of the session-pod policy" \
  "$(yq -N 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "access-session-pods") | .spec.validations[] | select(.message | test("^a session pod has exactly")) | .expression' "$TMP/slot-render.yaml")" \
  "!variables.shape || ((variables.database ? ['guacd', 'agent', 'db-proxy', 'tool'] : variables.web ? ['guacd', 'agent', 'browser'] : ['guacd', 'agent']).all(n, object.spec.containers.exists(c, c.name == n)) && size(object.spec.containers) == (variables.database ? 4 : variables.web ? 3 : 2) && (!has(object.spec.initContainers) || size(object.spec.initContainers) == 0))"
same "the kind database of the session-pod policy" "$(yq -N '.spec.variables[] | select(.name == "database") | .expression' "$TMP/pods-vap.yaml")" \
  "has(object.metadata.labels) && 'access.openova.io/kind' in object.metadata.labels && object.metadata.labels['access.openova.io/kind'] == 'database'"
same "the kind web of the session-pod policy" "$(yq -N '.spec.variables[] | select(.name == "web") | .expression' "$TMP/pods-vap.yaml")" \
  "has(object.metadata.labels) && 'access.openova.io/kind' in object.metadata.labels && object.metadata.labels['access.openova.io/kind'] == 'web'"
same "the controller's images with global.imageRegistry" "$(env_of "$TMP/fence-pivot.yaml")" "$(envs $P 0 1 2 3 4 5)"
# The network policy: the session label, the controller's tunnel in (ACC-107), DNS and the controller's internal port out.
same "the session network policy" "$(yq -N -o=json -I=0 'select(.kind == "CiliumClusterwideNetworkPolicy") | .spec' "$TMP/slot-render.yaml")" "$(printf '%s' \
  '{"endpointSelector":{"matchLabels":{"access.openova.io/session":"true"}},"ingress":[' \
  '{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"guacamole","app.kubernetes.io/name":"access-controller"}}],' \
  '"toPorts":[{"ports":[{"port":"8443","protocol":"TCP"}]}]}],"egress":[' \
  '{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"kube-system","k8s-app":"kube-dns"}}],' \
  '"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}],"rules":{"dns":[{"matchPattern":"*"}]}}]},' \
  '{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"guacamole","app.kubernetes.io/name":"access-controller"}}],' \
  '"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]}]}')"
# 11. The gate of slot 13c, as Flux renders it: gate <name> [sed expression...]
# renders it to $TMP/<name>.yaml, the expressions applied first.
gate() {
  local d="$TMP/$1"
  shift
  mkdir "$d"
  sed "$@" -e 's/\${SOVEREIGN_FQDN}/t1.omani.works/g' -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' "$repo_root/clusters/_template/bootstrap-kit/13c-bp-oidc-gate.yaml" |
    yq 'select(.kind == "HelmRelease")' > "$d/hr.yaml"
  helm template oidc-gate "$repo_root/platform/oidc-gate/chart" --namespace oidc-gate -f <(yq '.spec.values' "$d/hr.yaml") > "$d/all.yaml"
  yq '{"resources": ["all.yaml"], "patches": .spec.postRenderers[0].kustomize.patches}' "$d/hr.yaml" > "$d/kustomization.yaml"
  kubectl kustomize "$d" > "$d.yaml" || fail "the post-render patch of slot 13c does not apply"
}
flags='select(.kind == "Deployment" and (.spec.template.spec.containers[0].args[] | test("^--pass-authorization-header"))) |
  .metadata.name as $n | .spec.template.spec.containers[0].args[] |
  select(test("^--(pass-authorization-header|cookie-refresh)")) | $n + " " + .'
gate gate
same "the gates' bearer and refresh flags" "$(yq -N "$flags" "$TMP/gate.yaml")" "$(printf '%s\n' "oidc-gate-guacamole --cookie-refresh=5m" "oidc-gate-guacamole --pass-authorization-header=true")"
# On a pair of regions, the regional gate of each region (ACC-250) serves
# that region's host under that region's client, with the same flags.
gate gate-pair -e 's/\${SOVEREIGN_ENABLE_CNPG_PAIR:=false}/true/' -e 's/\${SOVEREIGN_REGION_CANONICAL_LABEL:-}/region-a/g' \
  -e 's/\${SOVEREIGN_REGIONS_JSON:-}/[{"cloudRegion":"region-a"},{"cloudRegion":"region-b"}]/'
same "the gates' bearer and refresh flags on a pair of regions" "$(yq -N "$flags" "$TMP/gate-pair.yaml")" "$(printf '%s\n' \
  "oidc-gate-guacamole --cookie-refresh=5m" "oidc-gate-guacamole --pass-authorization-header=true" \
  "oidc-gate-guacamole-region --cookie-refresh=5m" "oidc-gate-guacamole-region --pass-authorization-header=true" \
  "oidc-gate-guacamole-region-region-b --cookie-refresh=5m" "oidc-gate-guacamole-region-region-b --pass-authorization-header=true")"
same "the regional gates' hosts" "$(yq -N 'select(.kind == "HTTPRoute" and (.metadata.name | test("^oidc-gate-guacamole-region"))) | .spec.hostnames[]' "$TMP/gate-pair.yaml")" \
  "$(printf '%s\n' guacamole-region-a.t1.omani.works guacamole-region-b.t1.omani.works)"
same "the regional gates' clients" "$(yq -N 'select(.metadata.name | test("^oidc-gate-guacamole-region.*-sso-registration$")) | .data["client.json"] | from_json | .clientId' "$TMP/gate-pair.yaml" | sort)" \
  "$(printf '%s\n' guacamole-gate-region-a guacamole-gate-region-b)"
refresh="$(yq -N 'select(.metadata.name == "oidc-gate-guacamole") | .spec.template.spec.containers[0].args[] | select(test("^--cookie-refresh=")) | sub("^--cookie-refresh=", "")' "$TMP/gate.yaml")"
life="$(yq -N 'select(.metadata.name == "oidc-gate-guacamole-sso-registration") | .data["client.json"] | from_json | .attributes["access.token.lifespan"]' "$TMP/gate.yaml")"
[ $(($(sed -e 's/h/*3600+/g; s/m/*60+/g; s/s/+/g; s/+$//' <<< "$refresh"))) -lt "$life" ] || fail "--cookie-refresh=$refresh is not below the token's life, $life seconds"
echo "PASS: --cookie-refresh=$refresh is below the token's life, $life seconds"

# 12. The recordings bucket's binding (ACC-111).
yq 'select(.kind == "SecretProviderClass" and .metadata.name == "access-recordings")' "$TMP/slot-render.yaml" > "$TMP/spc.yaml"
same "the mount class of the recordings, but its objects" "$(yq -N -o=json -I=0 '.spec | del(.parameters.objects)' "$TMP/spc.yaml")" \
  '{"provider":"openbao","parameters":{"openbaoAddress":"http://openbao.openbao.svc.cluster.local:8200","roleName":"workload","audience":"openbao"}}'
# The path slot 63 writes the binding to, for the Context of namespace guacamole.
bucket_path="$(yq -N 'select(.kind == "HelmRelease") | .spec.values.buckets[] | select(.consumer.namespace == "guacamole") | .binding.path' \
  "$repo_root/clusters/_template/bootstrap-kit/63-bp-object-bucket.yaml" | sed -n 1p)"
same "the binding of slot 63 for namespace guacamole" "$bucket_path" "mounted/data/guacamole/shared/binding-recordings/e2"
same "the files the mount class mounts" "$(yq -N '.spec.parameters.objects | from_yaml | .[] | .objectName + " " + .secretPath + " " + .secretKey' "$TMP/spc.yaml")" \
  "$(for k in endpoint region bucket path-style access-key-id secret-access-key; do echo "$k $bucket_path $k"; done)"
render "$TMP/binding-e3.yaml" --set access.recording.binding=binding-recordings/e3
same "the paths with the binding's version e3" "$(yq -N 'select(.kind == "SecretProviderClass" and .metadata.name != "access-controller-bus-e1") | .spec.parameters.objects | from_yaml | .[] | .secretPath' "$TMP/binding-e3.yaml" | LC_ALL=C sort -u)" \
  "mounted/data/guacamole/shared/binding-recordings/e3"
same "the controller's Pod rolls with the binding's version" "$(yq -N 'select(.kind == "Deployment" and .metadata.name == "access-controller") | .spec.template.metadata.annotations["secrets.openova.io/recordings-binding"]' "$TMP/binding-e3.yaml")" \
  "mounted/data/guacamole/shared/binding-recordings/e3"
for bad in binding-evidence/e1 binding-recordings/e0 binding-recordings/e1/x ../binding-recordings/e1 ""; do
  if render "$TMP/bad-binding.yaml" --set "access.recording.binding=$bad" 2> "$TMP/bad-binding.err"; then
    fail "the binding [$bad] rendered"
  fi
  grep -qF "access.recording.binding \"$bad\" is not binding-recordings/e<N>" "$TMP/bad-binding.err" || fail "the binding [$bad] failed for another reason: $(cat "$TMP/bad-binding.err")"
  echo "PASS: the binding [$bad] fails the render"
done
# An empty OpenBao address is the store's address at the listener stage (SEC-330),
# in the mount class and in the controller's flag alike.
bao_of() {
  echo "$(yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "access-recordings") | .spec.parameters.openbaoAddress' "$1")" \
    "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[].args[]? | select(test("^--openbao-address="))' "$1")"
}
render "$TMP/no-bao.yaml" --set access.recording.openbaoAddress= --set global.openbaoListenerStage=tls
same "an empty OpenBao address at stage tls" "$(bao_of "$TMP/no-bao.yaml")" \
  "https://openbao.openbao.svc.cluster.local:8202 --openbao-address=https://openbao.openbao.svc.cluster.local:8202"
render "$TMP/plain-bao.yaml" --set access.recording.openbaoAddress= --set global.openbaoListenerStage=both-clients-plain
same "an empty OpenBao address at stage both-clients-plain" "$(bao_of "$TMP/plain-bao.yaml")" \
  "http://openbao.openbao.svc.cluster.local:8200 --openbao-address=http://openbao.openbao.svc.cluster.local:8200"

# 13. The disposition of a finding (ACC-204): the broker takes it from the one
# account catalyst-api runs as, in the namespace slot 13 installs it to, and
# allow-guacamole of platform/network-policies lets catalyst-api reach the
# controller's internal port 8081.
sed -e 's/\${[A-Za-z_][A-Za-z0-9_]*:[=-]\([^}]*\)}/\1/g' -e 's/\${[A-Za-z_][A-Za-z0-9_]*}/x/g' \
  "$repo_root/clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml" > "$TMP/slot13.yaml"
api_ns="$(yq -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-catalyst-platform") | .spec.targetNamespace' "$TMP/slot13.yaml")"
api_sa="$(sed -n 's/^ *serviceAccountName: *//p' "$repo_root/products/catalyst/chart/templates/api-deployment.yaml")"
same "the namespace of catalyst-api in slot 13" "$api_ns" "catalyst-system"
same "the account of catalyst-api" "$api_sa" "catalyst-api-cutover-driver"
disposer() { yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[0].args[] | select(test("^--disposition-account="))' "$1"; }
same "the account the broker takes a disposition from" "$(disposer "$TMP/slot-render.yaml")" "--disposition-account=system:serviceaccount:$api_ns:$api_sa"
render "$TMP/disposer.yaml" --set access.review.dispositionAccount=system:serviceaccount:review-b:disposer
same "the disposition account with access.review.dispositionAccount set" "$(disposer "$TMP/disposer.yaml")" "--disposition-account=system:serviceaccount:review-b:disposer"
same "the label of the controller's pod" "$(yq -N '.spec.template.metadata.labels["app.kubernetes.io/name"]' "$TMP/deploy.yaml")" "access-controller"
helm template t "$repo_root/platform/network-policies/chart" --skip-tests --set "enforcedNamespaces={guacamole}" > "$TMP/allow.yaml" \
  || fail "the network policies did not render for guacamole"
same "who reaches the controller on 8081" "$(yq -N -o=json -I=0 'select(.metadata.name == "allow-guacamole") | .specs[] |
  select(.endpointSelector.matchLabels["app.kubernetes.io/name"] == "access-controller") | .ingress[] | select(.toPorts[0].ports[0].port == "8081") | .fromEndpoints' "$TMP/allow.yaml")" \
  "$(printf '%s\n' '[{"matchLabels":{"access.openova.io/session":"true"}}]' \
    "[{\"matchLabels\":{\"app.kubernetes.io/name\":\"catalyst-api\",\"io.kubernetes.pod.namespace\":\"$api_ns\"}}]")"
# The other side: once catalyst-api's namespace is enforced, allow-catalyst-system
# lets catalyst-api alone reach the controller's pods on 8081.
helm template t "$repo_root/platform/network-policies/chart" --skip-tests --set "enforcedNamespaces={guacamole,$api_ns}" > "$TMP/allow-both.yaml" \
  || fail "the network policies did not render for guacamole and $api_ns"
same "where catalyst-api reaches the controller" "$(yq -N -o=json -I=0 "select(.metadata.name == \"allow-$api_ns\") | .specs[] |
  select(.endpointSelector.matchLabels[\"app.kubernetes.io/name\"] == \"catalyst-api\") | .egress[] |
  select(.toEndpoints[0].matchLabels[\"io.kubernetes.pod.namespace\"] == \"guacamole\")" "$TMP/allow-both.yaml")" \
  '{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]}'

# The frame renderer (ACC-205): a Deployment of its own, rendered once its image
# has a digest, in the region of the controller; the controller is then told
# its address and mounts a token of the renderer's audience.
FRAME="sha256:$(printf '2468ace013579bdf%.0s' 1 2 3 4)"
frame_objects() { objects "$1" | { grep -F 'access-frame' || true; }; }
frame_flags() { yq -N 'select(.kind == "Deployment" and .metadata.name == "access-controller") | .spec.template.spec.containers[0].args[] | select(test("^--frame-"))' "$1"; }
same "the renderer's objects with no digest" "$(frame_objects "$TMP/slot-render.yaml")" ""
same "the controller's frame flags with no renderer" "$(frame_flags "$TMP/slot-render.yaml")" ""
same "the controller's frame token with no renderer" "$(yq -N 'select(.kind == "Deployment") | .spec.template.spec.volumes[] | select(.name == "frame-token") | .name' "$TMP/slot-render.yaml")" ""
render "$TMP/frame.yaml" --set "access.frameRenderer.image.digest=$FRAME"
same "the renderer's objects" "$(frame_objects "$TMP/frame.yaml")" "$(printf '%s\n' "ClusterRole /bp-guacamole-access-frame-renderer" \
  "ClusterRoleBinding /bp-guacamole-access-frame-renderer" "Deployment guacamole/access-frame-renderer" \
  "SecretProviderClass guacamole/access-frames" \
  "Service guacamole/access-frame-renderer" "ServiceAccount guacamole/access-frame-renderer")"
render "$TMP/frame-off.yaml" --set "access.frameRenderer.image.digest=$FRAME" --set access.controller.image.digest=
same "the renderer's objects with no controller" "$(frame_objects "$TMP/frame-off.yaml")" ""
yq 'select(.kind == "Deployment" and .metadata.name == "access-frame-renderer")' "$TMP/frame.yaml" > "$TMP/frame-deploy.yaml"
fr() { yq -N -o=json -I=0 ".spec.template.spec$1" "$TMP/frame-deploy.yaml"; }
same "the renderer's image" "$(fr '.containers[0].image')" "\"ghcr.io/openova-io/openova/access-frame-renderer@$FRAME\""
same "the renderer's flags" "$(fr '.containers[0].args')" \
  '["--address=:8090","--recording-binding-dir=/bindings/recordings","--caller=system:serviceaccount:guacamole:access-controller"]'
same "the renderer's replicas and strategy" "$(yq -N '(.spec.replicas | tostring) + " " + .spec.strategy.type' "$TMP/frame-deploy.yaml")" "1 Recreate"
same "the renderer's Pod rolls with the binding's version" "$(yq -N -o=json -I=0 '.spec.template.metadata.annotations' "$TMP/frame-deploy.yaml")" \
  '{"secrets.openova.io/recordings-binding":"mounted/data/guacamole/shared/binding-frames/e1"}'
same "the renderer's account" "$(fr '.serviceAccountName')" '"access-frame-renderer"'
same "the renderer's memory limit" "$(fr '.containers[0].resources.limits.memory')" '"1Gi"'
same "the renderer's container security" "$(fr '.containers[0].securityContext')" \
  '{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]}}'
same "the renderer's mounts" "$(fr '.containers[0].volumeMounts')" \
  '[{"name":"recordings","mountPath":"/bindings/recordings","readOnly":true},{"name":"tmp","mountPath":"/tmp"},{"name":"shm","mountPath":"/dev/shm"}]'
same "the renderer's binding of the recordings bucket" "$(fr '.volumes[] | select(.name == "recordings") | .csi.volumeAttributes.secretProviderClass')" '"access-frames"'
# The renderer's key is its own (SEC-637): it reads the recordings, never the key that writes them.
slot63="$repo_root/clusters/_template/bootstrap-kit/63-bp-object-bucket.yaml"
frames_path="$(yq -N 'select(.kind == "HelmRelease") | .spec.values.buckets[] | select(.consumer.namespace == "guacamole" and .writePrefix == "frames/") | .binding.path' "$slot63")"
same "the frames binding of slot 63" "$frames_path" "mounted/data/guacamole/shared/binding-frames/e1"
same "the files the renderer's class mounts" "$(yq -N 'select(.kind == "SecretProviderClass" and .metadata.name == "access-frames") | .spec.parameters.objects | from_yaml | .[] | .objectName + " " + .secretPath + " " + .secretKey' "$TMP/frame.yaml")" \
  "$(for k in endpoint region bucket path-style access-key-id secret-access-key; do echo "$k $frames_path $k"; done)"
same "the renderer's class, but its objects" "$(yq -N -o=json -I=0 'select(.kind == "SecretProviderClass" and .metadata.name == "access-frames") | .spec | del(.parameters.objects)' "$TMP/frame.yaml")" \
  "$(yq -N -o=json -I=0 'select(.kind == "SecretProviderClass" and .metadata.name == "access-recordings") | .spec | del(.parameters.objects)' "$TMP/frame.yaml")"
same "the workloads that mount the key that writes recordings" "$(yq -N 'select(.kind == "Deployment" and (.spec.template.spec.volumes[] | select(.csi.volumeAttributes.secretProviderClass == "access-recordings"))) | .metadata.name' "$TMP/frame.yaml")" "access-controller"
for bad in binding-recordings/e2 binding-frames/e0 ""; do
  if render "$TMP/bad-frames.yaml" --set "access.frameRenderer.image.digest=$FRAME" --set "access.frameRenderer.binding=$bad" 2> "$TMP/bad-frames.err"; then
    fail "the frames binding [$bad] rendered"
  fi
  grep -qF "access.frameRenderer.binding \"$bad\" is not binding-frames/e<N>" "$TMP/bad-frames.err" || fail "the frames binding [$bad] failed for another reason: $(cat "$TMP/bad-frames.err")"
  echo "PASS: the frames binding [$bad] fails the render"
done
same "the renderer's Service" "$(yq -N -o=json -I=0 'select(.kind == "Service" and .metadata.name == "access-frame-renderer") | .spec' "$TMP/frame.yaml")" \
  '{"type":"ClusterIP","selector":{"app.kubernetes.io/name":"access-frame-renderer","app.kubernetes.io/instance":"guacamole"},"ports":[{"name":"http","port":8090,"targetPort":"http","protocol":"TCP"}]}'
same "the node ports of every Service" "$(yq -N 'select(.kind == "Service") | .spec.ports[] | select(has("nodePort")) | .nodePort' "$TMP/frame.yaml")" ""
same "the renderer's ClusterRole" "$(yq -N 'select(.kind == "ClusterRole" and .metadata.name == "bp-guacamole-access-frame-renderer") | .rules[] | (.apiGroups | join(",")) + "|" + (.resources | join(",")) + "|" + (.verbs | join(","))' "$TMP/frame.yaml")" \
  "authentication.k8s.io|tokenreviews|create"
same "the subject of the renderer's binding" "$(yq -N 'select(.kind == "ClusterRoleBinding" and .metadata.name == "bp-guacamole-access-frame-renderer") | .subjects[] | .kind + " " + .namespace + "/" + .name' "$TMP/frame.yaml")" \
  "ServiceAccount guacamole/access-frame-renderer"
same "the controller's frame flags" "$(frame_flags "$TMP/frame.yaml")" "$(printf '%s\n' \
  "--frame-renderer-url=http://access-frame-renderer.guacamole.svc.cluster.local:8090" "--frame-token-file=/var/run/secrets/access-frame/token")"
yq 'select(.kind == "Deployment" and .metadata.name == "access-controller")' "$TMP/frame.yaml" > "$TMP/frame-ctl.yaml"
same "the controller's frame token" "$(yq -N -o=json -I=0 '.spec.template.spec.volumes[] | select(.name == "frame-token")' "$TMP/frame-ctl.yaml")" \
  '{"name":"frame-token","projected":{"sources":[{"serviceAccountToken":{"audience":"access-frame","expirationSeconds":600,"path":"token"}}]}}'
same "the controller's frame mount" "$(yq -N -o=json -I=0 '.spec.template.spec.containers[0].volumeMounts[] | select(.name == "frame-token")' "$TMP/frame-ctl.yaml")" \
  '{"name":"frame-token","mountPath":"/var/run/secrets/access-frame","readOnly":true}'
# The audience of the token is the one both sides of the code name.
for f in internal/frame/server.go internal/broker/frames.go; do
  same "the audience $f names" "$(sed -n 's/^const \(Frame\)\{0,1\}Audience = "\(.*\)"$/\2/p' "$repo_root/core/controllers/access/$f")" "access-frame"
done
if render "$TMP/bad-frame.yaml" --set access.frameRenderer.image.digest=latest 2> "$TMP/bad-frame.err"; then
  fail "the renderer's digest latest rendered"
fi
grep -qF 'access.frameRenderer.image.digest is "latest", not sha256:<64 hex digits>' "$TMP/bad-frame.err" || fail "the renderer's digest latest failed for another reason: $(cat "$TMP/bad-frame.err")"
echo "PASS: the renderer's digest latest fails the render"
# Its network rules (bp-network-policies): the controller and the kubelet in on
# 8090, out to the S3 gateway alone; the S3 gateway lets in the controller, which writes
# and seals the recordings, and this pod of guacamole, and no other of its pods.
helm template t "$repo_root/platform/network-policies/chart" --skip-tests --set "enforcedNamespaces={guacamole,seaweedfs}" > "$TMP/allow-frame.yaml" \
  || fail "the network policies did not render for guacamole and seaweedfs"
same "the renderer's network rules" "$(yq -N -o=json -I=0 'select(.metadata.name == "allow-guacamole") | .specs[] |
  select(.endpointSelector.matchLabels["app.kubernetes.io/name"] == "access-frame-renderer") | {"ingress": .ingress, "egress": .egress}' "$TMP/allow-frame.yaml")" \
  "$(printf '%s' '{"ingress":[{"fromEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8090","protocol":"TCP"}]}]},' \
    '{"fromEntities":["host"],"toPorts":[{"ports":[{"port":"8090","protocol":"TCP"}]}]}],' \
    '"egress":[{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"seaweedfs"}}],"toPorts":[{"ports":[{"port":"8333","protocol":"TCP"}]}]}]}')"
same "who of guacamole reaches the S3 gateway" "$(yq -N -o=json -I=0 'select(.metadata.name == "allow-seaweedfs") | .spec.ingress[] |
  select(.fromEndpoints[]?.matchLabels["io.kubernetes.pod.namespace"] == "guacamole") | .fromEndpoints' "$TMP/allow-frame.yaml")" \
  '[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}},{"matchLabels":{"app.kubernetes.io/name":"access-frame-renderer","io.kubernetes.pod.namespace":"guacamole"}}]'
same "the controller's way to the S3 gateway" "$(yq -N -o=json -I=0 'select(.metadata.name == "allow-guacamole") | .specs[] |
  select(.endpointSelector.matchLabels["app.kubernetes.io/name"] == "access-controller") | .egress[] |
  select(.toEndpoints[]?.matchLabels["io.kubernetes.pod.namespace"] == "seaweedfs")' "$TMP/allow-frame.yaml")" \
  '{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"seaweedfs"}}],"toPorts":[{"ports":[{"port":"8333","protocol":"TCP"}]}]}'

# 14. The nodes of the cluster (ACC-240).
targets() { yq -N 'select(.kind == "AccessTarget") | .metadata.namespace + "/" + .metadata.name' "$1"; }
same "access.nodes of values.yaml" "$(yq -N -o=json -I=0 '.access.nodes' "$chart_dir/values.yaml")" "[]"
same "the targets of the values of slot 52" "$(targets "$TMP/slot-render.yaml")" ""
NODES='access.nodes=[{"name":"cp-1","host":"10.0.0.11"},{"name":"worker-2","host":"192.168.40.2"}]'
render "$TMP/nodes.yaml" --set-json "$NODES"
same "the targets of two nodes" "$(targets "$TMP/nodes.yaml")" "$(printf '%s\n' "guacamole/cp-1" "guacamole/worker-2")"
same "the objects of two nodes beside the access plane" "$(objects "$TMP/nodes.yaml" | grep -v '^AccessTarget ')" "$(objects "$TMP/slot-render.yaml")"
same "the spec of a node's target" "$(yq -N -o=json -I=0 'select(.kind == "AccessTarget") | .spec' "$TMP/nodes.yaml")" \
  "$(printf '%s\n' '{"kind":"ssh","displayName":"Node cp-1","ssh":{"host":"10.0.0.11","node":true,"principals":["catalyst"]}}' \
    '{"kind":"ssh","displayName":"Node worker-2","ssh":{"host":"192.168.40.2","node":true,"principals":["catalyst"]}}')"
same "the labels of a node's target" "$(yq -N -o=json -I=0 'select(.kind == "AccessTarget" and .metadata.name == "cp-1") | .metadata.labels' "$TMP/nodes.yaml")" \
  "$(yq -N -o=json -I=0 'select(.kind == "ConfigMap" and .metadata.name == "access-rdp-accounts") | .metadata.labels' "$TMP/nodes.yaml")"
render "$TMP/nodes-no-digest.yaml" --set-json "$NODES" --set access.controller.image.digest=
same "the targets of two nodes with no digest" "$(targets "$TMP/nodes-no-digest.yaml")" ""
# Every region runs its own controller (ACC-250), so a mesh secondary has the
# targets of its own nodes, opened by its own controller.
render "$TMP/nodes-secondary.yaml" --set-json "$NODES" --set access.crossRegion.enabled=true --set access.crossRegion.role=secondary
same "the targets of two nodes in a mesh secondary" "$(targets "$TMP/nodes-secondary.yaml")" "$(printf '%s\n' "guacamole/cp-1" "guacamole/worker-2")"
render "$TMP/nodes-off.yaml" --set-json "$NODES" --set access.enabled=false
same "the targets of two nodes with access.enabled=false" "$(targets "$TMP/nodes-off.yaml")" ""
# refused <case> <value of access.nodes> <the render's message>
refused() {
  ! render "$TMP/refused.yaml" --set-json "access.nodes=$2" 2> "$TMP/refused.err" || fail "$1 rendered"
  grep -qF "$3" "$TMP/refused.err" || fail "$1 failed for another reason: $(cat "$TMP/refused.err")"
  echo "PASS: $1 fails the render"
}
refused "a name listed twice" '[{"name":"cp-1","host":"10.0.0.11"},{"name":"cp-1","host":"10.0.0.12"}]' 'access.nodes: the name cp-1 is listed twice'
refused "a host listed twice" '[{"name":"cp-1","host":"10.0.0.11"},{"name":"cp-2","host":"10.0.0.11"}]' 'access.nodes: the host 10.0.0.11 is listed twice'
refused "a host that is a DNS name" '[{"name":"cp-1","host":"cp-1.example"}]' 'access.nodes[0].host "cp-1.example": an IPv4 address'
refused "a host with an octet above 255" '[{"name":"cp-1","host":"10.0.0.256"}]' 'access.nodes[0].host "10.0.0.256": an IPv4 address'
refused "a node with no host" '[{"name":"cp-1"}]' 'access.nodes[0].host "": an IPv4 address'
refused "a name that is not a DNS label" '[{"name":"CP_1","host":"10.0.0.11"}]' 'access.nodes[0].name "CP_1": a DNS label'
refused "a node that is not a map" '["cp-1"]' 'access.nodes[0]: a map {name, host}'
refused "a value that is not a list" '{"cp-1":"10.0.0.11"}' 'access.nodes: a list of {name, host}'

echo "All render tests passed."
