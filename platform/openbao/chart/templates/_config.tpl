{{- /*
OpenBao desired configuration — bp-openbao (ADR-0015, Refs #7067).

The ONE definition of every ACL policy, auth role, auth mount and identity
object this chart puts into OpenBao. templates/config-desired.yaml renders it
as the `openbao-config-desired` ConfigMap; the openbao-config reconciler
(templates/config-reconciler.yaml, files/openbao-config-reconcile.sh) applies
it continuously. Before 1.2.72 these writes lived in the one-shot
auth-bootstrap hook, which revokes its root token — so no later chart version
could ever change them on a running Sovereign. Now a chart bump IS the change.

What the store writes itself, once, on its first start (the initialize block
of templates/seal-config.yaml): the kubernetes auth mount and its config (the
reconciler logs in through it), and the openbao-config-admin policy and role
(openbao.configAdminPolicy below; the policy is also the first op, so a later
chart version changes it). The kv mount, the mounts of `engines` (SEC-190)
and the PKI mounts of `pki` (SEC-250) are secrets-mount ops below.

Ops, applied in order (policies before the roles that name them, #5829):
  write <api-path>          POST the payload (idempotent on every path used)
  mount <sys/auth/x>        enable the auth mount unless already enabled
  secrets-mount <sys/mounts/x>  enable the secrets mount unless already enabled
The reconciler replaces AUTH_ACCESSOR_KUBERNETES in every payload by the
accessor of its login mount.
An op may carry a probe URL: when it does not answer (a peer region not yet
reachable over the mesh) the op is skipped this tick and retried next tick.
*/ -}}

{{- /* SEC-080: the legacy cluster-wide stores read sso/, catalyst/ and the
apps prefix only, never the hand-over archive: not its index and not the
parts below it (SOV-655). What the hand-over keeps below catalyst/tofu/, the
logins of the further regions among it, has no reader through them either
(SOV-728). */ -}}
{{- define "openbao.policy.external-secrets-read" -}}
path "{{ .kv }}/data/sso/*" {
  capabilities = ["read"]
}
path "{{ .kv }}/metadata/sso/*" {
  capabilities = ["read", "list"]
}
path "{{ .kv }}/data/catalyst/*" {
  capabilities = ["read"]
}
path "{{ .kv }}/metadata/catalyst/*" {
  capabilities = ["read", "list"]
}
path "{{ .kv }}/data/{{ .apps }}/*" {
  capabilities = ["read"]
}
path "{{ .kv }}/metadata/{{ .apps }}/*" {
  capabilities = ["read", "list"]
}
path "{{ .kv }}/data/catalyst/tofu-phase0-archive" {
  capabilities = ["deny"]
}
path "{{ .kv }}/metadata/catalyst/tofu-phase0-archive" {
  capabilities = ["deny"]
}
path "{{ .kv }}/data/catalyst/tofu-phase0-archive/*" {
  capabilities = ["deny"]
}
path "{{ .kv }}/metadata/catalyst/tofu-phase0-archive/*" {
  capabilities = ["deny"]
}
path "{{ .kv }}/data/catalyst/tofu/*" {
  capabilities = ["deny"]
}
path "{{ .kv }}/metadata/catalyst/tofu/*" {
  capabilities = ["deny"]
}
{{ end -}}

{{- /* #5375 newapi admin-token + ADR-0015 #7067 multi-region shared material. No delete. */ -}}
{{- define "openbao.policy.external-secrets-push" -}}
path "{{ .kv }}/data/catalyst/newapi/admin-token" {
  capabilities = ["create", "update", "read"]
}
path "{{ .kv }}/metadata/catalyst/newapi/admin-token" {
  capabilities = ["create", "update", "read"]
}
path "{{ .kv }}/data/{{ .apps }}/*" {
  capabilities = ["create", "update", "read"]
}
path "{{ .kv }}/metadata/{{ .apps }}/*" {
  capabilities = ["create", "update", "read"]
}
{{ end -}}

{{- define "openbao.policy.sso-bridge-write" -}}
path "{{ .kv }}/data/sso/*" {
  capabilities = ["create", "read", "update", "delete", "list"]
}
path "{{ .kv }}/metadata/sso/*" {
  capabilities = ["read", "list", "delete"]
}
path "{{ .kv }}/data/org/+/keycloak/sovereign-broker-secret" {
  capabilities = ["create", "read", "update"]
}
# The copy of the sign-in values of an Organization's own registration, under
# the prefix of that Organization's namespace, from where the namespace's store
# `openbao` reads it. Written only, never read back.
path "{{ .kv }}/data/{{ .apps }}/+/sso/*" {
  capabilities = ["create", "update"]
}
{{ end -}}

{{- /* G91.openbao #2655 + #3150 — the sso-configure reconciler's grant. */ -}}
{{- define "openbao.policy.sso-configure-admin" -}}
path "sys/auth" { capabilities = ["read", "list"] }
path "sys/auth/oidc" { capabilities = ["create", "update", "delete", "sudo"] }
path "sys/auth/oidc/*" { capabilities = ["create", "read", "update", "delete", "list", "sudo"] }
path "auth/oidc/*" { capabilities = ["create", "read", "update", "delete", "list"] }
path "sys/policies/acl/sso-operator-admin" { capabilities = ["create", "read", "update", "delete"] }
path "sys/policies/acl/sso-operator-read" { capabilities = ["create", "read", "update", "delete"] }
path "identity/group" { capabilities = ["create", "update"] }
path "identity/group/name/*" { capabilities = ["create", "read", "update"] }
path "identity/group-alias" { capabilities = ["create", "update"] }
path "identity/group-alias/id/*" { capabilities = ["create", "read", "update"] }
{{ end -}}

{{- /* #3376 catalyst-api handover-archive writer. */ -}}
{{- define "openbao.policy.catalyst-api-write" -}}
path "{{ .kv }}/data/catalyst/*" {
  capabilities = ["create", "read", "update", "list"]
}
path "{{ .kv }}/metadata/catalyst/*" {
  capabilities = ["read", "list"]
}
{{ end -}}

{{- /* The snapshot SAVE endpoint only: what the backup CronJob may do
(templates/backup-snapshot.yaml, SEC-180). */ -}}
{{- define "openbao.policy.openbao-snapshot" -}}
path "sys/storage/raft/snapshot" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* The restore drill's canary and nothing else (templates/restore-drill.yaml,
SEC-181). A token of token role sec-g10-drill holds only this policy. */ -}}
{{- define "openbao.policy.sec-g10-drill" -}}
path "{{ .kv }}/data/sec-g10-drill/canary" {
  capabilities = ["create", "update", "read"]
}
{{ end -}}

{{- /* ADR-0015 #7067, SEC-640 — the push token for the peers. The account
eso-reader of a namespace mints it (role eso-ns); the token names that
namespace. */ -}}
{{- define "openbao.policy.openbao-peer-token" -}}
path "identity/oidc/token/{{ .aud }}" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* SEC-640 — the name of the former region-wide push policy. No role names
it any more: openbao.policy.openbao-peer-push-from below took its place. The
reconciler deletes nothing, so the name stays in the desired state, as a
refusal that also holds for a token issued before the upgrade. */ -}}
{{- define "openbao.policy.openbao-peer-push" -}}
path "{{ .kv }}/data/{{ .apps }}/*" {
  capabilities = ["deny"]
}
path "{{ .kv }}/metadata/{{ .apps }}/*" {
  capabilities = ["deny"]
}
{{ end -}}

{{- /* ADR-0015 #7067, SEC-640 — what a push from peer region .peer may do
here: write and read back below the namespace that its token names (alias
metadata openova_namespace of mount jwt-peer-<peer>; the reconciler puts that
mount's accessor in place of AUTH_ACCESSOR_OF(...)), in the apps prefix alone.
No list, no delete. A token that names no namespace reaches nothing. */ -}}
{{- define "openbao.policy.openbao-peer-push-from" -}}
{{- $n := printf "{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-%s).metadata.openova_namespace}}" .peer -}}
path "{{ .kv }}/data/{{ .apps }}/{{ $n }}/*" {
  capabilities = ["create", "update", "read"]
}
path "{{ .kv }}/metadata/{{ .apps }}/{{ $n }}/*" {
  capabilities = ["create", "update", "read"]
}
{{ end -}}

{{- /* SEC-190 — the policies of the generic roles. NS and SA (.ns, .sa) are
the identity templates of the caller's Kubernetes service account; the
reconciler puts the accessor of its login mount in place of
AUTH_ACCESSOR_KUBERNETES. One policy serves every namespace: never one per
namespace. A pod reads its own service account's subtree and its namespace's
shared subtree of mounted/. SEC-291: with the database engine it also reads
the copy of a static role's password that the owner region of a database
writes for it into both regions' stores (platform/secrets-lib, the rotator
of openova.dbBinder with regions): <kv>/<apps>/<database namespace>/db.static/
<its namespace>/<its service account>/<database>, from any database namespace
(the segment +), for its own namespace and service account only. PRD-512: with
the PKI on (.pki) it may also have role partner-client of pki/ sign a client
certificate; that role signs only the one URI name that carries the caller's
own namespace and service account, so the grant is the same text for every
namespace. PRD-607: with the transit engine (.transit) it signs with the keys
of transitKeys named for its own namespace and service account,
transit/keys/<ns>.<sa>.<name>, and reads them: the read of an RSA key returns
its public keys only (export is transit/export/, never granted, and the key is
not exportable). No part of a key name holds a dot (transitKeys is checked), so
<ns>.<sa>.* reaches no other service account's key and neither tofu-state nor
access-recordings. Each region creates its own key under the same name, so
with peers (.peers) it may also mint the token that lets it read the public
keys of its namespace and service account in every peer region (role
transit-keys of jwt-peer-<region>): a verifier is given all of them, and a
signature of either region verifies after a failover. ACC-640: below its own
account it may replace the value of one kind of place, git-grant-*: what the
people who use the product allowed it at the Git server. It has no create and
nothing on the metadata, so it writes only where the organization-controller
made the place, for a product that declares a Git client and for a member of its
Organization, and a place the controller removed stays closed to it. The longer
path replaces the one above it, so it names read again. SEC-664: a value that a
server made for one client lies below the server's service account under
for/<namespace>/<service account of the client>/ (the key for of
openova.generatedSecrets): that client reads it, from any server's namespace,
and no other workload but the server. */ -}}
{{- define "openbao.policy.workload" -}}
path "mounted/data/{{ .ns }}/sa/{{ .sa }}/*" {
  capabilities = ["read"]
}
path "mounted/data/{{ .ns }}/sa/{{ .sa }}/git-grant-*" {
  capabilities = ["read", "update"]
}
path "mounted/data/{{ .ns }}/shared/*" {
  capabilities = ["read"]
}
path "mounted/data/+/sa/+/for/{{ .ns }}/{{ .sa }}/*" {
  capabilities = ["read"]
}
{{- if .db }}
path "db/creds/{{ .ns }}.{{ .sa }}.*" {
  capabilities = ["read"]
}
path "db/static-creds/{{ .ns }}.{{ .sa }}.*" {
  capabilities = ["read"]
}
path "{{ .kv }}/data/{{ .apps }}/+/db.static/{{ .ns }}/{{ .sa }}/*" {
  capabilities = ["read"]
}
{{- end }}
{{- if .transit }}
path "transit/sign/{{ .ns }}.{{ .sa }}.*" {
  capabilities = ["update"]
}
path "transit/keys/{{ .ns }}.{{ .sa }}.*" {
  capabilities = ["read"]
}
{{- if .peers }}
path "identity/oidc/token/openbao-peer-transit-keys" {
  capabilities = ["read"]
}
{{- end }}
{{- end }}
{{- if .pki }}
path "pki/sign/partner-client" {
  capabilities = ["update"]
}
{{- end }}
{{ end -}}

{{- /* PRD-504 — the client registrar of bp-fingate (service account
fingate-registrar in an Organization's namespace, role fingate-registrar,
with the PKI on): exactly one path, the sign path of role fingate-partner
of pki-partner/, the mount of partner certificates only; that role's names
carry the caller's own namespace, so a registrar signs for its own
Organization only. No revoke and no list on any mount: a partner certificate
is honoured only while the registrar's table holds its thumbprint in an
active row, so taking one back is the row's state. It holds no credential at
the sign-in service: it asks for a partner's client with a PartnerClient
object, which the organization controller answers. */ -}}
{{- define "openbao.policy.fingate-registrar" -}}
path "pki-partner/sign/fingate-partner" {
  capabilities = ["update"]
}
{{ end -}}

