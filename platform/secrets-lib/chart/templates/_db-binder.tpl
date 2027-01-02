{{- /*
openova.dbBinder (SEC-290) — the database engine of OpenBao for one
CloudNativePG cluster: the one binder of every database chart (variant C of
spike SEC-280, docs/ledger/plan/spikes/SEC-280.md).

Input: a dict
  ctx        the chart's root context
  cluster    the name of the CloudNativePG Cluster ([a-z0-9-], at most 50)
  namespace  the Cluster's namespace (default, when absent or null: the
             release's namespace; openova.secretsNamespace)
  static     [{serviceAccount, database, role, setRole, namespace}]: a role
             that the Cluster declares in managed.roles with login and no
             passwordSecret, whose password OpenBao sets. A second login,
             <role>_b (and <role>_c, where a cut change left two regions with
             different logins), is made beside it and they take turns (every 30
             days, and when openova.secrets.dbPasswordChange says so), so a
             change refuses nobody (SOV-664, _db-rotator.tpl): the pods of
             serviceAccount read user name AND password, both at
             db/static-creds/<ns>.<serviceAccount>.<database>. setRole
             (optional) is the role its sessions take at login (ALTER ROLE
             ... SET role), so the objects it creates belong to that role.
             namespace (optional, SEC-292) is the consumer's namespace when
             it is not the Cluster's: the consumer then reads the copy of
             its role in its own region's store, in one region too
             (openova.dbCopyKey, written by the copy below), never
             db/static-creds. The OpenBao role keeps the name
             <ns>.<serviceAccount>.<database>; a ServiceAccount of that
             name in the Cluster's namespace, which nothing else uses,
             reads the role for the copy. So the consumer's own service
             account is the one reader of the copy, and a service account
             of the Cluster's namespace that names an entry of its own
             namespace never also names an entry of another.
  peers      (optional, SEC-292; one region only) the ids of the other
             regions whose stores also receive the copies of the entries of
             another namespace (ClusterSecretStore vault-<peer>): their
             consumers log in to this region's database before the regions
             form a pair. Across regions (regions below) the peers are
             regions.peers and this input is not read.
  dynamic    [{serviceAccount, database, mode, ttl}]: users that OpenBao
             makes on a read of db/creds/<ns>.<serviceAccount>.<database>.<mode>
             by the pods of serviceAccount; mode ro or rw; ttl the lease of a
             user (optional, default 1h, at most 24h, <n>s, <n>m or <n>h).
             A user is a member of group role <database>_<mode> and its
             sessions take that role at login, so what it creates belongs
             to the group, never to the user.
  passwordChange   (optional, SOV-664) the word that asks for a change of
             the static roles' passwords, over openova.secrets.dbPasswordChange:
             each word is carried out once.
  regions    (optional, SEC-291) {name, self, primary, peers}: a database
             across regions (openova.dbRegions, _db-regions.tpl). Absent, or
             with no peer, everything below is as for one region; across
             regions the binder Job, the copies and the views change, as
             _db-regions.tpl says.
  A serviceAccount is a DNS label, a database, role or setRole
  [a-z_][a-z0-9_]* (a database at most 50 characters, so its group roles fit
  63); a role is none of postgres, streaming_replica, openbao_dbadmin,
  cnpg_pooler_pgbouncer, pg_*, and no group role; two entries never name one
  OpenBao role, and two static entries never name one database role.

With no entry nothing renders. Else, in the namespace:
  ConfigMap <cluster>-openbao-db-roles   one key per OpenBao role name
             (<ns>.<sa>.<database> for a static entry,
             <ns>.<sa>.<database>.<mode> for a dynamic one), the value a JSON
             object: serviceAccount, database and role (and setRole) of a
             static entry, serviceAccount, database, mode and ttl of a dynamic
             one. The binder Job reads its work list there, and so may any
             other reader that needs to know which roles exist.
  ServiceAccount, Role and RoleBinding <release>-openbao-db-binder   the
             binder's identity, one per release (a release calls this
             template once): get and list on pods and create on pods/exec of
             this namespace, to run psql as the database superuser inside the
             primary instance (local peer login), so no Secret holds a
             superuser password; with a static entry also what the rotator
             reads and writes (the PushSecrets, its status, and the
             SecretProviderClasses of the readers, which hold no secret: a
             ClusterRole <namespace>-<that name> where a reader lives in
             another namespace); bp-openbao's role db-binder binds the name.
  ConfigMap and CronJob openbao-db-rotate-<hash>   with a static entry: the
             rotator (_db-rotator.tpl), in one region too.
  CiliumNetworkPolicy <cluster>-openbao-db-engine   the OpenBao server pods
             reach this Cluster's instances on 5432, and nothing else; in
             every region, beside the Job that needs it.
  ConfigMap and Job openbao-db-bind-<hash>   the binder: its script, and the
             Job named with a hash of every input (the roles, the cluster, the
             script, the image, the address, the identity), so a change runs
             a new Job and an unchanged chart runs none.
  ServiceAccount <serviceAccount>   per static entry of another namespace,
             in every region: the identity of its copy.
  VaultDynamicSecret and PushSecret <cluster>-db-copy-<hash of the OpenBao
             role>, and <that name>-<peer> per peer   per static entry of
             another namespace, one region only: every minute External
             Secrets reads the role as that service account and writes
             username and password at its copy's key, the first pair into
             this region's own store (openova.dbOwnStore), each other into
             its peer's store
             (openova.dbCopyObjects). One pair per store: a store a push
             cannot reach yet (a peer before the mesh) never holds back the
             copy of this region's own consumers.
             Across regions the owner region writes every copy
             (_db-regions.tpl).

What the Job does (openova.dbBinderScript), in order. It never polls: a
prerequisite that is not there yet ends the run with exit 1 before anything
is changed, and kubelet runs it again in the same pod after its growing pause
(10 seconds up to 5 minutes), without an end: nothing else would run this Job
again, and a first boot must heal by itself. Every other failure exits 1 too,
so a lasting fault stays visible as a Job that is not complete, its message in
the log of the last run:
  1. needs the Cluster's primary instance (label
     cnpg.io/instanceRole=primary, Running, not in recovery, PostgreSQL 16
     or later), every static role (the operator creates it from
     managed.roles) and every database of the list;
  2. logs in to this region's OpenBao as role db-binder, whose policy must
     grant create and update on the connection db/config/<ns>.<cluster> and
     on every role of the list;
  3. as the superuser inside that instance (psql over its local socket,
     statement logging off for the session, a failed statement too), the
     setup step of variant C:
     makes the management role openbao_dbadmin OUTSIDE managed.roles, LOGIN
     CREATEROLE NOSUPERUSER NOINHERIT, with a new random password; gives it
     pg_signal_backend (to end a user's sessions at revocation) and the ADMIN
     OPTION, with INHERIT FALSE and SET FALSE, on each group role (made
     NOLOGIN where it is missing) and on each static role, and nothing
     else, so it holds no privilege on data; sets each static role's setRole;
     in each database of a dynamic entry gives <database>_ro read and
     <database>_rw read and write on schema public, now and by default
     privileges for what its owner and <database>_rw create later;
  4. writes the connection (user openbao_dbadmin, the new password, which is
     written nowhere else: no Secret, no file outside the Job's memory,
     scram-sha-256 so OpenBao sends only a password's hash, allowed_roles
     exactly the list, connections at most 5 s old), each static role that
     never existed (one region only; OpenBao sets its password at once; every
     later write of it is the rotator's) and each
     dynamic role (max_ttl 24h; creation CREATE ROLE ... IN ROLE
     <database>_<mode> and ALTER ROLE ... SET role TO <database>_<mode>;
     revocation ends the user's sessions, then DROP ROLE IF EXISTS only, no
     REASSIGN OWNED and no DROP OWNED); then revokes its own token.
It never deletes a role it no longer lists, never reads a credential and
never calls rotate-root. The CiliumNetworkPolicy above admits the OpenBao
server pods on port 5432, so no calling chart has to; on a cluster without
Cilium (no cilium.io/v2 API) it does not render, and a default deny there must
admit them itself.

Settings, under .Values.openova.secrets (all optional):
  openbaoAddress   default the listener of the stage, openova.openbao.address (SEC-330)
  openbaoNamespace default openbao, the namespace of the server pods admitted
  dbBinderImage    default harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4
                   (kubectl, curl and jq)
  dbPasswordChange default empty: a word, for example a date. A word the
                   rotator has not carried out yet changes the password of
                   every static entry of the release once (_db-rotator.tpl)
*/ -}}
{{- define "openova.dbBinder" -}}
{{- $ctx := .ctx -}}
{{- $ns := include "openova.secretsNamespace" (dict "in" . "ctx" $ctx) -}}
{{- $s := ($ctx.Values.openova | default dict).secrets | default dict -}}
{{- $addr := $s.openbaoAddress | default (include "openova.openbao.address" $ctx) -}}
{{- $image := $s.dbBinderImage | default "harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4" -}}
{{- $cluster := toString (.cluster | default "") -}}
{{- if or (gt (len $cluster) 50) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $cluster)) }}{{ fail (printf "openova.dbBinder: cluster %q is not a CloudNativePG Cluster name ([a-z0-9-], at most 50 characters)" $cluster) }}{{ end -}}
{{- $static := .static | default list -}}
{{- $dynamic := .dynamic | default list -}}
{{- if not (and (kindIs "slice" $static) (kindIs "slice" $dynamic)) }}{{ fail "openova.dbBinder: static and dynamic must be lists" }}{{ end -}}
{{- $label := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" -}}
{{- $ident := "^[a-z_][a-z0-9_]*$" -}}
{{- $reserved := list "postgres" "streaming_replica" "openbao_dbadmin" "cnpg_pooler_pgbouncer" -}}
{{- $roles := dict -}}
{{- $dbRoles := dict -}}
{{- $groups := dict -}}
{{- range $dynamic -}}
{{- $e := . | default dict -}}
{{- $sa := toString ($e.serviceAccount | default "") -}}
{{- $db := toString ($e.database | default "") -}}
{{- $mode := toString ($e.mode | default "") -}}
{{- $ttl := toString ($e.ttl | default "1h") -}}
{{- if or (gt (len $sa) 63) (not (regexMatch $label $sa)) }}{{ fail (printf "openova.dbBinder: dynamic serviceAccount %q is not a service account name (a DNS label)" $sa) }}{{ end -}}
{{- if or (gt (len $db) 50) (not (regexMatch $ident $db)) }}{{ fail (printf "openova.dbBinder: dynamic database %q is not [a-z_][a-z0-9_]* of at most 50 characters" $db) }}{{ end -}}
{{- if not (has $mode (list "ro" "rw")) }}{{ fail (printf "openova.dbBinder: dynamic mode %q of %s/%s is neither ro nor rw" $mode $sa $db) }}{{ end -}}
{{- if not (regexMatch "^[1-9][0-9]{0,5}[smh]$" $ttl) }}{{ fail (printf "openova.dbBinder: ttl %q of %s/%s/%s is not <n>s, <n>m or <n>h" $ttl $sa $db $mode) }}{{ end -}}
{{- $sec := int (trimSuffix "s" (trimSuffix "m" (trimSuffix "h" $ttl))) -}}
{{- if hasSuffix "m" $ttl }}{{ $sec = mul $sec 60 }}{{ else if hasSuffix "h" $ttl }}{{ $sec = mul $sec 3600 }}{{ end -}}
{{- if gt $sec 86400 }}{{ fail (printf "openova.dbBinder: ttl %q of %s/%s/%s is longer than 24h" $ttl $sa $db $mode) }}{{ end -}}
{{- $name := printf "%s.%s.%s.%s" $ns $sa $db $mode -}}
{{- if hasKey $roles $name }}{{ fail (printf "openova.dbBinder: the OpenBao role %s is listed twice" $name) }}{{ end -}}
{{- $_ := set $roles $name (dict "serviceAccount" $sa "database" $db "mode" $mode "ttl" $ttl | toJson) -}}
{{- $_ := set $groups (printf "%s_ro" $db) $db -}}
{{- $_ := set $groups (printf "%s_rw" $db) $db -}}
{{- end -}}
{{- $local := dict -}}
{{- range $dynamic }}{{ $_ := set $local (toString .serviceAccount) true }}{{ end -}}
{{- $copiers := dict -}}
{{- $setRoles := list -}}
{{- range $static -}}
{{- $e := . | default dict -}}
{{- $sa := toString ($e.serviceAccount | default "") -}}
{{- $db := toString ($e.database | default "") -}}
{{- $role := toString ($e.role | default "") -}}
{{- $set := toString ($e.setRole | default "") -}}
{{- $cns := toString ($e.namespace | default $ns) -}}
{{- if or (gt (len $sa) 63) (not (regexMatch $label $sa)) }}{{ fail (printf "openova.dbBinder: static serviceAccount %q is not a service account name (a DNS label)" $sa) }}{{ end -}}
{{- if or (gt (len $cns) 63) (not (regexMatch $label $cns)) }}{{ fail (printf "openova.dbBinder: the namespace %q of the static entry of %s/%s is not a namespace name (a DNS label)" $cns $sa $db) }}{{ end -}}
{{- if eq $cns $ns }}{{ $_ := set $local $sa true }}{{ else }}{{ $_ := set $copiers $sa $cns }}{{ end -}}
{{- if or (gt (len $db) 50) (not (regexMatch $ident $db)) }}{{ fail (printf "openova.dbBinder: static database %q is not [a-z_][a-z0-9_]* of at most 50 characters" $db) }}{{ end -}}
{{- range list $role $set -}}
{{- if and (ne . "") (or (gt (len .) 63) (not (regexMatch $ident .)) (has . $reserved) (hasPrefix "pg_" .)) }}{{ fail (printf "openova.dbBinder: %q is not a role a static entry may name ([a-z_][a-z0-9_]*, at most 63 characters, not reserved)" .) }}{{ end -}}
{{- end -}}
{{- if eq $role "" }}{{ fail (printf "openova.dbBinder: the static entry of %s/%s names no role" $sa $db) }}{{ end -}}
{{- if hasKey $groups $role }}{{ fail (printf "openova.dbBinder: static role %q is a group role of the dynamic entries" $role) }}{{ end -}}
{{- if hasKey $dbRoles $role }}{{ fail (printf "openova.dbBinder: database role %q is named by two static entries" $role) }}{{ end -}}
{{- $_ := set $dbRoles $role true -}}
{{- $name := printf "%s.%s.%s" $ns $sa $db -}}
{{- if hasKey $roles $name }}{{ fail (printf "openova.dbBinder: the OpenBao role %s is listed twice" $name) }}{{ end -}}
{{- $v := dict "serviceAccount" $sa "database" $db "role" $role -}}
{{- if ne $set "" }}{{ $_ := set $v "setRole" $set }}{{ $setRoles = append $setRoles $set }}{{ end -}}
{{- if ne $cns $ns }}{{ $_ := set $v "namespace" $cns }}{{ end -}}
{{- $_ := set $roles $name ($v | toJson) -}}
{{- end -}}
{{- range $role := keys $dbRoles -}}
{{- if gt (len $role) 61 }}{{ fail (printf "openova.dbBinder: static role %q has more than 61 characters: its second login %s_b would not fit 63" $role $role) }}{{ end -}}
{{- range $second := list (printf "%s_b" $role) (printf "%s_c" $role) -}}
{{- if or (hasKey $dbRoles $second) (hasKey $groups $second) (has $second $setRoles) }}{{ fail (printf "openova.dbBinder: %q is the second login of static role %q, which the rotator makes, and another entry names it" $second $role) }}{{ end -}}
{{- end -}}
{{- end -}}
{{- range $sa, $cns := $copiers -}}
{{- if hasKey $local $sa }}{{ fail (printf "openova.dbBinder: service account %s of namespace %s names an entry of its own namespace and copies the static role of namespace %s: the copy's identity must be no consumer's, or that consumer could read another namespace's password" $sa $ns $cns) }}{{ end -}}
{{- end -}}
{{- $peers := .peers | default list -}}
{{- if not (kindIs "slice" $peers) }}{{ fail "openova.dbBinder: peers must be a list of region ids" }}{{ end -}}
{{- range $peers -}}
{{- if or (gt (len (toString .)) 63) (not (regexMatch $label (toString .))) }}{{ fail (printf "openova.dbBinder: peer %q is not a region id (a DNS label)" (toString .)) }}{{ end -}}
{{- end -}}
{{- $rg := include "openova.dbRegions" (dict "in" . "ns" $ns "cluster" $cluster) | fromJson -}}
{{- /* What the rotator works for: the pair, or the one Cluster of one region. */ -}}
{{- $rot := ternary $rg (dict "multi" false "name" $cluster "self" "local" "primary" "local" "peers" list "owner" true) $rg.multi -}}
{{- if $roles -}}
{{- $sa := include "openova.secretsReleaseName" (dict "spec" (dict "perRelease" true) "name" "openbao-db-binder" "ctx" $ctx "where" "openova.dbBinder: ServiceAccount <release>-openbao-db-binder") -}}
{{- $script := include "openova.dbBinderScript" (dict "rg" $rg) -}}
{{- $names := keys $roles | sortAlpha -}}
{{- $lines := list -}}
{{- range $names }}{{ $lines = append $lines (printf "%s=%s" . (index $roles .)) }}{{ end -}}
{{- $hash := sha256sum (printf "%s|%s|%s|%s|%s|%s|%s" $ns $cluster (join "\n" $lines) $script $image $addr $sa) | trunc 10 -}}
{{- $job := printf "openbao-db-bind-%s" $hash }}
{{- include "openova.openbao.listenerTrust" (dict "name" (printf "%s-openbao-db-ca" $cluster) "namespace" $ns) }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ printf "%s-openbao-db-roles" $cluster }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
    secrets.openova.io/db-cluster: {{ $cluster | quote }}
data:
{{- range $names }}
  {{ . }}: {{ index $roles . | quote }}
{{- end }}
{{- if $ctx.Capabilities.APIVersions.Has "cilium.io/v2" }}
---
# OpenBao opens the connection itself while db/config is written, and at every
# rotation after it. Without this rule a namespace with a default deny drops
# that flow. enableDefaultDeny false: the rule only adds, it never starts a
# default deny for the instances of a namespace that has none.
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: {{ printf "%s-openbao-db-engine" $cluster }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
    secrets.openova.io/db-cluster: {{ $cluster | quote }}
spec:
  description: "OpenBao's server pods reach the instances of the bound database cluster on 5432."
  endpointSelector:
    matchLabels:
      cnpg.io/cluster: {{ $cluster | quote }}
  enableDefaultDeny:
    ingress: false
  ingress:
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: {{ $s.openbaoNamespace | default "openbao" | quote }}
            app.kubernetes.io/name: openbao
            component: server
      toPorts:
        - ports:
            - port: "5432"
              protocol: TCP
{{- end }}
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ $sa }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: {{ $sa }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
rules:
  # Find the primary instance of the Cluster.
  - apiGroups: [""]
    resources: [pods]
    verbs: [get, list]
  # Run psql as the superuser inside it, over its local socket: no Secret
  # holds a superuser password. get covers the WebSocket upgrade of a newer
  # kubectl against an older API server.
  - apiGroups: [""]
    resources: [pods/exec]
    verbs: [get, create]
{{- if or $rg.multi $static }}
  # The same identity runs the rotator (SEC-291, SOV-664): it reads whether
  # External Secrets wrote the copies of a static role and whether its readers
  # take the user name with the password, and writes its status.
  - apiGroups: [external-secrets.io]
    resources: [pushsecrets]
    verbs: [get]
  - apiGroups: [""]
    resources: [configmaps]
    verbs: [create]
  - apiGroups: [""]
    resources: [configmaps]
    resourceNames: [{{ printf "%s-openbao-db-rotation" $rot.name | quote }}]
    verbs: [get, patch]
  - apiGroups: [secrets-store.csi.x-k8s.io]
    resources: [secretproviderclasses]
    verbs: [get, list]
{{- end }}
{{- if and $rg.multi $static }}
  - apiGroups: [generators.external-secrets.io]
    resources: [fakes]
    resourceNames: [{{ printf "%s-db-region-readers" $rg.name | quote }}]
    verbs: [get, patch]
{{- end }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ $sa }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: {{ $sa }}
subjects:
  - kind: ServiceAccount
    name: {{ $sa }}
    namespace: {{ $ns | quote }}
{{- if $copiers }}
---
# The readers of a copy live in other namespaces, which may not exist yet when
# this release installs, so no Role of theirs can be rendered here.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: {{ printf "%s-%s" $ns $sa }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
rules:
  - apiGroups: [secrets-store.csi.x-k8s.io]
    resources: [secretproviderclasses]
    verbs: [get, list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: {{ printf "%s-%s" $ns $sa }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: {{ printf "%s-%s" $ns $sa }}
subjects:
  - kind: ServiceAccount
    name: {{ $sa }}
    namespace: {{ $ns | quote }}
{{- end }}
{{- range $copier := keys $copiers | sortAlpha }}
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ $copier }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-copy
    secrets.openova.io/library: secrets-lib
automountServiceAccountToken: false
{{- end }}
{{- if not $rg.multi }}
{{- $copyLabels := dict "app.kubernetes.io/name" "openbao-db-copy" "secrets.openova.io/library" "secrets-lib" "secrets.openova.io/db-cluster" $cluster -}}
{{- range $n := $names }}
{{- $e := index $roles $n | fromJson }}
{{- if hasKey $e "namespace" }}
{{- $copy := include "openova.dbCopyName" (dict "cluster" $cluster "n" $n) }}
{{- include "openova.dbCopyObjects" (dict "name" $copy "ns" $ns "n" $n "e" $e "addr" $addr "trust" (printf "%s-openbao-db-ca" $cluster) "labels" $copyLabels "stores" (list (include "openova.dbOwnStore" $ctx | fromJson))) }}
{{- range $peer := $peers }}
{{- include "openova.dbCopyObjects" (dict "name" (printf "%s-%s" $copy $peer) "ns" $ns "n" $n "e" $e "addr" $addr "trust" (printf "%s-openbao-db-ca" $cluster) "labels" $copyLabels "stores" (list (dict "kind" "ClusterSecretStore" "name" (printf "vault-%s" $peer)))) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- if or (not $rg.multi) $rg.owner }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ $job }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
data:
  bind.sh: |
{{ $script | indent 4 }}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: {{ $job }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: openbao-db-binder
    secrets.openova.io/library: secrets-lib
    secrets.openova.io/db-cluster: {{ $cluster | quote }}
spec:
  # The retries are the wait for the Cluster, its roles and OpenBao (bind.sh).
  # Nothing else runs this Job again, so it never gives up (the largest
  # backoffLimit there is): one pod, its container restarted in place with
  # kubelet's growing pause of at most 5 minutes.
  backoffLimit: 2147483647
  template:
    metadata:
      labels:
        app.kubernetes.io/name: openbao-db-binder
        secrets.openova.io/library: secrets-lib
    spec:
      restartPolicy: OnFailure
      serviceAccountName: {{ $sa }}
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65534
        runAsGroup: 65534
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: bind
          image: {{ $image | quote }}
          imagePullPolicy: IfNotPresent
          command: ["/bin/sh"]
          args: ["/etc/openbao-db-bind/script/bind.sh"]
          env:
            - {name: BAO_ADDR, value: {{ $addr | quote }}}
            - {name: BAO_CACERT, value: /etc/openbao-listener/ca.crt}
            - {name: BAO_K8S_AUTH_PATH, value: kubernetes}
            - {name: BAO_ROLE, value: db-binder}
            - {name: JWT_FILE, value: /var/run/secrets/openova-db-bind/jwt}
            - {name: KUBE_API, value: "https://kubernetes.default.svc"}
            - {name: KUBE_DIR, value: /var/run/secrets/openova-db-bind-kube}
            - {name: DB_NAMESPACE, value: {{ $ns | quote }}}
            - {name: DB_CLUSTER, value: {{ $cluster | quote }}}
            - {name: ROLES_DIR, value: /etc/openbao-db-bind/roles}
            - {name: STATUS_NAME, value: {{ printf "%s-openbao-db-rotation" $rot.name | quote }}}
            - {name: WORK_DIR, value: /work}
            - {name: HOME, value: /work}
            # kubectl's discovery cache: on disk, not in the memory volume of the password.
            - {name: KUBECACHEDIR, value: /cache}
          resources:
            requests:
              cpu: "10m"
              memory: "32Mi"
            limits:
              cpu: "200m"
              memory: "256Mi"
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ALL]
          volumeMounts:
            - {name: script, mountPath: /etc/openbao-db-bind/script, readOnly: true}
            - {name: roles, mountPath: /etc/openbao-db-bind/roles, readOnly: true}
            - {name: jwt, mountPath: /var/run/secrets/openova-db-bind, readOnly: true}
            - {name: kube, mountPath: /var/run/secrets/openova-db-bind-kube, readOnly: true}
            - {name: work, mountPath: /work}
            - {name: cache, mountPath: /cache}
            - {name: openbao-ca, mountPath: /etc/openbao-listener, readOnly: true}
      volumes:
        - name: script
          configMap:
            name: {{ $job }}
        - name: roles
          configMap:
            name: {{ printf "%s-openbao-db-roles" $cluster }}
        - name: jwt
          projected:
            sources:
              - serviceAccountToken:
                  audience: openbao
                  expirationSeconds: 600
                  path: jwt
        - name: kube
          projected:
            sources:
              - serviceAccountToken:
                  expirationSeconds: 3600
                  path: token
              - configMap:
                  name: kube-root-ca.crt
                  items:
                    - {key: ca.crt, path: ca.crt}
        - name: work
          emptyDir:
            medium: Memory
            sizeLimit: 8Mi
        - name: cache
          emptyDir:
            sizeLimit: 64Mi
        - name: openbao-ca
          configMap:
            name: {{ printf "%s-openbao-db-ca" $cluster }}
            items: [{key: ca.crt, path: ca.crt}]
{{- end }}
{{- if or $rg.multi $static }}
{{- include "openova.dbRegionsObjects" (dict "ctx" $ctx "ns" $ns "cluster" $cluster "rg" $rot "waits" (ternary $peers list (and (not $rg.multi) (gt (len $copiers) 0))) "sa" $sa "roles" $roles "image" $image "addr" $addr "trust" (printf "%s-openbao-db-ca" $cluster) "passwordChange" $.passwordChange) }}
{{- end }}
{{- end -}}
{{- end -}}

{{- /*
openova.dbBinderScript (SEC-290) — the script of the binder Job of
openova.dbBinder; its steps are described there. Input: the same dict (it
renders no value of it: the work list is the mounted ConfigMap). Every input
is a plain value of the environment, none named with a word that policy
secret-not-in-env refuses (SEC-256). The management password passes only
through the shell's memory, a file of the Job's memory volume and the
standard input of psql and jq; it is never an argument, an environment
value or a line of the log, and psql runs it with statement logging off.
*/ -}}
{{- define "openova.dbBinderScript" -}}
{{- $multi := .rg.multi -}}
#!/bin/sh
# openbao-db-bind (SEC-290): the database engine of one CloudNativePG cluster.
set -eu
umask 077
# The placeholders OpenBao fills in (written so for the chart's template engine).
LB='{{ "{{" }}'
RB='{{ "}}" }}'
MGMT=openbao_dbadmin
CONN="$DB_NAMESPACE.$DB_CLUSTER"
say() { echo "openbao-db-bind: $*"; }
die() { echo "openbao-db-bind: FATAL: $*" >&2; exit 1; }
last() { printf '%s\n' "$1" | tail -n 1; }
body() { printf '%s\n' "$1" | sed '$d'; }
# errors <psql output>: its error lines only, never a statement's text.
errors() { printf '%s\n' "$1" | grep -E '(ERROR|FATAL):' | grep -v -E '^ *LINE [0-9]' | head -n 3; }
# req <method> <url> [curl args]: the body, then the status.
req() {
  _m="$1"; _u="$2"; shift 2
  curl -sS --cacert "$BAO_CACERT" --max-time 20 --retry 3 --retry-connrefused -X "$_m" -w '\n%{http_code}' "$@" "$_u"
}
# bao <method> <path> [file]: one call of this region's OpenBao with the token.
bao() {
  if [ $# -ge 3 ]; then req "$1" "$BAO_ADDR/v1/$2" -H "@$WORK_DIR/bao-auth" --data-binary "@$3"
  else req "$1" "$BAO_ADDR/v1/$2" -H "@$WORK_DIR/bao-auth"; fi
}
cleanup() {
  if [ -f "$WORK_DIR/bao-auth" ]; then
    curl -sS --cacert "$BAO_CACERT" --max-time 10 -H "@$WORK_DIR/bao-auth" -X POST "$BAO_ADDR/v1/auth/token/revoke-self" >/dev/null 2>&1 || true
  fi
  rm -f "$WORK_DIR/bao-auth" "$WORK_DIR/mgmt" "$WORK_DIR/setup.sql" "$WORK_DIR/config.json"
}
trap cleanup EXIT
# later <what>: a prerequisite is not there yet. Nothing is changed before
# every prerequisite is there: exit 1, and Kubernetes runs the script again in
# the same pod after its growing pause (at most 5 minutes), until it succeeds.
later() { echo "openbao-db-bind: FATAL: $1; the Job tries again" >&2; exit 1; }
ident() { printf '%s\n' "$1" | grep -q -x -E '[a-z_][a-z0-9_]{0,62}' || die "$2 '$1' is not a role or database name"; }
# quoted <word>...: the words as a list of SQL string literals.
quoted() { _l=""; for _w in "$@"; do _l="${_l:+$_l,}'$_w'"; done; printf '%s' "$_l"; }

[ -r "$JWT_FILE" ] || die "the service-account token $JWT_FILE is not mounted"
[ -r "$KUBE_DIR/token" ] || die "the API token $KUBE_DIR/token is not mounted"
# The work list, from the roles ConfigMap: one line per role.
: > "$WORK_DIR/static"
: > "$WORK_DIR/dynamic"
for f in "$ROLES_DIR"/*; do
  [ -f "$f" ] || continue
  n="$(basename "$f")"
  case "$n" in "$DB_NAMESPACE".*) ;; *) die "role $n is not of namespace $DB_NAMESPACE" ;; esac
  if jq -e 'has("role")' "$f" >/dev/null; then
    jq -r --arg n "$n" '[$n, .serviceAccount, .database, .role, (.setRole // "-")] | join(" ")' "$f" >> "$WORK_DIR/static"
  else
    jq -r --arg n "$n" '[$n, .serviceAccount, .database, .mode, .ttl] | join(" ")' "$f" >> "$WORK_DIR/dynamic"
  fi
done
[ -s "$WORK_DIR/static" ] || [ -s "$WORK_DIR/dynamic" ] || die "no role in $ROLES_DIR"
ROLES=""; DBS=""; GRPS=""; STATICS=""; PATHS="db/config/$CONN"
while read -r n sa db role setrole; do
  ident "$db" database; ident "$role" role; [ "$setrole" = - ] || ident "$setrole" setRole
  ROLES="$ROLES $n"; STATICS="$STATICS $role"; PATHS="$PATHS db/static-roles/$n"
  case " $DBS " in *" $db "*) ;; *) DBS="$DBS $db" ;; esac
done < "$WORK_DIR/static"
while read -r n sa db mode ttl; do
  ident "$db" database
  case "$mode" in ro|rw) ;; *) die "role $n: mode '$mode' is neither ro nor rw" ;; esac
  printf '%s\n' "$ttl" | grep -q -x -E '[1-9][0-9]{0,5}[smh]' || die "role $n: ttl '$ttl' is not <n>s, <n>m or <n>h"
  ROLES="$ROLES $n"; PATHS="$PATHS db/roles/$n"
  case " $DBS " in *" $db "*) ;; *) DBS="$DBS $db" ;; esac
  case " $GRPS " in *" ${db}_ro "*) ;; *) GRPS="$GRPS ${db}_ro ${db}_rw" ;; esac
done < "$WORK_DIR/dynamic"
say "cluster $CONN: roles$ROLES"

# 1. The primary instance, the static roles and the databases.
cat > "$WORK_DIR/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters:
  - name: here
    cluster: {server: "$KUBE_API", certificate-authority: "$KUBE_DIR/ca.crt"}
users:
  - name: binder
    user: {tokenFile: "$KUBE_DIR/token"}
contexts:
  - name: here
    context: {cluster: here, user: binder, namespace: "$DB_NAMESPACE"}
current-context: here
EOF
export KUBECONFIG="$WORK_DIR/kubeconfig"
# sql <pod> <database> [psql flags]: psql as the superuser inside the pod over
# its local socket, the statements on standard input.
sql() {
  _p="$1"; _d="$2"; shift 2
  kubectl -n "$DB_NAMESPACE" exec -i "$_p" -c postgres -- psql -X -q -v ON_ERROR_STOP=1 -U postgres -d "$_d" "$@"
}
pod="$(kubectl -n "$DB_NAMESPACE" get pods -l "cnpg.io/cluster=$DB_CLUSTER,cnpg.io/instanceRole=primary" \
  --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)" || pod=""
pod="${pod%% *}"
[ -n "$pod" ] || later "no running primary instance of Cluster $DB_CLUSTER"
q="SELECT CASE WHEN pg_catalog.pg_is_in_recovery() THEN 'standby' WHEN pg_catalog.current_setting('server_version_num')::int < 160000 THEN 'old' ELSE 'primary' END
|| '|' || coalesce((SELECT string_agg(r, ' ') FROM unnest(ARRAY[$(quoted $STATICS)]::text[]) r WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = r)), '')
|| '|' || coalesce((SELECT string_agg(d, ' ') FROM unnest(ARRAY[$(quoted $DBS)]::text[]) d WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_database WHERE datname = d)), '');"
st="$(printf '%s\n' "$q" | sql "$pod" postgres -t -A 2>&1)" || later "psql in $pod failed: $(errors "$st")"
case "$st" in
  old*) die "the server of $pod is older than PostgreSQL 16: the ADMIN OPTION without INHERIT and SET needs 16" ;;
  "primary||") say "primary instance $pod" ;;
  primary*) later "in $pod: missing roles|databases: $(printf '%s' "$st" | cut -d'|' -f2-)" ;;
  *) later "$pod answers '$st', not primary" ;;
esac

# 2. Log in to OpenBao; the policy must grant create and update on every path.
out="$(printf '{"role":"%s","jwt":"%s"}' "$BAO_ROLE" "$(cat "$JWT_FILE")" \
  | req POST "$BAO_ADDR/v1/auth/$BAO_K8S_AUTH_PATH/login" --data-binary @-)" || true
t="$(body "$out" | jq -r '.auth.client_token // empty' 2>/dev/null)" || t=""
[ -n "$t" ] || later "login as $BAO_ROLE on auth/$BAO_K8S_AUTH_PATH refused (HTTP $(last "$out")): the store does not bind this service account yet"
printf 'X-Vault-Token: %s\n' "$t" > "$WORK_DIR/bao-auth"
t=""
missing=""
for p in $PATHS; do
  o="$(printf '{"paths":["%s"]}' "$p" | bao POST sys/capabilities-self /dev/stdin)" || true
  body "$o" | jq -e --arg p "$p" '(.[$p] // []) as $c | ($c | index("create")) != null and ($c | index("update")) != null' >/dev/null 2>&1 \
    || missing="$missing $p"
done
[ -z "$missing" ] || later "no create and update right on:$missing"

# 3. The setup step, as the superuser: the management role outside managed.roles.
pw=""
while [ "${#pw}" -lt 40 ]; do pw="$pw$(head -c 96 /dev/urandom | LC_ALL=C tr -dc 'A-Za-z0-9')"; done
pw="$(printf '%s' "$pw" | cut -c1-40)"
printf '%s' "$pw" > "$WORK_DIR/mgmt"
{
  # No statement of this session reaches the server's log, a failed one neither.
  echo "SET log_statement = 'none';"
  echo "SET log_min_duration_statement = -1;"
  echo "SET log_min_error_statement = panic;"
  echo "DO \$do\$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '$MGMT') THEN CREATE ROLE $MGMT; END IF; END \$do\$;"
  echo "ALTER ROLE $MGMT WITH LOGIN NOSUPERUSER NOCREATEDB CREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD '$pw';"
  echo "GRANT pg_signal_backend TO $MGMT WITH INHERIT TRUE, SET FALSE;"
  for g in $GRPS; do
    echo "DO \$do\$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '$g') THEN CREATE ROLE \"$g\" NOLOGIN; END IF; END \$do\$;"
    echo "GRANT \"$g\" TO $MGMT WITH ADMIN OPTION, INHERIT FALSE, SET FALSE;"
  done
  while read -r n sa db role setrole; do
    echo "GRANT \"$role\" TO $MGMT WITH ADMIN OPTION, INHERIT FALSE, SET FALSE;"
    if [ "$setrole" = - ]; then echo "ALTER ROLE \"$role\" RESET role;"; else echo "ALTER ROLE \"$role\" SET role TO '$setrole';"; fi
    # The second login, where the rotator made it already, takes the same role.
    [ "$setrole" != - ] || setrole="$role"
    for l in "${role}_b" "${role}_c"; do
      echo "DO \$do\$ BEGIN IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '$l') THEN ALTER ROLE \"$l\" SET role TO '$setrole'; END IF; END \$do\$;"
    done
  done < "$WORK_DIR/static"
  for db in $(cut -d' ' -f3 "$WORK_DIR/dynamic" | sort -u); do
    # printf, never echo: a shell whose echo reads \c as "stop" would drop the line.
    printf '%s\n' "\\connect $db"
    printf '%s\n' "SELECT pg_catalog.pg_get_userbyid(datdba) AS owner FROM pg_catalog.pg_database WHERE datname = current_database() \\gset"
    echo "GRANT USAGE ON SCHEMA public TO \"${db}_ro\";"
    echo "GRANT USAGE, CREATE ON SCHEMA public TO \"${db}_rw\";"
    echo "GRANT SELECT ON ALL TABLES IN SCHEMA public TO \"${db}_ro\";"
    echo "GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO \"${db}_rw\";"
    echo "GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO \"${db}_rw\";"
    for o in ':"owner"' "\"${db}_rw\""; do
      echo "ALTER DEFAULT PRIVILEGES FOR ROLE $o IN SCHEMA public GRANT SELECT ON TABLES TO \"${db}_ro\";"
      echo "ALTER DEFAULT PRIVILEGES FOR ROLE $o IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO \"${db}_rw\";"
      echo "ALTER DEFAULT PRIVILEGES FOR ROLE $o IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO \"${db}_rw\";"
    done
  done
} > "$WORK_DIR/setup.sql"
pw=""
out="$(sql "$pod" postgres < "$WORK_DIR/setup.sql" 2>&1)" || { rm -f "$WORK_DIR/setup.sql"; die "the setup step in $pod failed: $(errors "$out")"; }
rm -f "$WORK_DIR/setup.sql"
say "setup step done in $pod: $MGMT, groups${GRPS:- none}, static roles${STATICS:- none}"

# 4. The connection, the static roles and the dynamic roles.
jq -n --rawfile pw "$WORK_DIR/mgmt" --arg roles "${ROLES# }" \
  --arg url "postgresql://${LB}username${RB}:${LB}password${RB}@$DB_CLUSTER-rw.$DB_NAMESPACE.svc:5432/postgres?sslmode=require" \
  '{plugin_name: "postgresql-database-plugin", connection_url: $url, username: "openbao_dbadmin", password: $pw,
    allowed_roles: ($roles | split(" ")), password_authentication: "scram-sha-256", max_connection_lifetime: "5s",
    verify_connection: true}' > "$WORK_DIR/config.json"
rm -f "$WORK_DIR/mgmt"
{{- if $multi }}
# Across regions a user's name carries the mark of the region whose store
# issued it (SEC-291), so the reaper of a later primary knows that its own
# store holds no lease of it (openova.dbReaperScript). OpenBao reads
# username_template from the connection (db/config), never from a role; each
# region writes its own connection, so each region's users carry its mark.
jq --arg u "dbe-{{ .rg.mark }}-${LB}random 20 | lowercase${RB}-${LB}unix_time${RB}" '. + {username_template: $u}' "$WORK_DIR/config.json" > "$WORK_DIR/config2.json" \
  || { rm -f "$WORK_DIR/config2.json"; die "adding username_template to the connection failed"; }
mv "$WORK_DIR/config2.json" "$WORK_DIR/config.json"
{{- end }}
o="$(bao POST "db/config/$CONN" "$WORK_DIR/config.json")" || true
rm -f "$WORK_DIR/config.json"
case "$(last "$o")" in 200|204) say "connection db/config/$CONN written" ;; *) die "writing db/config/$CONN failed (HTTP $(last "$o")): $(body "$o")" ;; esac
{{- if not $multi }}
# A static role is created here only the first time, so a first boot need not
# wait for the rotator. One that exists, or whose change is under way, is the
# rotator's (openova.dbRotatorScript): a write here could set a new password on
# the login the pods hold (SOV-664).
while read -r n sa db role setrole; do
  o="$(bao GET "db/static-roles/$n")" || true
  case "$(last "$o")" in
    200) say "static role db/static-roles/$n exists: the rotator keeps it"; continue ;;
    404) ;;
    *) die "reading db/static-roles/$n failed (HTTP $(last "$o"))" ;;
  esac
  known="$(kubectl -n "$DB_NAMESPACE" get configmap "$STATUS_NAME" --ignore-not-found -o json < /dev/null)" || die "ConfigMap $STATUS_NAME could not be read"
  known="$(printf '%s' "$known" | jq -r --arg n "$n" '(.metadata.annotations["secrets.openova.io/db-login-memory"] // "{}") | (fromjson? // {}) | .[$n] // {} | .login // .turn_to // empty')" || known=""
  cns="$(jq -r --arg ns "$DB_NAMESPACE" '.namespace // $ns' "$ROLES_DIR/$n")"
  copy=404
  [ "$cns" = "$DB_NAMESPACE" ] || { o="$(bao GET "secret/data/openova/apps/$DB_NAMESPACE/db.static/$cns/$sa/$db")" || true; copy="$(last "$o")"; o=""; }
  if [ -n "$known" ] || [ "$copy" != 404 ]; then
    say "static role db/static-roles/$n is absent and its login is in use (copy: HTTP $copy): the rotator makes it"; continue
  fi
  jq -n --arg db "$CONN" --arg u "$role" '{db_name: $db, username: $u, rotation_period: "87600h"}' > "$WORK_DIR/role.json"
  o="$(bao POST "db/static-roles/$n" "$WORK_DIR/role.json")" || true
  case "$(last "$o")" in 200|204) say "static role db/static-roles/$n ($role) written" ;; *) die "writing db/static-roles/$n failed (HTTP $(last "$o")): $(body "$o")" ;; esac
done < "$WORK_DIR/static"
{{- else }}
# Across regions the rotator writes and rotates the static roles, and only in
# the region whose view of the primary the other region shares
# (openova.dbRotatorScript, SEC-291): never this Job.
[ ! -s "$WORK_DIR/static" ] || say "static roles: the rotator writes them"
{{- end }}
N="${LB}name${RB}"
while read -r n sa db mode ttl; do
  g="${db}_${mode}"
  jq -n --arg db "$CONN" --arg ttl "$ttl" \
    --arg c1 "CREATE ROLE \"$N\" WITH LOGIN PASSWORD '${LB}password${RB}' VALID UNTIL '${LB}expiration${RB}' IN ROLE \"$g\";" \
    --arg c2 "ALTER ROLE \"$N\" SET role TO '$g';" \
    --arg r1 "SELECT pg_catalog.pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE usename = '$N';" \
    --arg r2 "DROP ROLE IF EXISTS \"$N\";" \
    '{db_name: $db, default_ttl: $ttl, max_ttl: "24h", creation_statements: [$c1, $c2], revocation_statements: [$r1, $r2]}' > "$WORK_DIR/role.json"
  o="$(bao POST "db/roles/$n" "$WORK_DIR/role.json")" || true
  case "$(last "$o")" in 200|204) say "dynamic role db/roles/$n ($g, ttl $ttl) written" ;; *) die "writing db/roles/$n failed (HTTP $(last "$o")): $(body "$o")" ;; esac
done < "$WORK_DIR/dynamic"
say "done"
{{- end -}}