{{- /* PRD-507 — the serving certificates of bp-fingate (service account
fingate-api) and its test ledger Blueprint (service account fingate-ledger)
in an Organization's namespace, role fingate-server, with the PKI on: exactly
one path, the issue path of role fingate-server of pki-partner/, whose names
carry the caller's own namespace. A partner trusts fingate's host through the
same chain it holds its client certificate from, and fingate-api trusts its
ledger through it. */ -}}
{{- define "openbao.policy.fingate-server" -}}
path "pki-partner/issue/fingate-server" {
  capabilities = ["update"]
}
{{ end -}}

{{- /* SEC-290 — the binder Job of a database cluster (platform/secrets-lib,
openova.dbBinder), with engines.db: it writes the connection of a cluster of
its own namespace, the static and the dynamic roles of that namespace, and may
rotate a static role of that namespace at once (gate check SEC-G13 measures a
rotation through it). Every name starts with the caller's namespace and a dot,
and a connection admits only the roles it lists (allowed_roles), so a binder
reaches no other namespace's database. No rotate-root. The one credential it
reads is the copy of a static role of a database of its own namespace,
<kv>/<apps>/<its namespace>/db.static/ (SOV-664): the rotator must know which
of the two logins the pods hold, and whether the database accepts it, before
it changes the other one. SEC-291: the same identity runs the rotator of a database across
regions, which deletes the static roles of its namespace in the region that
does not own them (a static role left there would rotate again the moment
that region's database turns writable) and reads the view of each region of
which one is primary, <kv>/<apps>/<its namespace>/db.regions/, that External
Secrets writes into both stores. */ -}}
{{- define "openbao.policy.db-binder" -}}
path "db/config/{{ .ns }}.*" {
  capabilities = ["create", "update", "read"]
}
path "db/roles/{{ .ns }}.*" {
  capabilities = ["create", "update", "read"]
}
path "db/static-roles/{{ .ns }}.*" {
  capabilities = ["create", "update", "read", "delete"]
}
path "db/rotate-role/{{ .ns }}.*" {
  capabilities = ["update"]
}
path "{{ .kv }}/data/{{ .apps }}/{{ .ns }}/db.regions/*" {
  capabilities = ["read"]
}
path "{{ .kv }}/data/{{ .apps }}/{{ .ns }}/db.static/*" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* SVC-320 — the binding Jobs of bp-postgres (platform/postgres, capability
postgres v1): each writes the contract keys of a Context to the binding of a
consumer in its own namespace, and reads and deletes that binding's metadata
(the version it writes against, the removal of a Context). Never reads a
value back; no other namespace's binding. SEC-622: a binding for one service
account lies in that account's own subtree (sa/<service account>/binding-*),
which policy workload lets only that account read. The Job writes the names
binding-* there and nothing else of the subtree. */ -}}
{{- define "openbao.policy.postgres-binding" -}}
path "mounted/data/{{ .ns }}/shared/binding-*" {
  capabilities = ["create", "update"]
}
path "mounted/metadata/{{ .ns }}/shared/binding-*" {
  capabilities = ["read", "delete"]
}
path "mounted/data/{{ .ns }}/sa/+/binding-*" {
  capabilities = ["create", "update"]
}
path "mounted/metadata/{{ .ns }}/sa/+/binding-*" {
  capabilities = ["read", "delete"]
}
{{ end -}}

{{- /* INF-160 — the readers of the evidence binding of bp-machine-operations
(kit slot 64): the runner Jobs, role machine-runner, and the operations
controller, role machine-controller. Each reads that one binding path and
nothing else of mounted/. INF-410: with the SSH authority (engines.ssh),
machine-runner alone may also sign at role machine-ops of ssh/, which puts
the caller's own service account name as the certificate's only principal.
INF-920: machine-runner also lists the epochs of the remote-management password
of an older Windows machine (winrm-<namespace>.<machine>), reads one and
creates the next; never update or delete, so a written epoch is never changed.
The epochs live in the caller's own service account subtree,
<its namespace>/sa/<its service account>/, granted with the same templated
names as the workload policy above: no other runner or workload service
account reaches them, neither through this role nor through the workload
role, whose sa/ grant is the caller's own subtree too, and shared/ holds none
of them. Beyond the runner, only the policies over a whole namespace (eso-ns
for the ESO reader, secrets-birth for the secret births of that namespace)
and sovereign-admin reach that subtree; the render test C14 holds that list.
INF-460: the one-time enrolment credential of a machine lives in the subtree
of the runner account of that machine's namespace,
machine-ops/sa/mr-<namespace>/enrol-<machine>. The runner reads it through the
workload role, whose sa/ grant is the caller's own subtree, so machine-runner
gains nothing for it and no other runner reaches it. catalyst-api writes it
(producer pattern machine-ops/sa/+/enrol-*: create and update, no read of the
data), and machine-enrol-erase, of the operations controller, destroys the one
version an enrol run named once that run has ended, and reads nothing.
ADR-0079: the join secret of an enrolled machine that becomes a worker lies
beside it, at machine-ops/sa/mr-<namespace>/enrol-<machine>/j1, and the runner reads
it the same way. Policy machine-join-write, of the controller join-tokens alone,
writes it, reads its versions and destroys one; it never reads the value. */ -}}
{{- define "openbao.policy.machine-runner" -}}
path "mounted/data/machine-ops/shared/binding-evidence/*" {
  capabilities = ["read"]
}
path "mounted/data/{{ .ns }}/sa/{{ .sa }}/winrm-*" {
  capabilities = ["create", "read"]
}
path "mounted/metadata/{{ .ns }}/sa/{{ .sa }}/winrm-*" {
  capabilities = ["list"]
}
{{- if .boot.ssh }}
path "ssh/sign/machine-ops" {
  capabilities = ["update"]
}
{{- end }}
{{ end -}}
{{- define "openbao.policy.machine-evidence-read" -}}
path "mounted/data/machine-ops/shared/binding-evidence/*" {
  capabilities = ["read"]
}
{{ end -}}
{{- define "openbao.policy.machine-enrol-erase" -}}
path "mounted/destroy/machine-ops/sa/+/enrol-*" {
  capabilities = ["update"]
}
{{ end -}}
{{- define "openbao.policy.machine-join-write" -}}
path "mounted/data/machine-ops/sa/+/+/j1" {
  capabilities = ["create", "update"]
}
path "mounted/metadata/machine-ops/sa/+/+/j1" {
  capabilities = ["read"]
}
path "mounted/destroy/machine-ops/sa/+/+/j1" {
  capabilities = ["update"]
}
{{ end -}}
{{- /* INF-320 — the inventory controller of bp-machine-operations (role
machine-inventory) reads the cloud credential that the hand-over writes for
reader machine-ops/cloud-credential (handoverReaders), and nothing else: no
list, no metadata, no other path. */ -}}
{{- define "openbao.policy.machine-cloud-credential-read" -}}
path "{{ .kv }}/data/{{ .apps }}/machine-ops/cloud-credential/*" {
  capabilities = ["read"]
}
{{ end -}}
{{- /* ADR-0060 — the Jobs of the Plan etcd-snapshot-key of
bp-system-upgrade-controller (role etcd-snapshot-key) read the key pair of the
etcd snapshots, which sovereign-ops writes for reader
kube-system/etcd-snapshot-key (handoverReaders), and nothing else. */ -}}
{{- define "openbao.policy.etcd-snapshot-key" -}}
path "{{ .kv }}/data/{{ .apps }}/kube-system/etcd-snapshot-key/*" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* ACC-105 — the access plane (ADR-0033). access-session: a session pod
in any namespace may ask role access-exec-self of pki/ for an exec
certificate, whose URI name must carry the pod's own namespace;
access-session-platform: a session pod of namespace guacamole may ask role
access-exec, for any namespace; access-binder: the access controller signs
and verifies with transit key access-recordings. ACC-131, with the SSH
authority (engines.ssh): access-session may also be issued a certificate by
the SSH role of a target of its own namespace (acc.<namespace>.<target>, the
identity template), and access-binder writes and removes those roles, the ones
named acc.* and no other. ACC-132: access-binder revokes, by its accessor, the
token of a database session's pod when the session closes; the session's
database user is a lease of that token and is dropped with it. It looks the
accessor up first and revokes it only when OpenBao names it a login of the role
access-session-db, of that pod's service account and namespace. ACC-222, with
the directory account library (engines.ldap): access-session may check out an
account of a library set of its own namespace (acc.<namespace>.<target>) with
ttl 55m and no other parameter, and access-binder writes and removes the sets
of ldap/ (the mount is the access plane's own). The binder line names one path
segment, never a sub-path: a glob such as ldap/library/acc.* would also let the
binder check an account out (tests/access-ldap-live.sh holds both). The session
line also matches the set itself and its check-in: the one value of ttl keeps a
write there from changing the set. The binder's revocation by accessor checks
the account in. */ -}}
{{- define "openbao.policy.access-session" -}}
path "pki/issue/access-exec-self" {
  capabilities = ["update"]
}
{{- if .boot.ssh }}
path "ssh/issue/acc.{{ .ns }}.*" {
  capabilities = ["update"]
}
{{- end }}
{{- if .ldap }}
path "ldap/library/acc.{{ .ns }}.*" {
  capabilities = ["update"]
  allowed_parameters = {
    "ttl" = ["55m"]
  }
}
{{- end }}
{{ end -}}
{{- define "openbao.policy.access-session-platform" -}}
path "pki/issue/access-exec" {
  capabilities = ["update"]
}
{{ end -}}
{{- define "openbao.policy.access-binder" -}}
path "transit/sign/access-recordings" {
  capabilities = ["update"]
}
path "transit/verify/access-recordings" {
  capabilities = ["update"]
}
path "auth/token/revoke-accessor" {
  capabilities = ["update"]
}
path "auth/token/lookup-accessor" {
  capabilities = ["update"]
}
{{- if .boot.ssh }}
path "ssh/roles/acc.*" {
  capabilities = ["create", "update", "delete"]
}
{{- end }}
{{- if .ldap }}
path "ldap/library/+" {
  capabilities = ["create", "update", "delete"]
}
{{- end }}
{{ end -}}

{{- /* The namespace's External Secrets identity: creates values below its own
namespace of mounted/ (reads none of them back) and keeps its own namespace of
the apps prefix. A PushSecret to a kv v2 store writes custom_metadata
(managed-by: external-secrets) on the key's metadata path before the value
(External Secrets 0.16.2, pkg/provider/vault/client_push.go): create on a new
key, update on one whose metadata exists. Beyond the push, update lets it set
max_versions, cas_required and delete_version_after of its own keys, which
it can already delete. The one part of mounted/ it reads, and does not write,
is <namespace>/backup/*, the keys of the buckets that keep its databases'
backups (docs/adr/0053): the database operator takes a Secret reference only,
and no Pod's role (policy workload) reads that part. */ -}}
{{- define "openbao.policy.eso-ns" -}}
path "mounted/data/{{ .ns }}/*" {
  capabilities = ["create"]
}
path "mounted/data/{{ .ns }}/backup/*" {
  capabilities = ["read"]
}
path "mounted/metadata/{{ .ns }}/*" {
  capabilities = ["read", "delete"]
}
path "{{ .kv }}/data/{{ .apps }}/{{ .ns }}/*" {
  capabilities = ["create", "update", "read"]
}
path "{{ .kv }}/metadata/{{ .apps }}/{{ .ns }}/*" {
  capabilities = ["create", "update", "read", "list", "delete"]
}
{{ end -}}

{{- /* SEC-200 — the birth Job of a namespace (platform/secrets-lib): it
creates values below its own namespace of mounted/ and reads their metadata
(never a value). SEC-254: its seed Job does the same below its own namespace
of the apps prefix, where a seeded synced value lives; create only, so a
value the store holds is never overwritten. With peers it also mints the
identity token of role openbao-peer-birth-<its namespace>, which a peer
region accepts for that namespace only. */ -}}
{{- define "openbao.policy.secrets-birth" -}}
path "mounted/data/{{ .ns }}/*" {
  capabilities = ["create"]
}
path "mounted/metadata/{{ .ns }}/*" {
  capabilities = ["read"]
}
path "{{ .kv }}/data/{{ .apps }}/{{ .ns }}/*" {
  capabilities = ["create"]
}
path "{{ .kv }}/metadata/{{ .apps }}/{{ .ns }}/*" {
  capabilities = ["read"]
}
{{- if .peers }}
path "identity/oidc/token/openbao-peer-birth-{{ .ns }}" {
  capabilities = ["read"]
}
{{- end }}
{{ end -}}

{{- /* SEC-200 — what the birth Job of a PEER region may do here, one policy
per namespace of peerTrust.birthNamespaces: create below that namespace of
mounted/ and (SEC-254, a seeded synced value) of the apps prefix, and
(SEC-225) at each reader path that birthReaders lists for that namespace,
nothing else (no read, no update, no list). */ -}}
{{- define "openbao.policy.secrets-birth-peer" -}}
path "mounted/data/{{ .birthNs }}/*" {
  capabilities = ["create"]
}
path "{{ .kv }}/data/{{ .apps }}/{{ .birthNs }}/*" {
  capabilities = ["create"]
}
{{ range .readers -}}
path "{{ $.kv }}/data/{{ $.apps }}/{{ . }}/*" {
  capabilities = ["create"]
}
{{ end -}}
{{ end -}}

{{- /* SEC-225 — the write-through of a namespace's seed Job (ADR-0018 S20,
the pattern of SEC-192 for the birth identity): create, and nothing else, at
each reader path <reader namespace>/<Secret name> that birthReaders lists for
it, below the apps prefix. The reader reads its own prefix (eso-ns); the Job
reads nothing there. */ -}}
{{- define "openbao.policy.secrets-birth-readers" -}}
{{- range .readers -}}
path "{{ $.kv }}/data/{{ $.apps }}/{{ . }}/*" {
  capabilities = ["create"]
}
{{ end -}}
{{- end -}}

{{- /* SEC-259 — the seed Job of an Organization's namespace, with peers: it
mints the identity token that names its own namespace, which role org-birth
of every peer accepts. */ -}}
{{- define "openbao.policy.org-birth" -}}
path "identity/oidc/token/openbao-peer-org-birth" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* SEC-259 — what the seed Job of an Organization's namespace in peer
region .peer may do here: create below the namespace that its token names
(alias metadata openova_namespace of mount jwt-peer-<peer>; the reconciler
puts that mount's accessor in place of AUTH_ACCESSOR_OF(...)), in mounted/
and in the apps prefix, and nothing else (no read, no update, no list). */ -}}
{{- define "openbao.policy.org-birth-peer" -}}
{{- $n := printf "{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-%s).metadata.openova_namespace}}" .peer -}}
path "mounted/data/{{ $n }}/*" {
  capabilities = ["create"]
}
path "{{ .kv }}/data/{{ .apps }}/{{ $n }}/*" {
  capabilities = ["create"]
}
{{ end -}}

{{- /* PRD-607 — what a workload of peer region .peer may do here: read the
public keys of the transit keys of the namespace and service account that its
token names (alias metadata openova_namespace and openova_service_account of
mount jwt-peer-<peer>), and nothing else: no signing, no other key. */ -}}
{{- define "openbao.policy.transit-keys-peer" -}}
{{- $a := printf "{{identity.entity.aliases.AUTH_ACCESSOR_OF(jwt-peer-%s).metadata" .peer -}}
path "transit/keys/{{ $a }}.openova_namespace}}.{{ $a }}.openova_service_account}}.*" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* SEC-259 — the label that marks an Organization's namespaces and the
values it takes (values.yaml organizationNamespaces), checked. `locked` is that
label, openova.io/organization-kind (bp-sso-bridge grants by it) and
lockedLabels: the keys that only labelWriters may set. The values can add a
key; they cannot unlock one of the first two. */ -}}
{{- define "openbao.organizationNamespaces" -}}
{{- $o := .Values.organizationNamespaces | default dict -}}
{{- $label := toString ($o.label | default "") -}}
{{- $keyRe := `^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$` -}}
{{- if not (regexMatch $keyRe $label) }}{{ fail (printf "organizationNamespaces.label: %q is not a label key" $label) }}{{ end -}}
{{- $l := $o.lockedLabels | default list -}}
{{- if not (kindIs "slice" $l) }}{{ fail "organizationNamespaces.lockedLabels: a list of label keys" }}{{ end -}}
{{- range $l }}{{ if not (regexMatch $keyRe (toString .)) }}{{ fail (printf "organizationNamespaces.lockedLabels: %q is not a label key" (toString .)) }}{{ end }}{{ end -}}
{{- $tiers := $o.tiers | default list -}}
{{- if or (not (kindIs "slice" $tiers)) (eq (len $tiers) 0) }}{{ fail "organizationNamespaces.tiers: a list of at least one value" }}{{ end -}}
{{- range $tiers }}{{ if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (toString .)) }}{{ fail (printf "organizationNamespaces.tiers: %q is not a value a role name can carry" (toString .)) }}{{ end }}{{ end -}}
{{- $w := $o.labelWriters | default list -}}
{{- if or (not (kindIs "slice" $w)) (eq (len $w) 0) }}{{ fail "organizationNamespaces.labelWriters: a list of at least one identity" }}{{ end -}}
{{- range $w }}{{ if not (regexMatch "^[a-zA-Z0-9:._@-]+$" (toString .)) }}{{ fail (printf "organizationNamespaces.labelWriters: %q is not a user name" (toString .)) }}{{ end }}{{ end -}}
{{- dict "label" $label "locked" (uniq (concat (list $label "openova.io/organization-kind") $l)) "tiers" (uniq $tiers) "writers" $w | toJson -}}
{{- end -}}

{{- /* The state key: what a minted token, or a Job that logs in itself, may do. */ -}}
{{- define "openbao.policy.tofu-state" -}}
path "transit/datakey/plaintext/{{ .key }}" {
  capabilities = ["update"]
}
path "transit/decrypt/{{ .key }}" {
  capabilities = ["update"]
}
{{ end -}}

{{- /* The one offline backup of the state key (docs/RUNBOOKS.md §2.17). */ -}}
{{- define "openbao.policy.tofu-state-backup" -}}
path "transit/backup/{{ .key }}" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* External Secrets in crossplane-system mints the state token. */ -}}
{{- define "openbao.policy.tofu-state-mint" -}}
path "auth/token/create/tofu-state" {
  capabilities = ["update"]
}
{{ end -}}

{{- /* SEC-196 — the hand-over Job of the Sovereign-lifecycle area (service
account sovereign-ops, role sovereign-ops): writes and reads the hand-over
inputs below catalyst/tofu/ and the cloud credentials below catalyst/cloud/ of
the legacy prefix, reads the hand-over archive and deletes it (its metadata,
so every version): the index, and the parts below it, which it may list to find
those of an earlier hand-over (SOV-655). OpenBao judges a list of the folder
by the rule of the same name without the slash, so the index's own rule holds
that right (SOV-661). It deletes the metadata, so every
version, of the four entries below catalyst/cloud/ that hold an ended cloud key
or a copy of the one in use (ADR-0060, step 11): an entry that is only written
over stays readable as an older version. No other list, no other value. Not the human group sovereign-ops
of sso-configure, which maps to policy sovereign-admin. SEC-197: the hand-over
inputs that External Secrets reads into Secret
catalyst-infra/sovereign-base-secret-inputs, below that one name of the
namespace's apps prefix and no other
(clusters/_template/infrastructure/base/sovereign-base-secret-inputs.yaml).
SEC-229: each reader path of handoverReaders, and with peers the identity
token openbao-peer-sovereign-ops, which the peers accept for the same paths. */ -}}
{{- define "openbao.policy.sovereign-ops" -}}
path "{{ .kv }}/data/catalyst/tofu/*" {
  capabilities = ["create", "update", "read"]
}
path "{{ .kv }}/data/catalyst/cloud/*" {
  capabilities = ["create", "update", "read"]
}
{{ range list "sovereign-previous" "sovereign-minted" "sovereign-next" "bootstrap" -}}
path "{{ $.kv }}/metadata/catalyst/cloud/+/{{ . }}" {
  capabilities = ["delete"]
}
{{ end -}}
path "{{ .kv }}/data/{{ .apps }}/catalyst-infra/sovereign-base-secret-inputs/*" {
  capabilities = ["create", "update", "read"]
}
{{ include "openbao.policy.handover-readers" . -}}
{{- if and .peers .handoverReaders -}}
path "identity/oidc/token/openbao-peer-sovereign-ops" {
  capabilities = ["read"]
}
{{ end -}}
path "{{ .kv }}/data/catalyst/tofu-phase0-archive" {
  capabilities = ["read"]
}
path "{{ .kv }}/metadata/catalyst/tofu-phase0-archive" {
  capabilities = ["read", "list", "delete"]
}
path "{{ .kv }}/data/catalyst/tofu-phase0-archive/*" {
  capabilities = ["read"]
}
path "{{ .kv }}/metadata/catalyst/tofu-phase0-archive/*" {
  capabilities = ["read", "list", "delete"]
}
{{ end -}}

{{- /* SOV-693 — the watch of the clouds (CronJob cloud-watch): read alone, of the
variables of each cloud's units, of the key in use of each cloud (not the
previous, minted or next one beside it) and of the first cloud's secret inputs. */ -}}
{{- define "openbao.policy.cloud-watch" -}}
path "{{ .kv }}/data/catalyst/tofu/sovereign-base-*" {
  capabilities = ["read"]
}
path "{{ .kv }}/data/catalyst/cloud/+/sovereign" {
  capabilities = ["read"]
}
path "{{ .kv }}/data/{{ .apps }}/catalyst-infra/sovereign-base-secret-inputs/*" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* SEC-229 — the hand-over's cloud values: create, update and read at each
reader path <reader namespace>/<value name> of handoverReaders, below the apps
prefix (the form of SEC-197), nothing on metadata. The reader reads its own
prefix (eso-ns). */ -}}
{{- define "openbao.policy.handover-readers" -}}
{{- range .handoverReaders -}}
path "{{ $.kv }}/data/{{ $.apps }}/{{ . }}/*" {
  capabilities = ["create", "update", "read"]
}
{{ end -}}
{{- end -}}

{{- /* SEC-229 — what sovereign-ops of a PEER region may do here: the same
blocks, nothing else. */ -}}
{{- define "openbao.policy.sovereign-ops-peer" -}}
{{ include "openbao.policy.handover-readers" . }}
{{- end -}}

{{- /* The human administrators (groups sovereign-admins and sovereign-ops,
templates/sso-configure-deployment.yaml): read-mostly, no value of any
mount, no seal, no policy write. Break-glass is cluster administration. */ -}}
{{- define "openbao.policy.sovereign-admin" -}}
path "{{ .kv }}/metadata/*" {
  capabilities = ["read", "list"]
}
path "mounted/metadata/*" {
  capabilities = ["read", "list"]
}
path "sys/mounts" {
  capabilities = ["read"]
}
path "sys/auth" {
  capabilities = ["read"]
}
path "sys/policies/acl/*" {
  capabilities = ["read", "list"]
}
path "sys/leases/lookup/*" {
  capabilities = ["read", "list", "sudo"]
}
path "sys/leases/revoke/*" {
  capabilities = ["update"]
}
{{ end -}}

{{- /* SEC-192 — a producer identity (ADR-0018 S20), one per entry of the value
`producers`: create and update on each listed pattern below mounted/data/,
read and delete on its metadata, never a read of a value. INF-460: update on
mounted/destroy/ of the same pattern destroys one version of a value the
producer wrote; it adds no reach, since the delete on the metadata already
removes every version. */ -}}
{{- define "openbao.policy.producer" -}}
{{- range .paths -}}
path "mounted/data/{{ . }}" {
  capabilities = ["create", "update"]
}
path "mounted/metadata/{{ . }}" {
  capabilities = ["read", "delete"]
}
path "mounted/destroy/{{ . }}" {
  capabilities = ["update"]
}
{{ end -}}
{{- end -}}

{{- /* SEC-192 — the named exception of ADR-0018 S20: the simulation back end
(service account axon of namespace axon) writes back and reads its own model
credential, and nothing else. */ -}}
{{- define "openbao.policy.axon-credential" -}}
path "mounted/data/axon/sa/axon/model-credential/*" {
  capabilities = ["create", "update", "read"]
}
path "mounted/metadata/axon/sa/axon/model-credential/*" {
  capabilities = ["read"]
}
{{ end -}}

{{- /* SEC-250 — what cert-manager may do as role cert-manager-pki: sign at the
two roles of this region's pki/, the ClusterIssuers openbao-internal and
sovereign-mesh-ca of bp-cert-manager-issuers. */ -}}
{{- define "openbao.policy.pki-sign-internal" -}}
path "pki/sign/internal-server" {
  capabilities = ["create", "update"]
}
path "pki/sign/mesh" {
  capabilities = ["create", "update"]
}
{{ end -}}

{{- /* SEC-250 — the PKI bootstrap Job (templates/pki-bootstrap-job.yaml), primary
region only: exactly the six paths it writes. It makes the root inside
pki-root/ and this region's key and signing request inside pki/, has the root
sign that request and sets the signed certificate in pki/; PRD-504: the same
for the partner intermediate in pki-partner/. No glob, so neither
generate/exported (which returns the private key) nor cross-sign is granted.
The Job also lists issuers/ of both mounts; the PKI engine serves that list
without a token check (OpenBao 2.7.2 builtin/logical/pki/backend.go, the
Unauthenticated paths), so it needs no grant here. SEC-310: with engines.ssh,
in every region, also ssh/config/ca, which it reads to learn whether this
region's SSH authority exists and writes once to make it. SEC-252: in a
secondary region whose primary is a peer (bootstrap remote), the key and
signing request and the signed certificate of pki/ and pki-partner/ (the
first issuer set in an empty mount is its default, as in the primary region),
and the read that mints
this region's identity token for audience openbao-pki, which the primary
region's mount jwt-pki-<this region> takes. Nothing of pki-root/: the root
signs in the primary region, under that region's own grant. */ -}}
{{- define "openbao.policy.pki-bootstrap" -}}
{{- if .boot.pki -}}
{{- range list "pki-root/root/generate/internal" "pki-root/root/sign-intermediate" "pki/intermediate/generate/internal" "pki/intermediate/set-signed" "pki-partner/intermediate/generate/internal" "pki-partner/intermediate/set-signed" -}}
path "{{ . }}" {
  capabilities = ["create", "update"]
}
{{ end -}}
{{- end -}}
{{- if .boot.remote -}}
{{- range list "pki/intermediate/generate/internal" "pki/intermediate/set-signed" "pki-partner/intermediate/generate/internal" "pki-partner/intermediate/set-signed" -}}
path "{{ . }}" {
  capabilities = ["create", "update"]
}
{{ end -}}
path "identity/oidc/token/openbao-pki" {
  capabilities = ["read"]
}
{{ end -}}
{{- if or .boot.pki .boot.remote -}}
path "pki/issuers/import/cert" {
  capabilities = ["create", "update"]
}
path "pki/issuer/+" {
  capabilities = ["read", "update"]
}
{{ end -}}
{{- if .boot.ssh -}}
path "ssh/config/ca" {
  capabilities = ["create", "update", "read"]
}
{{ end -}}
{{- end -}}

{{- /* SEC-252 — the grant of a login on jwt-pki-<peer> in the primary region:
the root signs a signing request whose name is one of that peer's two
intermediates ("<domain> <peer> intermediate" and "<domain> <peer> partner
intermediate"), for exactly the intermediate lifetime. Any other parameter is
refused (allowed_parameters), so neither another name, nor a longer life, nor
the signing request's own values (use_csr_values), nor name constraints or
alternative names can be asked for. */ -}}
{{- define "openbao.policy.pki-sign-intermediate" -}}
path "pki-root/root/sign-intermediate" {
  capabilities = ["update"]
  allowed_parameters = {
    "csr" = []
    "common_name" = [{{ printf "%s %s intermediate" .domain .peer | quote }}, {{ printf "%s %s partner intermediate" .domain .peer | quote }}]
    "ttl" = [{{ .ttl | quote }}]
  }
}
{{ end -}}

{{- /* SEC-250 — the PKI of this region, from the value `pki`, as JSON:
enabled (pki.enabled and kubernetesAuth.enabled), primary (pki.regionRole is
primary: this region holds the root in pki-root/ and signs its own
intermediate), and the lifetimes of the root and the intermediate, which are
also the largest lifetimes of their mounts. With pki.enabled, a regionRole that
is neither primary nor secondary fails the render, the empty one included: an
unset role never becomes primary, so a secondary region never makes a root of
its own. */ -}}
{{- define "openbao.pki" -}}
{{- $p := .Values.pki | default dict -}}
{{- $role := $p.regionRole | default "" | toString -}}
{{- if and $p.enabled (not (has $role (list "primary" "secondary"))) }}{{ fail (printf "pki.regionRole: %q is neither primary nor secondary" $role) }}{{ end -}}
{{- $on := false -}}
{{- if and $p.enabled (.Values.kubernetesAuth | default dict).enabled }}{{ $on = true }}{{ end -}}
{{- dict "enabled" $on "primary" (eq $role "primary") "rootTTL" "87600h" "intermediateTTL" "8760h" | toJson -}}
{{- end -}}

{{- /* SEC-310 — what Job openbao-pki-bootstrap does in this region, as JSON: pki
(the root and the intermediate: the PKI on, primary region) and ssh (this
region's SSH authority: engines.ssh and kubernetesAuth.enabled, every region).
SEC-252: remote (the PKI on, secondary region, and pki.primaryRegion is one of
this region's peers): the Job makes this region's intermediates and has the
primary region's root sign them over bao-<primary>.<pki.domain>; primary is
that region's id. A secondary region whose primary is not a known peer, or
with no pki.domain to address it by, signs nothing. The Job, its role and its
policy pki-bootstrap render when any of the three is true. */ -}}
{{- define "openbao.bootstrap" -}}
{{- $pki := include "openbao.pki" . | fromJson -}}
{{- $pt := include "openbao.peerTrust" . | fromJson -}}
{{- $prim := (.Values.pki | default dict).primaryRegion | default "" | toString | trim -}}
{{- $dom := (.Values.pki | default dict).domain | default "" | toString | trim -}}
{{- $p := false -}}
{{- if and $pki.enabled $pki.primary }}{{ $p = true }}{{ end -}}
{{- $r := false -}}
{{- if and $pki.enabled (not $pki.primary) (has $prim $pt.peers) (ne $dom "") }}{{ $r = true }}{{ end -}}
{{- $s := false -}}
{{- if and (hasKey (.Values.engines | default dict) "ssh") (.Values.kubernetesAuth | default dict).enabled }}{{ $s = true }}{{ end -}}
{{- dict "pki" $p "remote" $r "primary" $prim "ssh" $s "render" (or $p $r $s) | toJson -}}
{{- end -}}

{{- /*
openbao.configAdminPolicy — the reconciler's own grant, written by the
self-initialisation (the only privileged writer). Configuration surfaces
only: policies, auth mounts + their roles/config, identity OIDC. No secret
data, no sys/raw, no seal, no token creation, no delete. It may rewrite its
own policy (the first op of the desired state) but not its own role (the
exact-path read-only entry wins over the wildcard), and it may enable only the
kv mount and the mounts of `engines` (SEC-190) and, with `pki` (SEC-250), pki/
and in the primary region pki-root/; it writes the roles of pki/, never a key,
an issuer or a certificate (the PKI bootstrap Job does that with its own role).
With engines.ssh (SEC-310) it writes the roles of ssh/, never its authority
(the same Job makes it). It creates and configures
transit keys and writes token roles (the state key and token role tofu-state,
SEC-190), but cannot use a key or back one up, and it creates a token only
through token role sec-g10-drill, for the restore drill (SEC-181). It CAN write
any policy and bind any role, so it is a privileged
writer by composition — that is what a declarative config owner is; the
narrowing keeps it off data and seal, and its only input is this chart.
*/ -}}
{{- define "openbao.configAdminPolicy" -}}
{{- $kv := (.Values.kubernetesAuth | default dict).kvMountPath | default "secret" -}}
path "sys/policies/acl/*" { capabilities = ["create", "read", "update", "list"] }
path "sys/policy/*" { capabilities = ["create", "read", "update", "list"] }
path "sys/auth" { capabilities = ["read"] }
path "sys/auth/*" { capabilities = ["create", "read", "update", "sudo"] }
path "sys/mounts" { capabilities = ["read"] }
path "sys/mounts/{{ $kv }}" { capabilities = ["create", "update"] }
{{- range $name, $_ := (.Values.engines | default dict) }}
path "sys/mounts/{{ $name }}" { capabilities = ["create", "update"] }
{{- end }}
{{- $pki := include "openbao.pki" . | fromJson }}
{{- if $pki.enabled }}
path "sys/mounts/pki" { capabilities = ["create", "update"] }
path "sys/mounts/pki-partner" { capabilities = ["create", "update"] }
{{- if $pki.primary }}
path "sys/mounts/pki-root" { capabilities = ["create", "update"] }
{{- end }}
path "pki/roles/*" { capabilities = ["create", "update", "read"] }
path "pki-partner/roles/*" { capabilities = ["create", "update", "read"] }
{{- end }}
{{- if (include "openbao.bootstrap" . | fromJson).ssh }}
path "ssh/roles/*" { capabilities = ["create", "update", "read"] }
{{- end }}
path "transit/keys/*" { capabilities = ["create", "update", "read"] }
path "transit/keys/+/config" { capabilities = ["create", "update"] }
path "auth/token/roles/*" { capabilities = ["create", "update", "read"] }
{{- if (.Values.restoreDrill | default dict).enabled }}
path "auth/token/create/sec-g10-drill" { capabilities = ["update"] }
{{- end }}
path "auth/+/role/*" { capabilities = ["create", "read", "update", "list"] }
path "auth/+/role/openbao-config-admin" { capabilities = ["read"] }
path "auth/+/config" { capabilities = ["create", "read", "update"] }
path "identity/oidc/*" { capabilities = ["create", "read", "update", "list"] }
{{ end -}}

{{- /* The k8s-auth mount the in-namespace reconcilers log in through. */ -}}
{{- define "openbao.configLoginMount" -}}
{{- $kAuth := .Values.kubernetesAuth | default dict -}}
{{- $kAuth.mountPath | default "kubernetes" -}}
{{- end -}}

{{- /*
openbao.configOps — the ordered desired state as JSON
[{kind, path, probe, payload}].
*/ -}}
{{- define "openbao.configOps" -}}
{{- $kAuth := .Values.kubernetesAuth | default dict -}}
{{- $mount := $kAuth.mountPath | default "kubernetes" -}}
{{- $kv := $kAuth.kvMountPath | default "secret" -}}
{{- $ttl := $kAuth.tokenTTL | default "1h" -}}
{{- $maxTTL := $kAuth.tokenMaxTTL | default "24h" -}}
{{- $esoRole := $kAuth.role | default "external-secrets" -}}
{{- $esoSA := $kAuth.serviceAccountName | default "external-secrets" -}}
{{- $esoNs := $kAuth.serviceAccountNamespace | default "external-secrets-system" -}}
{{- $capi := $kAuth.catalystApi | default dict -}}
{{- $cfg := .Values.peerTrust | default dict -}}
{{- $aud := $cfg.audience | default "openbao-peer-push" -}}
{{- $apps := $cfg.kvPathPrefix | default "openova/apps" | trimSuffix "/" -}}
{{- $pt := include "openbao.peerTrust" . | fromJson -}}
{{- $engines := .Values.engines | default dict -}}
{{- $pki := include "openbao.pki" . | fromJson -}}
{{- $boot := include "openbao.bootstrap" . | fromJson -}}
{{- $sk := .Values.stateKey | default dict -}}
{{- $key := $sk.name | default "tofu-state" -}}
{{- /* Helm string literals: Helm never reads them as actions (SEC-190). */ -}}
{{- $idNs := "{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}" -}}
{{- $idSa := "{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_name}}" -}}
{{- $db := hasKey $engines "db" -}}
{{- $ldap := hasKey $engines "ldap" -}}
{{- $transit := hasKey $engines "transit" -}}
{{- $ctx := dict "kv" $kv "apps" $apps "aud" $aud "ns" $idNs "sa" $idSa "key" $key "peers" $pt.peers "boot" $boot "db" $db "ldap" $ldap "pki" $pki.enabled "transit" $transit -}}
{{- /* SEC-200: the namespaces whose birth Job writes shared values into the
peers; each gets one role on every jwt-peer-<peer> mount. */ -}}
{{- $birthNs := list -}}
{{- range ($cfg.birthNamespaces | default list) -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (toString .)) }}{{ fail (printf "peerTrust.birthNamespaces: %q is not a namespace name" (toString .)) }}{{ end -}}
{{- $birthNs = append $birthNs (toString .) -}}
{{- end -}}
{{- $birthNs = $birthNs | uniq | sortAlpha -}}
{{- /* SEC-225: birthReaders, the readers in another namespace of the values a
namespace's seed Job writes through (secrets-lib `readers`): a list of
{namespace: <the producing namespace>, readers: [<reader namespace>/<Secret
name>, ...]}. Each entry renders policy secrets-birth-readers-<ns> and role
secrets-birth-readers-<ns> (the birth service accounts of <ns>, below; policies
secrets-birth and that one), and its reader paths in the peer policy
secrets-birth-peer-<ns>. A reader path has one writer. */ -}}
{{- $readerOf := dict -}}
{{- $writerOf := dict -}}
{{- $br := .Values.birthReaders | default list -}}
{{- if not (kindIs "slice" $br) }}{{ fail "birthReaders must be a list of namespace and readers" }}{{ end -}}
{{- range $br -}}
{{- $bn := toString (. | default dict).namespace -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $bn) }}{{ fail (printf "birthReaders: %q is not a namespace name" $bn) }}{{ end -}}
{{- if hasKey $readerOf $bn }}{{ fail (printf "birthReaders: %q is listed twice" $bn) }}{{ end -}}
{{- $rl := .readers | default list -}}
{{- if or (not (kindIs "slice" $rl)) (eq (len $rl) 0) }}{{ fail (printf "birthReaders: %q has no readers" $bn) }}{{ end -}}
{{- range $rl -}}
{{- $rp := toString . -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9-]+$" $rp) }}{{ fail (printf "birthReaders: %q: reader %q is not <namespace>/<Secret name>" $bn $rp) }}{{ end -}}
{{- if eq (first (splitList "/" $rp)) $bn }}{{ fail (printf "birthReaders: %q: reader %q is in its own namespace, which its seed Job writes as role secrets-birth" $bn $rp) }}{{ end -}}
{{- if hasKey $writerOf $rp }}{{ fail (printf "birthReaders: reader %q is written by %q and %q: a reader path has one writer" $rp (index $writerOf $rp) $bn) }}{{ end -}}
{{- $_ := set $writerOf $rp $bn -}}
{{- end -}}
{{- $_ := set $readerOf $bn (sortAlpha $rl) -}}
{{- end -}}
{{- /* SEC-229: handoverReaders, the reader paths <reader namespace>/<value
name> the hand-over identity sovereign-ops writes below the apps prefix: one
block each in policy sovereign-ops and, with peers, in sovereign-ops-peer. */ -}}
{{- $hr := list -}}
{{- $hrIn := .Values.handoverReaders | default list -}}
{{- if not (kindIs "slice" $hrIn) }}{{ fail "handoverReaders must be a list of <reader namespace>/<value name>" }}{{ end -}}
{{- range $hrIn -}}
{{- $rp := toString . -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9-]+$" $rp) }}{{ fail (printf "handoverReaders: %q is not <reader namespace>/<value name>" $rp) }}{{ end -}}
{{- if has $rp $hr }}{{ fail (printf "handoverReaders: %q is listed twice: a reader path has one block" $rp) }}{{ end -}}
{{- $hr = append $hr $rp -}}
{{- end -}}
{{- $_ := set $ctx "handoverReaders" $hr -}}
{{- /* PRD-512: transitKeys, the signing keys of a product's process,
<namespace>/<service account>/<key name> each; the key is
transit/keys/<namespace>.<service account>.<key name>. The reconciler writes
them, so the process never holds a right to create one. A name that is listed
twice, or that would land on the state key or on its config (the payload of an
op is stored under its path with every slash turned into a dot), fails the
render, and so does a list without engines.transit, where no key could be
written. Any value that is not a list fails too, an empty map, an empty string,
false or 0 included (no default hides it); null or no key means no key. */ -}}
{{- $tk := list -}}
{{- $tkIn := list -}}
{{- if not (kindIs "invalid" .Values.transitKeys) }}{{ $tkIn = .Values.transitKeys }}{{ end -}}
{{- if not (kindIs "slice" $tkIn) }}{{ fail "transitKeys must be a list of <namespace>/<service account>/<key name>" }}{{ end -}}
{{- range $tkIn -}}
{{- $e := toString . -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $e) }}{{ fail (printf "transitKeys: %q is not <namespace>/<service account>/<key name>" $e) }}{{ end -}}
{{- $tn := join "." (splitList "/" $e) -}}
{{- if has $tn $tk }}{{ fail (printf "transitKeys: %q is listed twice" $e) }}{{ end -}}
{{- if has $tn (list $key (printf "%s.config" $key)) }}{{ fail (printf "transitKeys: %q names transit/keys/%s, which the chart writes as the state key or its config" $e $tn) }}{{ end -}}
{{- $tk = append $tk $tn -}}
{{- end -}}
{{- if and $tk (not (hasKey $engines "transit")) }}{{ fail "transitKeys needs engines.transit: without the transit/ mount no key is written" }}{{ end -}}
{{- $ns := .Release.Namespace -}}
{{- /* SEC-192: the producer identities of the value `producers`, each pattern
in the path grammar that values.yaml states; anything else fails the render. */ -}}
{{- $dns := `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` -}}
{{- $grammar := `^(\+|[a-z0-9]([-a-z0-9]*[a-z0-9])?)/(sa/(\+|[a-z0-9]([-a-z0-9]*[a-z0-9])?)|shared|backup)/[a-z0-9-]+(\*|/\*|/e[1-9][0-9]*)$` -}}
{{- $producers := list -}}
{{- /* SVC-638: a product's Git client, off by default: no pattern, no peer
role and no identity role of it is rendered. */ -}}
{{- $gitClients := .Values.gitClients.enabled -}}
{{- $gitClientPath := "+/sa/+/git-client-*" -}}
{{- /* ACC-640: beside it the empty place in which the product keeps what one
person allowed it. */ -}}
{{- $gitGrantPath := "+/sa/+/git-grant-*" -}}
{{- $seen := dict -}}
{{- range .Values.producers -}}
{{- $n := toString .name -}}
{{- if not (regexMatch "^[a-z0-9-]+$" $n) }}{{ fail (printf "producers: name %q is not [a-z0-9-]+" $n) }}{{ end -}}
{{- if hasKey $seen $n }}{{ fail (printf "producers: %q is listed twice" $n) }}{{ end -}}
{{- $_ := set $seen $n true -}}
{{- if not (and (regexMatch $dns (toString .serviceAccount)) (regexMatch $dns (toString .namespace))) }}{{ fail (printf "producers: %q needs a serviceAccount and a namespace" $n) }}{{ end -}}
{{- if not .paths }}{{ fail (printf "producers: %q has no paths" $n) }}{{ end -}}
{{- range .paths -}}
{{- if not (regexMatch $grammar (toString .)) }}{{ fail (printf "producers: %q: pattern %q is not in the path grammar of mounted/" $n (toString .)) }}{{ end -}}
{{- end -}}
{{- $paths := .paths -}}
{{- if and $gitClients (eq $n "organization-controller") }}{{ $paths = concat $paths (list $gitClientPath $gitGrantPath) }}{{ end -}}
{{- $producers = append $producers (dict "name" $n "sa" (toString .serviceAccount) "ns" (toString .namespace) "paths" $paths) -}}
{{- end -}}

{{- /* ADR-0069: with peers, the organization-controller also writes the
registrar of each Organization's realm into their stores. */ -}}
{{- $registrar := and $pt.peers (hasKey $seen "organization-controller") -}}
{{- $policies := list "external-secrets-read" "external-secrets-push" "sso-bridge-write" "sso-configure-admin" -}}
{{- if $capi.enabled }}{{ $policies = append $policies "catalyst-api-write" }}{{ end -}}
{{- if $pt.peers }}{{ $policies = concat $policies (list "openbao-peer-token" $aud) }}{{ end -}}
{{- $policies = concat $policies (list "workload" "eso-ns" "tofu-state" "tofu-state-backup" "tofu-state-mint" "sovereign-ops" "cloud-watch" "sovereign-admin" "secrets-birth" "machine-runner" "machine-evidence-read" "machine-enrol-erase" "machine-join-write" "machine-cloud-credential-read" "etcd-snapshot-key" "access-session" "access-session-platform" "access-binder" "postgres-binding") -}}
{{- $on := include "openbao.organizationNamespaces" . | fromJson -}}
{{- if $pt.peers }}{{ $policies = append $policies "org-birth" }}{{ end -}}
{{- $bk := .Values.backup | default dict -}}
{{- if $bk.enabled }}{{ $policies = append $policies "openbao-snapshot" }}{{ end -}}
{{- $drill := (.Values.restoreDrill | default dict).enabled -}}
{{- if $drill }}{{ $policies = append $policies "sec-g10-drill" }}{{ end -}}
{{- if $pki.enabled }}{{ $policies = append $policies "pki-sign-internal" }}{{ end -}}
{{- if $pki.enabled }}{{ $policies = append $policies "fingate-registrar" }}{{ end -}}
{{- if $pki.enabled }}{{ $policies = append $policies "fingate-server" }}{{ end -}}
{{- if $boot.render }}{{ $policies = append $policies "pki-bootstrap" }}{{ end -}}
{{- if $db }}{{ $policies = append $policies "db-binder" }}{{ end -}}

{{- /* role: name, sa (one name or a list), ns (one or a list), policies, ttl,
maxTTL, aud (the audience a service-account token must carry; none = any). */ -}}
{{- $roles := list
  (dict "name" $esoRole "sa" $esoSA "ns" $esoNs "policies" (list "external-secrets-read" "external-secrets-push") "ttl" $ttl "max" $maxTTL)
  (dict "name" "sso-bridge" "sa" "sso-bridge-reconciler" "ns" "sso-bridge" "policies" (list "sso-bridge-write") "ttl" $ttl "max" $maxTTL)
  (dict "name" "sso-configure" "sa" "openbao-sso-configure" "ns" $ns "policies" (list "sso-configure-admin") "ttl" $ttl "max" $maxTTL "aud" "openbao") -}}
{{- if $capi.enabled -}}
{{- $roles = append $roles (dict "name" ($capi.role | default "catalyst-api") "sa" ($capi.serviceAccountName | default "catalyst-api-cutover-driver") "ns" ($capi.serviceAccountNamespace | default "catalyst-system") "policies" (list "catalyst-api-write") "ttl" $ttl "max" $maxTTL) -}}
{{- end -}}
{{- /* SEC-640: with peers, the account that reads a namespace's values also
mints the token that names this namespace in the peers. */ -}}
{{- $esoNsPolicies := list "eso-ns" -}}
{{- if $pt.peers }}{{ $esoNsPolicies = append $esoNsPolicies "openbao-peer-token" }}{{ end -}}
{{- /* SEC-190 generic roles. workload: any pod, with a token for audience openbao. */ -}}
{{- $roles = concat $roles (list
  (dict "name" "workload" "sa" "*" "ns" "*" "policies" (list "workload") "ttl" "15m" "max" "1h" "aud" "openbao")
  (dict "name" "eso-ns" "sa" "eso-reader" "ns" "*" "policies" $esoNsPolicies "ttl" "15m" "max" "1h")
  (dict "name" "tofu-state-mint" "sa" "eso-reader" "ns" "crossplane-system" "policies" (list "eso-ns" "tofu-state-mint") "ttl" "15m" "max" "1h")) -}}
{{- /* PRD-504: the client registrar of bp-fingate in an Organization's
namespace, with the PKI on: policy workload for its mounted files, policy
fingate-registrar to sign a partner's certificate. */ -}}
{{- if $pki.enabled }}{{ $roles = append $roles (dict "name" "fingate-registrar" "sa" "fingate-registrar" "ns" "*" "policies" (list "workload" "fingate-registrar") "ttl" "15m" "max" "1h" "aud" "openbao") }}{{ end -}}
{{- /* PRD-507: the serving processes of bp-fingate and of its test ledger
in an Organization's namespace, with the PKI on: policy fingate-server alone,
to issue their own serving certificate. */ -}}
{{- if $pki.enabled }}{{ $roles = append $roles (dict "name" "fingate-server" "sa" (list "fingate-api" "fingate-ledger") "ns" "*" "policies" (list "fingate-server") "ttl" "15m" "max" "1h" "aud" "openbao") }}{{ end -}}
{{- /* SEC-200: the birth Job of any namespace. Its service account is
<release>-secrets-birth (secrets-lib names it per release, so several releases
install into one namespace), or secrets-birth, the name of a release whose
library came before. Kubernetes auth matches each bound name as a glob
(path_login.go: strutil.StrListContainsGlob), so *-secrets-birth admits the
first and no other name; the policies name the namespace, never the account. */ -}}
{{- $birthSAs := list "secrets-birth" "*-secrets-birth" -}}
{{- $roles = append $roles (dict "name" "secrets-birth" "sa" $birthSAs "ns" "*" "policies" (list "secrets-birth") "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- /* INF-160: the runner Jobs (service accounts mr-*) and the operations
controller of bp-machine-operations, both of namespace machine-ops. INF-320:
its inventory controller, which reads the cloud credential. ADR-0079: its
controller join-tokens, which writes the join secrets. */ -}}
{{- $roles = concat $roles (list
  (dict "name" "machine-runner" "sa" "mr-*" "ns" "machine-ops" "policies" (list "machine-runner") "ttl" "15m" "max" "1h" "aud" "openbao")
  (dict "name" "machine-controller" "sa" "machine-controller-operations" "ns" "machine-ops" "policies" (list "machine-evidence-read" "machine-enrol-erase") "ttl" "15m" "max" "1h" "aud" "openbao")
  (dict "name" "machine-join-tokens" "sa" "machine-controller-join-tokens" "ns" "machine-ops" "policies" (list "machine-join-write") "ttl" "15m" "max" "1h" "aud" "openbao")
  (dict "name" "machine-inventory" "sa" "machine-controller-inventory" "ns" "machine-ops" "policies" (list "machine-cloud-credential-read") "ttl" "15m" "max" "1h" "aud" "openbao")
  (dict "name" "etcd-snapshot-key" "sa" "etcd-snapshot-key" "ns" "kube-system" "policies" (list "etcd-snapshot-key") "ttl" "15m" "max" "1h" "aud" "openbao")) -}}
{{- /* ACC-105: the session pods, service account access-session (in any
namespace with policies workload and access-session, in namespace guacamole
with access-session-platform), and the access controller of guacamole.
ACC-132: access-session-db, the same account and policies for a session of
kind database, whose dynamic database user is a lease of the mount's login
token and dies with it: the controller revokes the token when the session
closes, and the token lives 55 minutes at most, the longest such session, so
the user never outlives the session's maximum. */ -}}
{{- $roles = concat $roles (list
  (dict "name" "access-session" "sa" "access-session" "ns" "*" "policies" (list "workload" "access-session") "ttl" "5m" "max" "10m" "aud" "openbao")
  (dict "name" "access-session-db" "sa" "access-session" "ns" "*" "policies" (list "workload" "access-session") "ttl" "55m" "max" "55m" "aud" "openbao")
  (dict "name" "access-session-platform" "sa" "access-session" "ns" "guacamole" "policies" (list "access-session-platform") "ttl" "5m" "max" "10m" "aud" "openbao")
  (dict "name" "access-binder" "sa" "access-controller" "ns" "guacamole" "policies" (list "access-binder") "ttl" "15m" "max" "1h" "aud" "openbao")) -}}
{{- /* SEC-259: the birth and seed Jobs of an Organization's namespace, bound
by its label (a selector, never a list of namespaces): one role per tier. */ -}}
{{- $orgPolicies := list "secrets-birth" -}}
{{- if $pt.peers }}{{ $orgPolicies = append $orgPolicies "org-birth" }}{{ end -}}
{{- range $on.tiers -}}
{{- $roles = append $roles (dict "name" (printf "org-birth-%s" .) "sa" $birthSAs "selector" (dict "matchLabels" (dict $on.label .)) "policies" $orgPolicies "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- end -}}
{{- /* SEC-225: the seed Job of a namespace of birthReaders, which writes through. */ -}}
{{- range $rn := keys $readerOf | sortAlpha -}}
{{- $roles = append $roles (dict "name" (printf "secrets-birth-readers-%s" $rn) "sa" $birthSAs "ns" $rn "policies" (list "secrets-birth" (printf "secrets-birth-readers-%s" $rn)) "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- end -}}
{{- /* SEC-180: the backup CronJob (templates/backup-snapshot.yaml), with a token
for audience openbao; rendered with it, when backup.enabled. */ -}}
{{- if $bk.enabled -}}
{{- $roles = append $roles (dict "name" "openbao-snapshot" "sa" "openbao-backup" "ns" $ns "policies" (list "openbao-snapshot") "ttl" "15m" "max" "15m" "aud" "openbao") -}}
{{- end -}}
{{- /* tofu-state and tofu-state-backup bind the service accounts of
stateKey.jobIdentities and .backupIdentities; an empty list renders no role. */ -}}
{{- range $role, $ids := dict "tofu-state" ($sk.jobIdentities | default list) "tofu-state-backup" ($sk.backupIdentities | default list) -}}
{{- if $ids -}}
{{- $sas := list -}}{{- $nss := list -}}
{{- range $ids }}{{ $sas = append $sas .serviceAccount }}{{ $nss = append $nss .namespace }}{{ end -}}
{{- $roles = append $roles (dict "name" $role "sa" (uniq $sas) "ns" (uniq $nss) "policies" (list $role) "ttl" "15m" "max" (ternary "15m" "1h" (eq $role "tofu-state-backup")) "aud" "openbao") -}}
{{- end -}}
{{- end -}}
{{- /* SEC-196: the hand-over Job, service account sovereign-ops in the
namespace of the first job identity, with its own policy and the state key's.
As for tofu-state, an empty jobIdentities renders no role; a first entry
without a namespace fails the render. */ -}}
{{- with ($sk.jobIdentities | default list) -}}
{{- $hns := toString ((index . 0).namespace) -}}
{{- if not (regexMatch $dns $hns) }}{{ fail (printf "stateKey.jobIdentities: the first entry has no namespace for role sovereign-ops (got %q)" $hns) }}{{ end -}}
{{- $roles = append $roles (dict "name" "sovereign-ops" "sa" "sovereign-ops" "ns" $hns "policies" (list "sovereign-ops" "tofu-state") "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- /* SOV-693: the watch of the clouds, in the same namespace. */ -}}
{{- $roles = append $roles (dict "name" "cloud-watch" "sa" "cloud-watch" "ns" $hns "policies" (list "cloud-watch" "tofu-state") "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- end -}}
{{- /* SEC-192: one role per producer identity, and the simulation back end's
own role axon-credential (15 minutes, at most 15 minutes). */ -}}
{{- range $producers -}}
{{- $roles = append $roles (dict "name" (printf "producer-%s" .name) "sa" .sa "ns" .ns "policies" (list (printf "producer-%s" .name)) "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- end -}}
{{- $roles = append $roles (dict "name" "axon-credential" "sa" "axon" "ns" "axon" "policies" (list "axon-credential") "ttl" "15m" "max" "15m" "aud" "openbao") -}}
{{- /* SEC-250: cert-manager's own service account, with the token it asks for
each ClusterIssuer of bp-cert-manager-issuers: audiences vault://<issuer> and
openbao (serviceAccountRef.audiences). The role requires openbao, so a token
cert-manager asked for another audience is refused. The bootstrap Job where it
renders: the primary region of the PKI, and with engines.ssh every region.
A region that is not the primary gets its authority from the primary or from
its parent, minutes or hours after its first start. cert-manager calls an
issuer Ready as soon as its login works, and a signing that is refused then is
asked again only after one hour, then two. So role cert-manager-pki is written
there only once pki/ serves its default issuer: its public read answers 200
then, and an error on an empty mount, on a request nobody signed and on a mount
that holds the listener CA alone (OpenBao 2.7.2). Until then the login is
refused, the ClusterIssuers are not Ready and requests wait. */ -}}
{{- if $pki.enabled -}}
{{- $cm := dict "name" "cert-manager-pki" "sa" "cert-manager" "ns" "cert-manager" "policies" (list "pki-sign-internal") "ttl" "15m" "max" "1h" "aud" "openbao" -}}
{{- if not $pki.primary }}{{ $_ := set $cm "probe" (printf "%s/v1/pki/issuer/default/pem" (include "openbao.baoAddr" (dict "ctx" .))) }}{{ end -}}
{{- $roles = append $roles $cm -}}
{{- end -}}
{{- if $boot.render -}}
{{- $roles = append $roles (dict "name" "pki-bootstrap" "sa" "openbao-pki-bootstrap" "ns" $ns "policies" (list "pki-bootstrap") "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- end -}}
{{- /* SEC-290: the binder Job of a database cluster in any namespace. Its
service account is <release>-openbao-db-binder (platform/secrets-lib names it
per release, so several releases install into one namespace), matched as a
glob like the birth role's; the policy names the namespace, never the account. */ -}}
{{- if $db -}}
{{- $roles = append $roles (dict "name" "db-binder" "sa" (list "openbao-db-binder" "*-openbao-db-binder") "ns" "*" "policies" (list "db-binder") "ttl" "15m" "max" "1h" "aud" "openbao") -}}
{{- end -}}
{{- /* SVC-320: the binding Jobs of bp-postgres in any namespace. The service
account is <release>-postgres-binding (one per release, so several releases
share a namespace), matched as a glob like db-binder's; the policy names the
caller's namespace, never the account. */ -}}
{{- $roles = append $roles (dict "name" "postgres-binding" "sa" (list "postgres-binding" "*-postgres-binding") "ns" "*" "policies" (list "postgres-binding") "ttl" "15m" "max" "1h" "aud" "openbao") -}}

{{- $ops := list
  (dict "kind" "write" "path" "sys/policies/acl/openbao-config-admin" "payload" (dict "policy" (include "openbao.configAdminPolicy" $)))
  (dict "kind" "secrets-mount" "path" (printf "sys/mounts/%s" $kv) "payload" (dict "type" "kv" "options" (dict "version" "2"))) -}}
{{- range $name, $spec := $engines -}}
{{- $ops = append $ops (dict "kind" "secrets-mount" "path" (printf "sys/mounts/%s" $name) "payload" $spec) -}}
{{- end -}}
{{- /* SEC-250: pki/ in every region, pki-root/ in the primary region only.
PRD-504: pki-partner/, the mount of partner client certificates only, in every
region the way pki/ is: its own intermediate, which the root signs. */ -}}
{{- if $pki.enabled -}}
{{- $ops = append $ops (dict "kind" "secrets-mount" "path" "sys/mounts/pki" "payload" (dict "type" "pki" "config" (dict "max_lease_ttl" $pki.intermediateTTL))) -}}
{{- $ops = append $ops (dict "kind" "secrets-mount" "path" "sys/mounts/pki-partner" "payload" (dict "type" "pki" "config" (dict "max_lease_ttl" $pki.intermediateTTL))) -}}
{{- if $pki.primary -}}
{{- $ops = append $ops (dict "kind" "secrets-mount" "path" "sys/mounts/pki-root" "payload" (dict "type" "pki" "config" (dict "max_lease_ttl" $pki.rootTTL))) -}}
{{- end -}}
{{- end -}}
{{- range $policies -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/%s" .) "payload" (dict "policy" (include (printf "openbao.policy.%s" (ternary "openbao-peer-push" . (eq . $aud))) $ctx))) -}}
{{- end -}}
{{- if $pt.peers -}}
{{- range $birthNs -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/secrets-birth-peer-%s" .) "payload" (dict "policy" (include "openbao.policy.secrets-birth-peer" (dict "birthNs" . "kv" $kv "apps" $apps "readers" (index $readerOf . | default list))))) -}}
{{- end -}}
{{- if $hr -}}
{{- $ops = append $ops (dict "kind" "write" "path" "sys/policies/acl/sovereign-ops-peer" "payload" (dict "policy" (include "openbao.policy.sovereign-ops-peer" $ctx))) -}}
{{- end -}}
{{- /* ADR-0069: and the sign-in of the client that registers applications in an
Organization's realm, which this region's sso-bridge reads. */ -}}
{{- if $registrar -}}
{{- $ops = append $ops (dict "kind" "write" "path" "sys/policies/acl/realm-registrar-peer" "payload" (dict "policy" (include "openbao.policy.producer" (dict "paths" (list "sso-bridge/sa/sso-bridge-reconciler/realm-registrar-*"))))) -}}
{{- end -}}
{{- /* SVC-638: what the organization-controller of a peer region may write
here: the id and secret of a product's Git client and (ACC-640) the empty place
of a person's grant, never read back. */ -}}
{{- if $gitClients -}}
{{- $ops = append $ops (dict "kind" "write" "path" "sys/policies/acl/git-client-peer" "payload" (dict "policy" (include "openbao.policy.producer" (dict "paths" (list $gitClientPath $gitGrantPath))))) -}}
{{- end -}}
{{- end -}}
{{- range $rn := keys $readerOf | sortAlpha -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/secrets-birth-readers-%s" $rn) "payload" (dict "policy" (include "openbao.policy.secrets-birth-readers" (dict "readers" (index $readerOf $rn) "kv" $kv "apps" $apps)))) -}}
{{- end -}}
{{- range $producers -}}
{{- $policy := include "openbao.policy.producer" . -}}
{{- if and $registrar (eq .name "organization-controller") -}}
{{- $policy = printf "%spath \"identity/oidc/token/openbao-peer-realm-registrar\" {\n  capabilities = [\"read\"]\n}\n" $policy -}}
{{- end -}}
{{- if and $gitClients $pt.peers (eq .name "organization-controller") -}}
{{- $policy = printf "%spath \"identity/oidc/token/openbao-peer-git-client\" {\n  capabilities = [\"read\"]\n}\n" $policy -}}
{{- end -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/producer-%s" .name) "payload" (dict "policy" $policy)) -}}
{{- end -}}
{{- $ops = append $ops (dict "kind" "write" "path" "sys/policies/acl/axon-credential" "payload" (dict "policy" (include "openbao.policy.axon-credential" $ctx))) -}}
{{- /* The state key: exportable and with a plaintext backup allowed (both
one-way), so that the one offline backup can be taken; never deletable. */ -}}
{{- if hasKey $engines "transit" -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "transit/keys/%s" $key) "payload" (dict "type" "aes256-gcm96" "exportable" true "allow_plaintext_backup" true)) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "transit/keys/%s/config" $key) "payload" (dict "deletion_allowed" false "exportable" true "allow_plaintext_backup" true)) -}}
{{- /* ACC-105: the access controller's key for the signature of a session
recording, ed25519, never exportable. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" "transit/keys/access-recordings" "payload" (dict "type" "ed25519" "exportable" false)) -}}
{{- /* PRD-512: the keys of transitKeys, RSA 3072, never exportable. The
reconciler never deletes a key it no longer finds in the list. */ -}}
{{- range $tk -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "transit/keys/%s" .) "payload" (dict "type" "rsa-3072" "exportable" false)) -}}
{{- end -}}
{{- end -}}
{{- /* SEC-250: the two roles of pki/. internal-server signs names below
svc.cluster.local and cluster.local for at most 30 days; mesh signs any name
for at most 90 days. Both sign server and client certificates and take a
request without a common name (a cert-manager Certificate that names only
dnsNames). key_type any: both sign every key cert-manager makes, the RSA 2048
key of a Certificate that names no key (cert-manager's default) as well as
ECDSA P-256, the size to ask for; OpenBao still refuses RSA below 2048 bits and
EC below P-224. A ClusterIssuer has no field for the key, so the roles are
the side that agrees. */ -}}
{{- if $pki.enabled -}}
{{- $ops = append $ops (dict "kind" "write" "path" "pki/roles/internal-server" "payload" (dict "allowed_domains" (list "svc.cluster.local" "cluster.local") "allow_subdomains" true "server_flag" true "client_flag" true "max_ttl" "720h" "key_type" "any" "require_cn" false)) -}}
{{- $ops = append $ops (dict "kind" "write" "path" "pki/roles/mesh" "payload" (dict "allow_any_name" true "server_flag" true "client_flag" true "max_ttl" "2160h" "key_type" "any" "require_cn" false)) -}}
{{- /* ACC-105: the exec certificates of the session pods, client only, EC
P-256, 5 minutes and at most 10, never stored. access-exec signs a URI name
of any namespace; access-exec-self only one that carries the namespace of
the caller's service account (the identity template). */ -}}
{{- $exec := dict "allow_any_name" true "enforce_hostnames" false "allowed_uri_sans" (list "urn:openova:access:exec:*") "client_flag" true "server_flag" false "key_type" "ec" "key_bits" 256 "ttl" "5m" "max_ttl" "10m" "no_store" true -}}
{{- $ops = append $ops (dict "kind" "write" "path" "pki/roles/access-exec" "payload" $exec) -}}
{{- $ops = append $ops (dict "kind" "write" "path" "pki/roles/access-exec-self" "payload" (merge (dict "allowed_uri_sans_template" true "allowed_uri_sans" (list (printf "urn:openova:access:exec:%s:*" $idNs))) $exec)) -}}
{{- /* PRD-512: the client certificate a product's process presents to a
partner, signed for any namespace by this one role: client only, at most 8760h
(the cap of the pki/ mount), stored so that it can be revoked, any key the
request carries. It signs one name only, the URI name
urn:openova:partner-client:<namespace>:<service account> of the caller's own
service account (the identity template, no glob): a request for the name of
another service account, of the same namespace or another, is refused, and so
is any other name: no common name, DNS name, localhost, wildcard, IP address
or email (no domain is allowed, so every common name fails the check of
cn_validations; "disabled" there would sign any common name that is not a
hostname, OpenBao 2.7.2). The common name is not required. A request with no
name at all is signed, and the certificate then carries no name (OpenBao 2.7.2
neither refuses it nor adds the URI name): a partner that checks the URI name
refuses it. Policy workload grants the sign path. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" "pki/roles/partner-client" "payload" (dict "allow_any_name" false "allowed_domains" (list) "allow_bare_domains" false "allow_subdomains" false "allow_glob_domains" false "allow_localhost" false "allow_wildcard_certificates" false "allow_ip_sans" false "enforce_hostnames" false "require_cn" false "cn_validations" (list "email" "hostname") "allowed_uri_sans_template" true "allowed_uri_sans" (list (printf "urn:openova:partner-client:%s:%s" $idNs $idSa)) "client_flag" true "server_flag" false "key_type" "any" "max_ttl" "8760h" "no_store" false)) -}}
{{- /* PRD-504: the one role of pki-partner/, the client certificate of an
open-banking partner's application, which the client registrar of bp-fingate
(service account fingate-registrar, policy fingate-registrar) signs for the
partner, never for itself: client only, at most $partnerMaxTTL, any key the
request carries. Its common name is
<partner>.<application>.<namespace of the caller> and its one URI name
urn:openova:fingate-partner:<namespace of the caller>:<partner>.<application>:
the identity template puts the caller's own namespace, the Organization's,
in both (allowed_domains_template and allowed_uri_sans_template, OpenBao
2.7.2 internal/builtin/logical/pki/path_roles.go lines 111 and 202), so a registrar signs a partner of
its own Organization only. No bare domain, glob, wildcard, localhost, IP
address or email; the common name is required and must be a host name. The
registrar takes both names from the verified record of the application.
fingate-api trusts this mount's intermediate alone for partner certificates
and honours one only while the registrar's table holds its thumbprint in an
active row. */ -}}
{{- $partnerMaxTTL := "8760h" -}}
{{- $ops = append $ops (dict "kind" "write" "path" "pki-partner/roles/fingate-partner" "payload" (dict "allow_any_name" false "allowed_domains" (list $idNs) "allowed_domains_template" true "allow_bare_domains" false "allow_subdomains" true "allow_glob_domains" false "allow_localhost" false "allow_wildcard_certificates" false "allow_ip_sans" false "enforce_hostnames" true "require_cn" true "cn_validations" (list "hostname") "allowed_uri_sans_template" true "allowed_uri_sans" (list (printf "urn:openova:fingate-partner:%s:*" $idNs)) "client_flag" true "server_flag" false "key_type" "any" "max_ttl" $partnerMaxTTL "no_store" false)) -}}
{{- /* PRD-507: the second role of pki-partner/, the serving certificate of
fingate's public host and of a ledger in the caller's namespace: server only,
issued (the key never leaves OpenBao's answer to the mount), not stored, at
most 720h (the mount driver fetches a new one every hour). Its names are fingate.<namespace of the caller>.<anything>, the
public host on the Organization's own domain, and <name>.<namespace of the
caller>.svc; never a name of another namespace, a wildcard, localhost or an IP
address. A partner certificate and a serving certificate share the chain and
are told apart by their key usage: fingate-api asks for client
authentication, a partner's client for server authentication. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" "pki-partner/roles/fingate-server" "payload" (dict "allow_any_name" false "allowed_domains" (list (printf "fingate.%s.*" $idNs) (printf "%s.svc" $idNs)) "allowed_domains_template" true "allow_bare_domains" false "allow_subdomains" true "allow_glob_domains" true "allow_localhost" false "allow_wildcard_certificates" false "allow_ip_sans" false "enforce_hostnames" true "require_cn" true "cn_validations" (list "hostname") "client_flag" false "server_flag" true "key_type" "ec" "key_bits" 256 "ttl" "72h" "max_ttl" "720h" "no_store" true)) -}}
{{- end -}}
{{- /* SEC-310: role node-admin of ssh/ signs user certificates for user
catalyst only, 30 minutes unless the request names a ttl, at most 1h, with extension
permit-pty and no other: a role with no allowed_extensions refuses every
extension a request names (OpenBao 2.7.2 builtin/logical/ssh/
path_issue_sign.go calculateExtensions), so no forwarding. No host keys. */ -}}
{{- if $boot.ssh -}}
{{- $ops = append $ops (dict "kind" "write" "path" "ssh/roles/node-admin" "payload" (dict "key_type" "ca" "allow_user_certificates" true "allowed_users" "catalyst" "default_user" "catalyst" "ttl" "30m" "max_ttl" "1h" "default_extensions" (dict "permit-pty" ""))) -}}
{{- /* INF-410: role machine-ops signs user certificates for the runner Jobs
(policy machine-runner): the one principal allowed is the name of the
caller's service account (the identity template; the reconciler puts the
accessor of its login mount in place of AUTH_ACCESSOR_KUBERNETES, which is
the mount role machine-runner is on). No default principal, so a request
must name it; 30 minutes unless the request names a ttl, at most 1h;
extension permit-pty and no other; the key id is OpenBao's, never the
caller's. A token without an entity (no login) gets the template text,
which no service account name equals. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" "ssh/roles/machine-ops" "payload" (dict "key_type" "ca" "allow_user_certificates" true "allowed_users" $idSa "allowed_users_template" true "default_user" "" "ttl" "30m" "max_ttl" "1h" "default_extensions" (dict "permit-pty" "") "allow_user_key_ids" false)) -}}
{{- end -}}
{{- range $roles -}}
{{- $sas := .sa }}{{ if kindIs "string" .sa }}{{ $sas = list .sa }}{{ end -}}
{{- $nss := .ns }}{{ if kindIs "string" .ns }}{{ $nss = list .ns }}{{ end -}}
{{- $body := dict "bound_service_account_names" $sas "policies" .policies "ttl" .ttl "max_ttl" .max -}}
{{- if .selector }}{{ $_ := set $body "bound_service_account_namespace_selector" (toJson .selector) }}{{ else }}{{ $_ := set $body "bound_service_account_namespaces" $nss }}{{ end -}}
{{- if .aud }}{{ $_ := set $body "audience" .aud }}{{ end -}}
{{- $op := dict "kind" "write" "path" (printf "auth/%s/role/%s" $mount .name) "payload" $body -}}
{{- if .probe }}{{ $_ := set $op "probe" .probe }}{{ end -}}
{{- $ops = append $ops $op -}}
{{- end -}}
{{- /* Token role tofu-state: what External Secrets mints every 15 minutes for
the provider pod (an orphan, not renewable, at most 1h, policy tofu-state). */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" "auth/token/roles/tofu-state" "payload" (dict "allowed_policies" (list "tofu-state") "orphan" true "renewable" false "token_explicit_max_ttl" "1h")) -}}
{{- /* Token role sec-g10-drill: the drill's token, minted by this identity; a
child of the drill's login, so revoking that login revokes it; no default
policy, not renewable, at most 15 minutes. */ -}}
{{- if $drill -}}
{{- $ops = append $ops (dict "kind" "write" "path" "auth/token/roles/sec-g10-drill" "payload" (dict "allowed_policies" (list "sec-g10-drill") "orphan" false "renewable" false "token_explicit_max_ttl" "15m" "token_no_default_policy" true)) -}}
{{- end -}}
{{- if $pt.peers -}}
{{- $self := $pt.self -}}
{{- $clients := list $aud -}}
{{- range $birthNs }}{{ $clients = append $clients (printf "openbao-peer-birth-%s" .) }}{{ end -}}
{{- $clients = append $clients "openbao-peer-org-birth" -}}
{{- if $registrar }}{{ $clients = append $clients "openbao-peer-realm-registrar" }}{{ end -}}
{{- if $gitClients }}{{ $clients = append $clients "openbao-peer-git-client" }}{{ end -}}
{{- if $hr }}{{ $clients = append $clients "openbao-peer-sovereign-ops" }}{{ end -}}
{{- if $boot.remote }}{{ $clients = append $clients "openbao-pki" }}{{ end -}}
{{- if $transit }}{{ $clients = append $clients "openbao-peer-transit-keys" }}{{ end -}}
{{- $ops = append $ops (dict "kind" "write" "path" "identity/oidc/config" "payload" (dict "issuer" (include "openbao.listenerAddress" (dict "stage" (include "openbao.listenerStage" $) "host" (index $pt.hosts $self))))) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "identity/oidc/key/%s" $aud) "payload" (dict "algorithm" "RS256" "allowed_client_ids" $clients "rotation_period" "24h" "verification_ttl" "24h")) -}}
{{- /* SEC-640: the push token names the caller's own namespace (the identity
template, unquoted: OpenBao quotes a string it puts into a JSON template) and
this region. Only policy openbao-peer-token reads it. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "identity/oidc/role/%s" $aud) "payload" (dict "key" $aud "client_id" $aud "ttl" ($cfg.tokenTTL | default "1h") "template" (printf "{\"openova_namespace\":%s,\"openova_region\":%s}" $idNs (toJson $self)))) -}}
{{- /* SEC-200: one identity role per namespace; the token names the
namespace and this region, and only that namespace's Job may mint it. */ -}}
{{- range $birthNs -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "identity/oidc/role/openbao-peer-birth-%s" .) "payload" (dict "key" $aud "client_id" (printf "openbao-peer-birth-%s" .) "ttl" "15m" "template" (dict "openova_namespace" . "openova_region" $self | toJson))) -}}
{{- end -}}
{{- /* SEC-259: one identity role for every Organization's namespace; the token
names the caller's own namespace (the identity template, unquoted: OpenBao
quotes a string it puts into a JSON template) and this region. Only policy
org-birth reads it. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" "identity/oidc/role/openbao-peer-org-birth" "payload" (dict "key" $aud "client_id" "openbao-peer-org-birth" "ttl" "15m" "template" (printf "{\"openova_namespace\":%s,\"openova_region\":%s}" $idNs (toJson $self)))) -}}
{{- /* ADR-0069, SVC-638: the identity roles of the organization-controller, one
per kind of value; the token names this region, and only policy
producer-organization-controller reads it. */ -}}
{{- if $registrar -}}
{{- $ops = append $ops (dict "kind" "write" "path" "identity/oidc/role/openbao-peer-realm-registrar" "payload" (dict "key" $aud "client_id" "openbao-peer-realm-registrar" "ttl" "15m" "template" (dict "openova_region" $self | toJson))) -}}
{{- end -}}
{{- if $gitClients -}}
{{- $ops = append $ops (dict "kind" "write" "path" "identity/oidc/role/openbao-peer-git-client" "payload" (dict "key" $aud "client_id" "openbao-peer-git-client" "ttl" "15m" "template" (dict "openova_region" $self | toJson))) -}}
{{- end -}}
{{- /* PRD-607: the identity role with which a workload reads the public keys
of its transit keys in the peers; the token names its own namespace and
service account and this region. Only policy workload reads it. */ -}}
{{- if $transit -}}
{{- $ops = append $ops (dict "kind" "write" "path" "identity/oidc/role/openbao-peer-transit-keys" "payload" (dict "key" $aud "client_id" "openbao-peer-transit-keys" "ttl" "15m" "template" (printf "{\"openova_namespace\":%s,\"openova_service_account\":%s,\"openova_region\":%s}" $idNs $idSa (toJson $self)))) -}}
{{- end -}}
{{- /* SEC-229: the identity role of sovereign-ops; the token names this region,
and only policy sovereign-ops reads it. */ -}}
{{- if $hr -}}
{{- $ops = append $ops (dict "kind" "write" "path" "identity/oidc/role/openbao-peer-sovereign-ops" "payload" (dict "key" $aud "client_id" "openbao-peer-sovereign-ops" "ttl" "15m" "template" (dict "openova_region" $self | toJson))) -}}
{{- end -}}
{{- /* SEC-252: in a secondary region whose primary is a peer, the identity role
of Job openbao-pki-bootstrap; the token names this region, lives 5 minutes,
and only policy pki-bootstrap reads it. */ -}}
{{- if $boot.remote -}}
{{- $ops = append $ops (dict "kind" "write" "path" "identity/oidc/role/openbao-pki" "payload" (dict "key" $aud "client_id" "openbao-pki" "ttl" "5m" "template" (dict "openova_region" $self | toJson))) -}}
{{- end -}}
{{- $pkiDomain := (.Values.pki | default dict).domain | default "" | toString | trim -}}
{{- $signer := and $pki.enabled $pki.primary (ne $pkiDomain "") -}}
{{- range $pt.peers -}}
{{- $issuer := printf "%s/v1/identity/oidc" (include "openbao.listenerAddress" (dict "stage" (include "openbao.listenerStage" $) "host" (index $pt.hosts .))) -}}
{{- $probe := printf "%s/.well-known/openid-configuration" $issuer -}}
{{- $m := printf "jwt-peer-%s" . -}}
{{- $ops = append $ops (dict "kind" "mount" "path" (printf "sys/auth/%s" $m) "probe" $probe "payload" (dict "type" "jwt" "description" "ADR-0015 peer-region ESO push (bp-openbao)")) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/config" $m) "probe" $probe "payload" (dict "oidc_discovery_url" $issuer)) -}}
{{- /* SEC-640: a push of the peer reaches the values of the namespace its
token names; this store decides it, without any admission rule. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/openbao-peer-push-%s" .) "probe" $probe "payload" (dict "policy" (include "openbao.policy.openbao-peer-push-from" (dict "peer" . "kv" $kv "apps" $apps)))) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/%s" $m $aud) "probe" $probe "payload" (dict "role_type" "jwt" "bound_audiences" (list $aud) "user_claim" "sub" "bound_claims" (dict "openova_region" .) "claim_mappings" (dict "openova_namespace" "openova_namespace") "token_policies" (list (printf "openbao-peer-push-%s" .)) "token_ttl" "15m" "token_max_ttl" "1h")) -}}
{{- /* SEC-259: the seed Jobs of the peer's Organization namespaces. The
token's namespace becomes alias metadata openova_namespace, on which the
policy's paths are templated. */ -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/org-birth-peer-%s" .) "probe" $probe "payload" (dict "policy" (include "openbao.policy.org-birth-peer" (dict "peer" . "kv" $kv "apps" $apps)))) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/org-birth" $m) "probe" $probe "payload" (dict "role_type" "jwt" "bound_audiences" (list "openbao-peer-org-birth") "user_claim" "sub" "bound_claims" (dict "openova_region" .) "claim_mappings" (dict "openova_namespace" "openova_namespace") "token_policies" (list (printf "org-birth-peer-%s" .)) "token_ttl" "15m" "token_max_ttl" "1h")) -}}
{{- /* PRD-607: a workload of the peer reads the public keys of its own
transit keys here (alias metadata openova_namespace, openova_service_account). */ -}}
{{- if $transit -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/transit-keys-peer-%s" .) "probe" $probe "payload" (dict "policy" (include "openbao.policy.transit-keys-peer" (dict "peer" .)))) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/transit-keys" $m) "probe" $probe "payload" (dict "role_type" "jwt" "bound_audiences" (list "openbao-peer-transit-keys") "user_claim" "sub" "bound_claims" (dict "openova_region" .) "claim_mappings" (dict "openova_namespace" "openova_namespace" "openova_service_account" "openova_service_account") "token_policies" (list (printf "transit-keys-peer-%s" .)) "token_ttl" "15m" "token_max_ttl" "1h")) -}}
{{- end -}}
{{- $peer := . -}}
{{- /* ADR-0069: the organization-controller of that peer region writes the
registrar of each Organization's realm here. */ -}}
{{- if $registrar -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/realm-registrar" $m) "probe" $probe "payload" (dict "role_type" "jwt" "bound_audiences" (list "openbao-peer-realm-registrar") "user_claim" "sub" "bound_claims" (dict "openova_region" $peer) "token_policies" (list "realm-registrar-peer") "token_ttl" "15m" "token_max_ttl" "1h")) -}}
{{- end -}}
{{- /* SVC-638: the organization-controller of that peer region writes a
product's Git client here. */ -}}
{{- if $gitClients -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/git-client" $m) "probe" $probe "payload" (dict "role_type" "jwt" "bound_audiences" (list "openbao-peer-git-client") "user_claim" "sub" "bound_claims" (dict "openova_region" $peer) "token_policies" (list "git-client-peer") "token_ttl" "15m" "token_max_ttl" "1h")) -}}
{{- end -}}
{{- range $birthNs -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/secrets-birth-%s" $m .) "probe" $probe "payload" (dict "role_type" "jwt" "bound_audiences" (list (printf "openbao-peer-birth-%s" .)) "user_claim" "sub" "bound_claims" (dict "openova_region" $peer "openova_namespace" .) "token_policies" (list (printf "secrets-birth-peer-%s" .)) "token_ttl" "15m" "token_max_ttl" "1h")) -}}
{{- end -}}
{{- /* SEC-229: sovereign-ops of that peer region writes the hand-over's cloud values here. */ -}}
{{- if $hr -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/sovereign-ops" $m) "probe" $probe "payload" (dict "role_type" "jwt" "bound_audiences" (list "openbao-peer-sovereign-ops") "user_claim" "sub" "bound_claims" (dict "openova_region" $peer) "token_policies" (list "sovereign-ops-peer") "token_ttl" "15m" "token_max_ttl" "1h")) -}}
{{- end -}}
{{- /* SEC-252: in the primary region, the mount on which Job
openbao-pki-bootstrap of peer region <peer> logs in to have the root sign its
intermediates. The peer's identity token is fetched over the peer's own name
bao-<peer>.<pki.domain> (its keys, which the gateway serves); the issuer it
names is the peer's cluster address, so oidc_discovery_url (whose issuer must
match the fetched host) cannot be used. The probe is that keys URL: OpenBao
fetches it when the config is written. The login gives policy
pki-sign-intermediate-<peer> for 5 minutes and one use: the root signs only
that peer's two intermediate names, for one year. */ -}}
{{- if $signer -}}
{{- $jwks := printf "https://bao-%s.%s/v1/identity/oidc/.well-known/keys" $peer $pkiDomain -}}
{{- $pm := printf "jwt-pki-%s" $peer -}}
{{- $sp := printf "pki-sign-intermediate-%s" $peer -}}
{{- $ops = append $ops (dict "kind" "mount" "path" (printf "sys/auth/%s" $pm) "probe" $jwks "payload" (dict "type" "jwt" "description" "SEC-252 peer-region intermediate signing (bp-openbao)")) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/config" $pm) "probe" $jwks "payload" (dict "jwks_url" $jwks "bound_issuer" $issuer)) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "sys/policies/acl/%s" $sp) "probe" $jwks "payload" (dict "policy" (include "openbao.policy.pki-sign-intermediate" (dict "domain" $pkiDomain "peer" $peer "ttl" $pki.intermediateTTL)))) -}}
{{- $ops = append $ops (dict "kind" "write" "path" (printf "auth/%s/role/pki-sign" $pm) "probe" $jwks "payload" (dict "role_type" "jwt" "bound_audiences" (list "openbao-pki") "user_claim" "sub" "bound_claims" (dict "openova_region" $peer) "token_policies" (list $sp) "token_ttl" "5m" "token_max_ttl" "5m" "token_num_uses" 1)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $ops | toJson -}}
{{- end -}}
