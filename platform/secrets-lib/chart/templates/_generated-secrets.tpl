{{- /*
openova.generatedSecrets (SEC-200) — every value a chart owns, born once.

Input: a dict
  ctx      the chart's root context
  secrets  the chart's generatedSecrets map (below)
  peers    the peer region ids (a list, may be empty)
  primary  whether this region is the primary (a bool; read when peers is
           not empty)
  self     this region's id (default .Values.openova.topology.self); needed
           when a shared value goes to peers
  namespace  the namespace of every value and every object below (SEC-217;
           default, when absent or null: the release's namespace); a
           namespace name (DNS label). It must exist; the birth Job runs
           there because OpenBao lets it create only below its own
           namespace (mounted/data/<ns>/*)
  pushToPeers  (SEC-341) true or false (default false, also when absent or
           null): no Job of this call logs in at a peer. For a chart of the
           kit's foundation ring: a peer's OpenBao is reached over the
           cluster mesh alone, which is connected after the primary's kit is
           Ready, so such a Job fails every attempt on a fresh install. In the
           primary of several regions every plan line then reaches this
           region only (self); a shared seeded synced value reaches each peer
           by a PushSecret from its Secret (below); a shared mounted value,
           which no Secret holds, stays in the primary's store. Another
           region renders as without it; false renders byte for byte as
           before SEC-341.

generatedSecrets:            # map; key = <name>, pattern [a-z0-9-]+
  db-password:
    delivery: mounted        # mounted (tier B) | synced (tier A); required
    registerId: ""           # delivery synced: required, the register entry; mounted: forbidden
    epoch: 1                 # integer >= 1; required; raising it rotates
    length: 32               # default 32
    symbols: 0               # default 0; at most length
    scope: sa                # mounted: sa | shared; default sa
    serviceAccount: ""       # mounted + scope sa: required
    for: {namespace: a, serviceAccount: b}  # mounted + scope sa only (SEC-664):
                             # one workload of another namespace that reads this
                             # value too, the client of a server that is
                             # serviceAccount; no default (absent: no second
                             # reader)
    sharedAcrossRegions: true   # default true: one value in every region,
                             # born by the primary
    key: password            # mounted only (SEC-201): the key of the document;
                             # default password; [A-Za-z0-9][-._A-Za-z0-9]*
    placeholder: false       # mounted only (SEC-201): true = the document holds
                             # the key with an empty string (no length, no symbols)
    seedFrom: {name: a, key: b}  # mounted (SEC-226) and synced (SEC-254), not
                             # source external; no default (absent:
                             # no seed; {} is refused): name and key of a Secret
                             # of the value's namespace that holds the value today;
                             # the birth writes its key when the path is absent,
                             # a new random value only when the Secret does not
                             # exist, and nothing when the path holds a value
    mountedCopies: []        # synced only: [{serviceAccount: x}], one copy
                             # of the synced value as a mounted file each
    template: {}             # synced only (SEC-219): the target Secret's
                             # type, labels, annotations and data; each data
                             # entry is an ESO template (engine v2) over the
                             # value, {{ .password }}, and each joined value,
                             # {{ index . "<name>" }}
    copies: []               # synced only (SEC-219): [{name, namespace,
                             # template}], one more Secret of the value each,
                             # in the value's namespace (namespace, if given,
                             # must be it)
    join: []                 # synced only (SEC-219): names of other synced
                             # values whose value this value's Secrets also
                             # carry, each under its name; a joined value
                             # renders no Secret of its own
    source: generated        # synced only (SEC-228): generated (default) |
                             # external, a value given from outside: never
                             # generated or pushed here, only read
    writer: ""               # source external, not joined: required, who
                             # writes the store's path (printable text)
    readers: []              # synced with seedFrom only (SEC-225): [{namespace,
                             # name, keys, chart}], a reader in another
                             # namespace: its Secret name (its value there,
                             # source external), the Secret's keys and its chart
    perRelease: false        # SEC-264: true = the value's name is
                             # <release name>-<name> wherever the value names
                             # an object or a path (below), for a Blueprint
                             # with several releases in one namespace; that
                             # name, and a copy's <release name>-<copy>, at
                             # most 63 characters of [a-z0-9-]; no readers
    onlyWithPeers: false     # true = a value only two or more regions have:
                             # a call without peers renders nothing of it,
                             # as if the entry were not there

delivery mounted, scope sa:     mounted/<ns>/sa/<serviceAccount>/<name>/e<epoch>
  with for:                     mounted/<ns>/sa/<serviceAccount>/for/<its namespace>/<its serviceAccount>/<name>/e<epoch>
delivery mounted, scope shared: mounted/<ns>/shared/<name>/e<epoch>
  No ExternalSecret, no PushSecret and no Secret object. The birth Job
  (openova.birthScript) writes the value with create-only rights: here, and
  for a shared value of the primary also in every peer region, through the
  peer trust of bp-openbao. A region that is not the primary
  renders nothing for a shared value: the primary writes it there.
  A placeholder is created once, empty, so a CSI mount of the path succeeds
  before the real value exists; a later writer with update rights replaces
  it and the Job never writes it again.
  A seedFrom value: the Job reads Secret <name> through the Kubernetes API as
  its ServiceAccount <release>-secrets-birth, bound by RoleBinding
  <release>-secrets-birth-seed to Role <release>-secrets-birth-seed (get on
  the named Secrets of the plan, nothing else), with a projected token of the
  API's audience. A Secret without the
  key, an empty value, a value that is not printable ASCII and any answer but
  200 or 404 are refused before anything is written.
delivery synced:   Password generator <name>-e<epoch>, PushSecret
  <name>-e<epoch> (IfNotExists) into SecretStore openbao at
  openova/apps/<ns>/<name>/e<epoch>, and the ExternalSecret <name> that
  materialises Secret <name> (key password).
  A value the regions share, in the primary: a second PushSecret
  <name>-e<epoch>-peers (Replace) sends the value of Secret <name>, key
  password-e<epoch>, to ClusterSecretStore vault-<peer> per peer; another
  region renders no generator and no push. A push from a generator makes a new
  value at each attempt, so it names one store only: a peer it could not reach
  at first would keep another value. The key carries the epoch, so a raised
  epoch never sends the old value. In every region of such a value the Secret
  holds the key epoch, and the birth Job of a mounted copy waits for it.
  Each PushSecret has deletionPolicy None: no finalizer, and the born value
  stays in the store when the PushSecret goes (an epoch raise, a roll back,
  the namespace deleted). With Delete its finalizer sends a DELETE on the
  data path, which policy eso-ns does not grant: the PushSecret would stay
  Terminating for ever. A later roll forward (IfNotExists) finds the value.
  Each mountedCopies entry: the birth Job copies Secret <name> to
  mounted/<ns>/sa/<serviceAccount>/<name>/e<epoch> in this region.
  A template gives the ExternalSecret target.template; each copies entry an
  ExternalSecret <copy name> of the same value in the same namespace (a copy
  in another namespace is refused: there, the value's producer writes it
  through, SEC-225); join adds each joined value to the data of every
  ExternalSecret of this value, and the joined value renders only its
  Password and PushSecret. A value the regions share is joined by none: it goes
  to the peers from its own Secret.
delivery synced, seedFrom (SEC-254): no Password and no PushSecret. The seed
  Job <release>-secrets-seed-<hash> (the birth script and its rules above, mount
  secret/, Role <release>-secrets-birth-seed) writes the Secret's key, or a new random
  value only when the Secret does not exist, at openova/apps/<ns>/<name>/e<epoch>
  (key password) where that path is absent, create-only: here, and for a
  shared value of the primary also in every peer region through the peer
  trust (the namespace is then in bp-openbao peerTrust.birthNamespaces). A
  PushSecret beside it could write a random value first; this Job is the
  value's one writer. Its ExternalSecrets and mountedCopies are as above: the
  birth Job of a copy starts once Secret <name> exists.
delivery synced, seedFrom, shared, pushToPeers (SEC-341): the seed Job writes
  this region only, and the primary's PushSecret <name>-e<epoch> writes key
  password of Secret <name> into ClusterSecretStore vault-<peer> per peer at
  openova/apps/<ns>/<name>/e<epoch> (IfNotExists, deletionPolicy None);
  External Secrets retries it until the peer answers, and the peer's
  ExternalSecret reads that path. No value joins such a value, and template
  data, if given, holds password: "{{ .password }}". Its readers (SEC-224):
  the primary's seed Job writes them in this region only; a region that is
  not the primary writes them in its own store from the value it received.
delivery synced, seedFrom, readers (SEC-225): the seed Job also writes the
  value, create-only, at openova/apps/<reader ns>/<reader name>/e<epoch> (key
  password) for each reader, in the regions the value reaches, as role
  secrets-birth-readers-<ns> (bp-openbao birthReaders lists the paths). The
  reader reads its own prefix: its chart's value <reader name>, source
  external, the same epoch. The Job reads nothing there: where the value's
  path here and a reader's path disagree (one holds a value, the other none)
  the run fails before anything is written; raise the epoch.
delivery synced, seedFrom, shared, pushToPeers, readers, in a region that is
  not the primary (SEC-224): the seed Job generates nothing. Its plan names
  the value's own path, source received:<file> (Secret <name>, written by the
  ExternalSecret from the value the primary pushed, mounted as a volume that
  is not optional), then one line per reader. That Secret holds the epoch
  of its value beside it (key epoch, a literal of the ExternalSecret's
  template, which carries annotation force-sync: <epoch>, so a raised epoch
  is synced at once), and the Job waits, without a deadline and writing
  nothing, until it is the epoch of its plan. Then it logs in as role
  secrets-birth-readers-<ns> and creates each reader's path that is absent
  here from that value, create-only, and writes nothing else. Each reader's
  path must be in this region's bp-openbao birthReaders, which the chart sets
  as openova.secrets.birthReaders (the render fails without it). Its
  mountedCopies lines take source epoch:<file>: the birth Job waits the same
  way before it copies.
delivery synced, source external (SEC-228): no Password and no PushSecret in
  any region; the ExternalSecret <name> (and each copy) reads
  openova/apps/<ns>/<name>/e<epoch>, which its writer writes, with the
  template and join above, and carries annotation secrets.openova.io/writer.
  It takes no length, symbols, sharedAcrossRegions, mountedCopies or seedFrom, and joins
  only external values (one writer writes every path of its Secret). While
  the path is absent the ExternalSecret is not ready and nothing is written:
  a value given from outside is never generated.

Each Job and its plan ConfigMap (openova.secretsBirthJob), and their
ServiceAccount <release>-secrets-birth (with a seed also Role and RoleBinding
<release>-secrets-birth-seed), render only when this region has a value for
it to write, in the namespace of the values. Those three are named per
release (openova.secretsReleaseName: at most 63 characters of [a-z0-9-]), so
several releases that use the library install into one namespace (an
Organization's: bp-stalwart-tenant and each Application release); bp-openbao's
birth roles bind the service accounts secrets-birth (the name before) and
*-secrets-birth. The Job and its plan are named
<release>-secrets-birth-<hash> or <release>-secrets-seed-<hash> (the release
cut at 38 characters), and every object carries app.kubernetes.io/instance
<release> beside secrets.openova.io/library: the two labels find the Jobs of
one release. The hash is of the plan and of the ServiceAccount, so raising an
epoch runs a new Job, and so does a new ServiceAccount (the Job's template
cannot change in place). No Job has an activeDeadlineSeconds. Each waits, however late, for this region's store to
bind its ServiceAccount (a bp-openbao from before binds only secrets-birth,
and nothing orders its upgrade before this library's): until then it logs in
again every 30 s and writes nothing (openova.birthScript). A Job with a value
that reaches the peers waits in the same way for each peer's store to answer
and to trust this region. A Job whose plan
only copies Secrets into mounted/ (mountedCopies; the plan of a region that
is not the primary) also waits for each Secret, a volume that is not
optional, however late it lands (SEC-341).

Settings, under .Values.openova.secrets (all optional):
  openbaoAddress   default the listener of the stage, openova.openbao.address (SEC-330)
  openbaoNamespace default openbao (the peers: openbao-<peer>.<ns>.svc)
  birthImage       default harbor.openova.io/proxy-dockerhub/curlimages/curl:8.10.1
  birthReaders     default [] (SEC-224): this region's bp-openbao
                   birthReaders, [{namespace, readers: ["<ns>/<name>"]}];
                   read only where a region writes readers of a value it
                   received (above)
*/ -}}
{{- define "openova.generatedSecrets" -}}
{{- $ctx := .ctx -}}
{{- $ns := include "openova.secretsNamespace" (dict "in" . "ctx" $ctx) -}}
{{- $s := ($ctx.Values.openova | default dict).secrets | default dict -}}
{{- $addr := $s.openbaoAddress | default (include "openova.openbao.address" $ctx) -}}
{{- $baoNs := $s.openbaoNamespace | default "openbao" -}}
{{- $image := $s.birthImage | default "harbor.openova.io/proxy-dockerhub/curlimages/curl:8.10.1" -}}
{{- $peers := .peers | default list -}}
{{- if not (kindIs "slice" $peers) }}{{ fail "openova.generatedSecrets: peers must be a list of region ids" }}{{ end -}}
{{- range $peers }}{{ if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (toString .)) }}{{ fail (printf "openova.generatedSecrets: peer %q is not a region id" (toString .)) }}{{ end }}{{ end -}}
{{- $primary := .primary -}}
{{- if and $peers (not (kindIs "bool" $primary)) }}{{ fail "openova.generatedSecrets: primary must be true or false when peers is not empty" }}{{ end -}}
{{- $self := .self | default ((($ctx.Values.openova | default dict).topology | default dict).self | default "") -}}
{{- /* SEC-341: no Job of this call logs in at a peer. */ -}}
{{- $push := false -}}
{{- if and (hasKey . "pushToPeers") (not (kindIs "invalid" .pushToPeers)) -}}
{{- if not (kindIs "bool" .pushToPeers) }}{{ fail "openova.generatedSecrets: pushToPeers must be true or false" }}{{ end -}}
{{- $push = .pushToPeers -}}
{{- end -}}
{{- $plan := list -}}
{{- $seeds := list -}}
{{- $splan := list -}}
{{- $sseeds := list -}}
{{- $sreaders := false -}}
{{- $readerPaths := dict -}}
{{- $copies := list -}}
{{- $scopies := list -}}
{{- $bReaders := $s.birthReaders | default list -}}
{{- if not (kindIs "slice" $bReaders) }}{{ fail "openova.generatedSecrets: openova.secrets.birthReaders must be the list of bp-openbao birthReaders" }}{{ end -}}
{{- /* The values of this call: an onlyWithPeers value is none of them without peers. */ -}}
{{- $all := dict -}}
{{- range $n, $sp := (.secrets | default dict) -}}
{{- $only := false -}}
{{- if kindIs "map" $sp }}{{ if hasKey $sp "onlyWithPeers" -}}
{{- if not (kindIs "bool" $sp.onlyWithPeers) }}{{ fail (printf "openova.generatedSecrets: generatedSecrets.%s: onlyWithPeers must be true or false" $n) }}{{ end -}}
{{- $only = $sp.onlyWithPeers -}}
{{- end }}{{ end -}}
{{- if or $peers (not $only) }}{{ $_ := set $all $n $sp }}{{ end -}}
{{- end -}}
{{- /* SEC-219: each value that another synced value joins, and that value. */ -}}
{{- $joined := dict -}}
{{- range $n, $sp := $all }}{{ if kindIs "map" $sp }}{{ if and (eq (toString $sp.delivery) "synced") (kindIs "slice" $sp.join) }}{{ range $sp.join }}{{ if ne (toString .) $n }}{{ $_ := set $joined (toString .) $n }}{{ end }}{{ end }}{{ end }}{{ end }}{{ end -}}
{{- $copyNames := dict -}}
{{- range $name, $spec := $all -}}
{{- $spec = $spec | default dict -}}
{{- $where := printf "openova.generatedSecrets: generatedSecrets.%s" $name -}}
{{- if not (regexMatch "^[a-z0-9-]+$" $name) }}{{ fail (printf "%s: the name must match [a-z0-9-]+" $where) }}{{ end -}}
{{- /* SEC-264: the value's name in its objects and paths ($vname). */ -}}
{{- $vname := include "openova.secretsReleaseName" (dict "spec" $spec "name" $name "ctx" $ctx "where" $where) -}}
{{- if and (ne $vname $name) (hasKey $all $vname) }}{{ fail (printf "%s: the per-release name %q is the name of a value of this chart" $where $vname) }}{{ end -}}
{{- $delivery := $spec.delivery | default "" -}}
{{- if eq $delivery "" }}{{ fail (printf "%s: delivery is required (mounted or synced)" $where) }}{{ end -}}
{{- if not (has $delivery (list "mounted" "synced")) }}{{ fail (printf "%s: delivery %q is neither mounted nor synced" $where $delivery) }}{{ end -}}
{{- if not (hasKey $spec "epoch") }}{{ fail (printf "%s: epoch is required" $where) }}{{ end -}}
{{- $epoch := int $spec.epoch -}}
{{- if lt $epoch 1 }}{{ fail (printf "%s: epoch must be 1 or more" $where) }}{{ end -}}
{{- $len := int ($spec.length | default 32) -}}
{{- $sym := int ($spec.symbols | default 0) -}}
{{- if or (lt $len 1) (lt $sym 0) (gt $sym $len) }}{{ fail (printf "%s: length must be 1 or more and symbols between 0 and length" $where) }}{{ end -}}
{{- $shared := true -}}
{{- if hasKey $spec "sharedAcrossRegions" }}{{ $shared = $spec.sharedAcrossRegions }}{{ end -}}
{{- $waits := and $shared $peers (not $primary) -}}
{{- $toPeers := false -}}
{{- if and $shared $peers $primary }}{{ $toPeers = true }}{{ end -}}
{{- /* The reach of this value's plan lines: a Job writes the peers too (all) unless pushToPeers. */ -}}
{{- $reach := ternary "all" "self" (and $toPeers (not $push)) -}}
{{- $reg := $spec.registerId | default "" -}}
{{- $mc := $spec.mountedCopies | default list -}}
{{- /* SEC-226, SEC-254: the Secret of the value's namespace that holds it today. */ -}}
{{- $src := "-" -}}
{{- if hasKey $spec "seedFrom" -}}
{{- $sf := $spec.seedFrom -}}
{{- if not (kindIs "map" $sf) }}{{ fail (printf "%s: seedFrom must be a map of name and key" $where) }}{{ end -}}
{{- range $f, $_ := $sf }}{{ if not (has $f (list "name" "key")) }}{{ fail (printf "%s: seedFrom field %q is none of name and key" $where $f) }}{{ end }}{{ end -}}
{{- if or (not (kindIs "string" $sf.name)) (gt (len (toString $sf.name)) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" (toString $sf.name))) }}{{ fail (printf "%s: seedFrom.name must be the name of a Secret of namespace %s" $where $ns) }}{{ end -}}
{{- if or (not (kindIs "string" $sf.key)) (gt (len (toString $sf.key)) 253) (not (regexMatch "^[-._a-zA-Z0-9]+$" (toString $sf.key))) }}{{ fail (printf "%s: seedFrom.key must be a Secret key ([-._a-zA-Z0-9]+)" $where) }}{{ end -}}
{{- $src = printf "seed:%s/%s" $sf.name $sf.key -}}
{{- end -}}
{{- if eq $delivery "mounted" -}}
{{- if ne $reg "" }}{{ fail (printf "%s: registerId is only for delivery synced" $where) }}{{ end -}}
{{- if $mc }}{{ fail (printf "%s: mountedCopies is only for delivery synced" $where) }}{{ end -}}
{{- range list "template" "copies" "join" "source" "writer" "readers" }}{{ if hasKey $spec . }}{{ fail (printf "%s: %s is only for delivery synced" $where .) }}{{ end }}{{ end -}}
{{- $key := "password" -}}
{{- if hasKey $spec "key" -}}
{{- if not (regexMatch "^[A-Za-z0-9][-._A-Za-z0-9]*$" (toString $spec.key)) }}{{ fail (printf "%s: key %q must match [A-Za-z0-9][-._A-Za-z0-9]*" $where (toString $spec.key)) }}{{ end -}}
{{- $key = toString $spec.key -}}
{{- end -}}
{{- $ph := false -}}
{{- if hasKey $spec "placeholder" -}}
{{- if not (kindIs "bool" $spec.placeholder) }}{{ fail (printf "%s: placeholder must be true or false" $where) }}{{ end -}}
{{- $ph = $spec.placeholder -}}
{{- end -}}
{{- if and $ph (or (hasKey $spec "length") (hasKey $spec "symbols")) }}{{ fail (printf "%s: a placeholder is empty: it takes no length or symbols" $where) }}{{ end -}}
{{- if and $ph (ne $src "-") }}{{ fail (printf "%s: a placeholder is empty: it takes no seedFrom" $where) }}{{ end -}}
{{- $scope := $spec.scope | default "sa" -}}
{{- if not (has $scope (list "sa" "shared")) }}{{ fail (printf "%s: scope %q is neither sa nor shared" $where $scope) }}{{ end -}}
{{- $path := printf "%s/shared/%s/e%d" $ns $vname $epoch -}}
{{- if eq $scope "sa" -}}
{{- $sa := $spec.serviceAccount | default "" -}}
{{- if eq $sa "" }}{{ fail (printf "%s: serviceAccount is required for scope sa" $where) }}{{ end -}}
{{- $path = printf "%s/sa/%s/%s/e%d" $ns $sa $vname $epoch -}}
{{- end -}}
{{- /* SEC-664: the one other workload that reads the value has its name in the path (policy workload). */ -}}
{{- if hasKey $spec "for" -}}
{{- $for := index $spec "for" -}}
{{- if ne $scope "sa" }}{{ fail (printf "%s: for is only for scope sa" $where) }}{{ end -}}
{{- if not (kindIs "map" $for) }}{{ fail (printf "%s: for must be a map of namespace and serviceAccount" $where) }}{{ end -}}
{{- range $f, $_ := $for }}{{ if not (has $f (list "namespace" "serviceAccount")) }}{{ fail (printf "%s: for field %q is none of namespace and serviceAccount" $where $f) }}{{ end }}{{ end -}}
{{- range $f := list "namespace" "serviceAccount" }}{{ if not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" (toString (index $for $f))) }}{{ fail (printf "%s: for.%s must be the name of the reader's %s" $where $f $f) }}{{ end }}{{ end -}}
{{- $path = printf "%s/sa/%s/for/%s/%s/%s/e%d" $ns $spec.serviceAccount $for.namespace $for.serviceAccount $vname $epoch -}}
{{- end -}}
{{- if not $waits -}}
{{- $line := printf "%s %d %d %s %s" $path $len $sym $src $reach -}}
{{- if $ph }}{{ $line = printf "%s 0 0 empty %s" $path $reach }}{{ end -}}
{{- if ne $key "password" }}{{ $line = printf "%s %s" $line $key }}{{ end -}}
{{- $plan = append $plan $line -}}
{{- if ne $src "-" }}{{ $seeds = append $seeds $spec.seedFrom.name }}{{ end -}}
{{- end -}}
{{- else -}}
{{- if hasKey $spec "for" }}{{ fail (printf "%s: for is only for delivery mounted" $where) }}{{ end -}}
{{- if or (hasKey $spec "key") (hasKey $spec "placeholder") }}{{ fail (printf "%s: key and placeholder are only for delivery mounted" $where) }}{{ end -}}
{{- /* SEC-228: a value given from outside is only read, never generated. */ -}}
{{- $ext := false -}}
{{- if hasKey $spec "source" -}}
{{- if not (has (toString $spec.source) (list "generated" "external")) }}{{ fail (printf "%s: source %q is neither generated nor external" $where (toString $spec.source)) }}{{ end -}}
{{- $ext = eq (toString $spec.source) "external" -}}
{{- end -}}
{{- if $ext -}}
{{- range list "length" "symbols" "sharedAcrossRegions" "mountedCopies" "seedFrom" "readers" }}{{ if hasKey $spec . }}{{ fail (printf "%s: a value given from outside (source external) is never generated or pushed here, so it takes no %s" $where .) }}{{ end }}{{ end -}}
{{- else if hasKey $spec "writer" }}{{ fail (printf "%s: writer is only for source external: a generated value is written by its PushSecret" $where) }}{{ end -}}
{{- $isJoined := hasKey $joined $name -}}
{{- if $isJoined -}}
{{- range list "registerId" "template" "copies" "join" "mountedCopies" "writer" }}{{ if hasKey $spec . }}{{ fail (printf "%s: generatedSecrets.%s joins this value, so it renders no Secret of its own and takes no %s" $where (index $joined $name) .) }}{{ end }}{{ end -}}
{{- else if eq $reg "" }}{{ fail (printf "%s: registerId is required for delivery synced" $where) }}{{ end -}}
{{- $writer := "" -}}
{{- if and $ext (not $isJoined) -}}
{{- if or (not (kindIs "string" $spec.writer)) (not (regexMatch "^[ -~]+$" (toString $spec.writer))) (eq (trim (toString $spec.writer)) "") }}{{ fail (printf "%s: writer is required for source external: who writes openova/apps/%s/%s/e%d (printable text)" $where $ns $vname $epoch) }}{{ end -}}
{{- $writer = $spec.writer -}}
{{- end -}}
{{- $tpl := index $spec "template" -}}
{{- if hasKey $spec "template" }}{{ include "openova.secretsCheckTemplate" (dict "t" $tpl "where" $where) }}{{ end -}}
{{- if and $mc (kindIs "map" $tpl) -}}
{{- if hasKey $tpl "data" -}}
{{- if ne (toString (index $tpl.data "password")) "{{ .password }}" }}{{ fail (printf "%s: mountedCopies reads key password of Secret %s, so template data must hold password: \"{{ .password }}\"" $where $vname) }}{{ end -}}
{{- end -}}
{{- end -}}
{{- $cps := index $spec "copies" | default list -}}
{{- $cout := list -}}
{{- if not (kindIs "slice" $cps) }}{{ fail (printf "%s: copies must be a list" $where) }}{{ end -}}
{{- range $i, $c := $cps -}}
{{- $cw := printf "%s: copies[%d]" $where $i -}}
{{- if not (kindIs "map" $c) }}{{ fail (printf "%s must be a map of name, namespace and template" $cw) }}{{ end -}}
{{- range $f, $_ := $c }}{{ if not (has $f (list "name" "namespace" "template")) }}{{ fail (printf "%s: field %q is none of name, namespace and template" $cw $f) }}{{ end }}{{ end -}}
{{- if not (kindIs "string" $c.name) }}{{ fail (printf "%s: name is required, a Secret name" $cw) }}{{ end -}}
{{- if or (gt (len $c.name) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" $c.name)) }}{{ fail (printf "%s: name %q is not a Secret name" $cw $c.name) }}{{ end -}}
{{- if hasKey $all $c.name }}{{ fail (printf "%s: name %q is the name of a value of this chart" $cw $c.name) }}{{ end -}}
{{- if hasKey $copyNames $c.name }}{{ fail (printf "%s: name %q is already a copy of generatedSecrets.%s" $cw $c.name (index $copyNames $c.name)) }}{{ end -}}
{{- $_ := set $copyNames $c.name $name -}}
{{- if hasKey $c "namespace" }}{{ if not (kindIs "invalid" $c.namespace) }}{{ if ne (toString $c.namespace) $ns }}{{ fail (printf "%s: namespace %q is not the value's namespace %q. A copy stays in its value's namespace; a value read in another namespace is written through by its producer (SEC-225)" $cw (toString $c.namespace) $ns) }}{{ end }}{{ end }}{{ end -}}
{{- if hasKey $c "template" }}{{ include "openova.secretsCheckTemplate" (dict "t" (index $c "template") "where" $cw) }}{{ end -}}
{{- $cout = append $cout (dict "name" (include "openova.secretsReleaseName" (dict "spec" $spec "name" $c.name "ctx" $ctx "where" $cw)) "template" (index $c "template")) -}}
{{- end -}}
{{- $entries := list (dict "secretKey" "password" "key" (printf "openova/apps/%s/%s/e%d" $ns $vname $epoch)) -}}
{{- if hasKey $spec "join" -}}
{{- if not (kindIs "slice" $spec.join) }}{{ fail (printf "%s: join must be a list of value names" $where) }}{{ end -}}
{{- $jseen := dict -}}
{{- range $spec.join -}}
{{- $j := toString . -}}
{{- if eq $j $name }}{{ fail (printf "%s: a value does not join itself" $where) }}{{ end -}}
{{- if eq $j "password" }}{{ fail (printf "%s: join names password, the key of the value itself" $where) }}{{ end -}}
{{- if hasKey $jseen $j }}{{ fail (printf "%s: join names %q twice" $where $j) }}{{ end -}}
{{- $_ := set $jseen $j true -}}
{{- $js := index $all $j -}}
{{- $jd := "" -}}
{{- if kindIs "map" $js }}{{ $jd = toString (index $js "delivery") }}{{ end -}}
{{- if ne $jd "synced" }}{{ fail (printf "%s: join names %q, which is not a synced value of this chart" $where $j) }}{{ end -}}
{{- if ne (eq (toString (index $js "source")) "external") $ext }}{{ fail (printf "%s: join names %q, whose source is not this value's: the values of one Secret have one source and one writer" $where $j) }}{{ end -}}
{{- $jname := include "openova.secretsReleaseName" (dict "spec" $js "name" $j "ctx" $ctx "where" (printf "openova.generatedSecrets: generatedSecrets.%s" $j)) -}}
{{- $entries = append $entries (dict "secretKey" $j "key" (printf "openova/apps/%s/%s/e%d" $ns $jname (int (index $js "epoch")))) -}}
{{- end -}}
{{- end -}}
{{- /* SEC-254: a seeded value is written by the seed Job alone. */ -}}
{{- $seeded := ne $src "-" -}}
{{- if and $seeded (not $waits) -}}
{{- $splan = append $splan (printf "openova/apps/%s/%s/e%d %d %d %s %s" $ns $vname $epoch $len $sym $src $reach) -}}
{{- $sseeds = append $sseeds $spec.seedFrom.name -}}
{{- end -}}
{{- /* SEC-341: a shared seeded value of pushToPeers goes to the peers from its own Secret. */ -}}
{{- $pushed := and $push $seeded $shared -}}
{{- $recvEpoch := 0 -}}
{{- /* A plain value the regions share is born in the primary's own store alone and goes to the peers from there. */ -}}
{{- $equal := and $shared (gt (len $peers) 0) (not $ext) (not $seeded) -}}
{{- $sent := printf "password-e%d" $epoch -}}
{{- if $equal -}}
{{- if $isJoined }}{{ fail (printf "%s: generatedSecrets.%s joins this shared value, which goes to the peers from a Secret of its own: no value joins it" $where (index $joined $name)) }}{{ end -}}
{{- $recvEpoch = $epoch -}}
{{- end -}}
{{- /* SEC-225: each reader in another namespace; the seed Job writes the value there too. */ -}}
{{- if hasKey $spec "readers" -}}
{{- /* SEC-224: a region that waits for a pushed value writes its readers from the value it received. */ -}}
{{- $recv := "" -}}
{{- $bpaths := list -}}
{{- if and $waits $pushed -}}
{{- range $bReaders }}{{ if kindIs "map" . }}{{ if eq (toString .namespace) $ns }}{{ $bpaths = .readers | default list }}{{ end }}{{ end }}{{ end -}}
{{- $recv = printf "copy-%d" (len $scopies) -}}
{{- $recvEpoch = $epoch -}}
{{- $scopies = append $scopies (dict "volume" $recv "secret" $vname "all" true) -}}
{{- $splan = append $splan (printf "openova/apps/%s/%s/e%d 0 0 received:/etc/secrets-birth/%s/password self" $ns $vname $epoch $recv) -}}
{{- end -}}
{{- if not $seeded }}{{ fail (printf "%s: readers is only for a seeded value (seedFrom): its seed Job, the value's one writer, writes it through to each reader" $where) }}{{ end -}}
{{- if ne $vname $name }}{{ fail (printf "%s: readers is not for a per-release value (perRelease): a reader's path has one value, and each release would write its own there" $where) }}{{ end -}}
{{- $rds := $spec.readers -}}
{{- if or (not (kindIs "slice" $rds)) (eq (len $rds) 0) }}{{ fail (printf "%s: readers must be a list of namespace, name, keys and chart" $where) }}{{ end -}}
{{- range $i, $rd := $rds -}}
{{- $rw := printf "%s: readers[%d]" $where $i -}}
{{- if not (kindIs "map" $rd) }}{{ fail (printf "%s must be a map of namespace, name, keys and chart" $rw) }}{{ end -}}
{{- range $f, $_ := $rd }}{{ if not (has $f (list "namespace" "name" "keys" "chart")) }}{{ fail (printf "%s: field %q is none of namespace, name, keys and chart" $rw $f) }}{{ end }}{{ end -}}
{{- if or (not (kindIs "string" $rd.namespace)) (gt (len (toString $rd.namespace)) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (toString $rd.namespace))) }}{{ fail (printf "%s: namespace must be a namespace name, the reader's" $rw) }}{{ end -}}
{{- if eq $rd.namespace $ns }}{{ fail (printf "%s: namespace %q is the value's own: a reader there reads Secret %s or a copy (SEC-219)" $rw $ns $name) }}{{ end -}}
{{- if or (not (kindIs "string" $rd.name)) (not (regexMatch "^[a-z0-9-]+$" (toString $rd.name))) }}{{ fail (printf "%s: name must be the reader's Secret, the name of its value there ([a-z0-9-]+)" $rw) }}{{ end -}}
{{- if or (not (kindIs "slice" $rd.keys)) (eq (len ($rd.keys | default list)) 0) }}{{ fail (printf "%s: keys must be the list of the reader's Secret keys" $rw) }}{{ end -}}
{{- range $rd.keys }}{{ if or (not (kindIs "string" .)) (not (regexMatch "^[-._a-zA-Z0-9]+$" (toString .))) }}{{ fail (printf "%s: key %q is not a Secret key ([-._a-zA-Z0-9]+)" $rw (toString .)) }}{{ end }}{{ end -}}
{{- if ne (len $rd.keys) (len (uniq $rd.keys)) }}{{ fail (printf "%s: keys names a key twice" $rw) }}{{ end -}}
{{- if or (not (kindIs "string" $rd.chart)) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (toString $rd.chart))) }}{{ fail (printf "%s: chart must be the name of the reader's chart" $rw) }}{{ end -}}
{{- $rp := printf "%s/%s" $rd.namespace $rd.name -}}
{{- if hasKey $readerPaths $rp }}{{ fail (printf "%s: %s is already a reader of generatedSecrets.%s: a reader's path has one value" $rw $rp (index $readerPaths $rp)) }}{{ end -}}
{{- $_ := set $readerPaths $rp $name -}}
{{- if not $waits -}}
{{- $splan = append $splan (printf "openova/apps/%s/e%d 0 0 reader:%s:%s %s" $rp $epoch $rd.chart (join "," $rd.keys) $reach) -}}
{{- $sreaders = true -}}
{{- else if $recv -}}
{{- if not (has $rp $bpaths) }}{{ fail (printf "%s: this region writes %s from the value it received as role secrets-birth-readers-%s, so openova.secrets.birthReaders (bp-openbao birthReaders of this region) needs the entry {namespace: %s, readers: [..., %s]}" $rw $rp $ns $ns $rp) }}{{ end -}}
{{- $splan = append $splan (printf "openova/apps/%s/e%d 0 0 reader:%s:%s self" $rp $epoch $rd.chart (join "," $rd.keys)) -}}
{{- $sreaders = true -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $pushed -}}
{{- if $isJoined }}{{ fail (printf "%s: generatedSecrets.%s joins this shared seeded value of pushToPeers, which goes to the peers from a Secret of its own: no value joins it" $where (index $joined $name)) }}{{ end -}}
{{- if kindIs "map" $tpl }}{{ if hasKey $tpl "data" }}{{ if ne (toString (index $tpl.data "password")) "{{ .password }}" }}{{ fail (printf "%s: pushToPeers pushes key password of Secret %s, so template data must hold password: \"{{ .password }}\"" $where $vname) }}{{ end }}{{ end }}{{ end -}}
{{- end -}}
{{- if and $pushed $toPeers }}
---
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: {{ printf "%s-e%d" $vname $epoch }}
  namespace: {{ $ns | quote }}
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  refreshInterval: 1h
  updatePolicy: IfNotExists
  deletionPolicy: None
  secretStoreRefs:
{{- range $peers }}
    - kind: ClusterSecretStore
      name: {{ printf "vault-%s" . }}
{{- end }}
  selector:
    secret:
      name: {{ $vname }}
  data:
    - match:
        secretKey: password
        remoteRef:
          remoteKey: {{ printf "openova/apps/%s/%s/e%d" $ns $vname $epoch }}
          property: password
{{- end }}
{{- if and (not $waits) (not $ext) (not $seeded) }}
---
apiVersion: generators.external-secrets.io/v1alpha1
kind: Password
metadata:
  name: {{ printf "%s-e%d" $vname $epoch }}
  namespace: {{ $ns | quote }}
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  length: {{ $len }}
  digits: 6
  symbols: {{ $sym }}
  noUpper: false
  allowRepeat: true
---
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: {{ printf "%s-e%d" $vname $epoch }}
  namespace: {{ $ns | quote }}
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  refreshInterval: 1h
  updatePolicy: IfNotExists
  deletionPolicy: None
  secretStoreRefs:
    - kind: SecretStore
      name: openbao
  selector:
    generatorRef:
      apiVersion: generators.external-secrets.io/v1alpha1
      kind: Password
      name: {{ printf "%s-e%d" $vname $epoch }}
  data:
    - match:
        secretKey: password
        remoteRef:
          remoteKey: {{ printf "openova/apps/%s/%s/e%d" $ns $vname $epoch }}
          property: password
{{- if $toPeers }}
---
apiVersion: external-secrets.io/v1alpha1
kind: PushSecret
metadata:
  name: {{ printf "%s-e%d-peers" $vname $epoch }}
  namespace: {{ $ns | quote }}
  labels:
    secrets.openova.io/library: secrets-lib
spec:
  refreshInterval: 1h
  updatePolicy: Replace
  deletionPolicy: None
  secretStoreRefs:
{{- range $peers }}
    - kind: ClusterSecretStore
      name: {{ printf "vault-%s" . }}
{{- end }}
  selector:
    secret:
      name: {{ $vname }}
  data:
    - match:
        secretKey: {{ $sent }}
        remoteRef:
          remoteKey: {{ printf "openova/apps/%s/%s/e%d" $ns $vname $epoch }}
          property: password
{{- end }}
{{- end }}
{{- if $recvEpoch -}}
{{- /* SEC-224: the Secret of a value the regions share holds the epoch of its value, beside it. */ -}}
{{- $tpl = deepCopy (ternary $tpl dict (kindIs "map" $tpl)) -}}
{{- $td := deepCopy (index $tpl "data" | default dict) -}}
{{- if hasKey $td "epoch" }}{{ fail (printf "%s: template data key epoch is the epoch this region received the value at, written beside it by the library" $where) }}{{ end -}}
{{- if eq (len $td) 0 }}{{ range $entries }}{{ $_ := set $td .secretKey (printf "{{ index . %q }}" .secretKey) }}{{ end }}{{ end -}}
{{- $_ := set $td "password" "{{ .password }}" -}}
{{- $_ := set $td "epoch" (toString $epoch) -}}
{{- if and $equal $toPeers }}{{ $_ := set $td $sent "{{ .password }}" }}{{ end -}}
{{- $_ := set $tpl "data" $td -}}
{{- end -}}
{{- if not $isJoined }}
{{- include "openova.secretsExternalSecret" (dict "name" $vname "ns" $ns "reg" $reg "writer" $writer "tpl" $tpl "entries" $entries "epoch" $recvEpoch) }}
{{- range $cout }}
{{- include "openova.secretsExternalSecret" (dict "name" (quote .name) "ns" $ns "reg" $reg "writer" $writer "tpl" .template "entries" $entries) }}
{{- end }}
{{- end }}
{{- range $mc -}}
{{- $csa := (. | default dict).serviceAccount | default "" -}}
{{- if eq $csa "" }}{{ fail (printf "%s: every mountedCopies entry needs a serviceAccount" $where) }}{{ end -}}
{{- $vol := printf "copy-%d" (len $copies) -}}
{{- /* SEC-224: a copy of a value received here is taken only at its epoch (source epoch:<file>, birth.sh step 0). */ -}}
{{- $copies = append $copies (dict "volume" $vol "secret" $vname "all" (gt $recvEpoch 0)) -}}
{{- $plan = append $plan (printf "%s/sa/%s/%s/e%d 0 0 %s/etc/secrets-birth/%s/password self" $ns $csa $vname $epoch (ternary "epoch:" "" (gt $recvEpoch 0)) $vol) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if or $plan $splan -}}
{{- $seeds = $seeds | uniq | sortAlpha -}}
{{- $roleSeeds := concat $seeds $sseeds | uniq | sortAlpha -}}
{{- /* The birth identity, per release: two releases in one namespace each own theirs. */ -}}
{{- $sa := include "openova.secretsReleaseName" (dict "spec" (dict "perRelease" true) "name" "secrets-birth" "ctx" $ctx "where" "openova.generatedSecrets: ServiceAccount <release>-secrets-birth") }}
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ $sa }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: secrets-birth
    app.kubernetes.io/instance: {{ $ctx.Release.Name | quote }}
    secrets.openova.io/library: secrets-lib
automountServiceAccountToken: false
{{- if $roleSeeds }}
{{- $seedRole := include "openova.secretsReleaseName" (dict "spec" (dict "perRelease" true) "name" "secrets-birth-seed" "ctx" $ctx "where" "openova.generatedSecrets: Role <release>-secrets-birth-seed") }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: {{ $seedRole }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: secrets-birth
    app.kubernetes.io/instance: {{ $ctx.Release.Name | quote }}
    secrets.openova.io/library: secrets-lib
rules:
  - apiGroups: [""]
    resources: [secrets]
    resourceNames: {{ toJson $roleSeeds }}
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ $seedRole }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: secrets-birth
    app.kubernetes.io/instance: {{ $ctx.Release.Name | quote }}
    secrets.openova.io/library: secrets-lib
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: {{ $seedRole }}
subjects:
  - kind: ServiceAccount
    name: {{ $sa }}
    namespace: {{ $ns | quote }}
{{- end }}
{{- $job := dict "ns" $ns "image" $image "addr" $addr "self" $self "peers" $peers "baoNs" $baoNs "sa" $sa "release" $ctx.Release.Name "stage" (include "openova.openbao.listenerStage" $ctx) "trust" (printf "%s-openbao-ca" $sa) }}
{{- if or $plan $splan }}{{ include "openova.openbao.listenerTrust" (dict "name" (printf "%s-openbao-ca" $sa) "namespace" $ns "instance" $ctx.Release.Name) }}{{ end }}
{{- if $plan }}
{{- include "openova.secretsBirthJob" (merge (dict "prefix" "secrets-birth" "mount" "mounted" "plan" $plan "readsApi" (gt (len $seeds) 0) "copies" $copies) $job) }}
{{- end }}
{{- if $splan }}
{{- include "openova.secretsBirthJob" (merge (dict "prefix" "secrets-seed" "mount" "secret" "plan" $splan "readsApi" (gt (len $sseeds) 0) "readers" $sreaders "copies" $scopies) $job) }}
{{- end }}
{{- end -}}
{{- end -}}

{{- /*
openova.secretsBirthJob (SEC-254) — the plan ConfigMap and the Job of one
plan of openova.generatedSecrets, both named <release>-<prefix>-<hash>:
secrets-birth (mount mounted/, the tier B values and mountedCopies) or
secrets-seed (mount secret/, the seeded synced values). Input: dict "prefix",
"release" (its name), "mount", "plan" (its lines), "readsApi" (the plan has a seed), "readers"
(SEC-225: the plan has a reader line; the Job then logs in as role
secrets-birth-readers-<ns>), "copies" (the Secret volumes, each volume and
secret), "ns", "image", "addr", "self", "peers", "baoNs" and "sa" (the
release's ServiceAccount <release>-secrets-birth, which the Job runs as and
its hash covers). A plan without a reader line renders as before SEC-225, and
one without a line of source received:<file> or epoch:<file> (SEC-224: the
value the primary pushed to this region, or a copy of it, from its Secret
volume) as before SEC-224. No Job has
an activeDeadlineSeconds: each waits for its store to bind its
ServiceAccount, a plan of copies alone also for its Secrets (SEC-341), and a
plan with a value that reaches the peers also for each peer's store.
*/ -}}
{{- define "openova.secretsBirthJob" -}}
{{- $ns := .ns -}}{{- $image := .image -}}{{- $addr := .addr -}}{{- $self := .self -}}{{- $baoNs := .baoNs -}}{{- $sa := .sa -}}{{- $stage := .stage -}}
{{- $plan := .plan -}}{{- $copies := .copies -}}{{- $seeds := .readsApi -}}
{{- $peerList := list -}}
{{- $anyAll := false -}}
{{- range $plan }}{{ if eq (index (splitList " " .) 4) "all" }}{{ $anyAll = true }}{{ end }}{{ end -}}
{{- if $anyAll -}}
{{- if eq (toString $self) "" }}{{ fail "openova.generatedSecrets: self (or openova.topology.self) is required when a shared value goes to the peers" }}{{ end -}}
{{- range .peers }}{{ $peerList = append $peerList (printf "%s=%s" . (include "openova.openbao.listenerAddress" (dict "stage" $stage "host" (printf "openbao-%s.%s.svc.cluster.local" . $baoNs)))) }}{{ end -}}
{{- end -}}
{{- /* SEC-341: a plan that only copies Secrets (each source a file) waits for them with no deadline. */ -}}
{{- $copyOnly := true -}}
{{- range $plan }}{{ if not (hasPrefix "/" (index (splitList " " .) 3)) }}{{ $copyOnly = false }}{{ end }}{{ end -}}
{{- /* SEC-224: a plan with a value the primary pushed here, or a copy of it (source received:<file> or epoch:<file>). */ -}}
{{- $recvd := false -}}
{{- range $plan }}{{ if regexMatch "^(received|epoch):" (index (splitList " " .) 3) }}{{ $recvd = true }}{{ end }}{{ end -}}
{{- $planText := printf "%s\n" (join "\n" $plan) -}}
{{- $script := include "openova.birthScript" (dict "readsApi" .readsApi "readers" .readers "received" $recvd "peers" (gt (len $peerList) 0)) -}}
{{- $hash := sha256sum (printf "%s|%s|%s|%s|%s|%s" $planText $script $image (join " " $peerList) $addr $sa) | trunc 10 -}}
{{- /* The release comes first, so a product finds its own Job; 38 + 25 characters
     are the 63 a Job name may have, and the hash covers the whole account name,
     so two releases whose names are cut to the same 38 stay apart. */}}
{{- $jobName := printf "%s-%s-%s" (.release | trunc 38 | trimSuffix "-") .prefix $hash }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ $jobName }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: secrets-birth
    app.kubernetes.io/instance: {{ .release | quote }}
    secrets.openova.io/library: secrets-lib
data:
{{- if $recvd }}
  # <path under {{ .mount }}/> <length> <symbols> <source: - = new random value | empty = placeholder | seed:<Secret>/<key> = that key of that Secret, a new random value only when the Secret does not exist | received:<file> = the value the primary pushed to this path, read from its Secret and never written here | epoch:<file> = that file, once the file epoch beside it holds the epoch of the path | reader:<chart>:<keys> = the value of the line before, for a reader in another namespace (after a received line written where absent, never generated) | file> <reach: all | self> [<key>, default password]
{{- else if .readers }}
  # <path under {{ .mount }}/> <length> <symbols> <source: - = new random value | empty = placeholder | seed:<Secret>/<key> = that key of that Secret, a new random value only when the Secret does not exist | reader:<chart>:<keys> = the value of the line before, for a reader in another namespace | file> <reach: all | self> [<key>, default password]
{{- else if $seeds }}
  # <path under {{ .mount }}/> <length> <symbols> <source: - = new random value | empty = placeholder | seed:<Secret>/<key> = that key of that Secret, a new random value only when the Secret does not exist | file> <reach: all | self> [<key>, default password]
{{- else }}
  # <path under {{ .mount }}/> <length> <symbols> <source: - = new random value | empty = placeholder | file> <reach: all | self> [<key>, default password]
{{- end }}
  plan: |
{{ join "\n" $plan | indent 4 }}
  birth.sh: |
{{ $script | indent 4 }}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: {{ $jobName }}
  namespace: {{ $ns | quote }}
  labels:
    app.kubernetes.io/name: secrets-birth
    app.kubernetes.io/instance: {{ .release | quote }}
    secrets.openova.io/library: secrets-lib
spec:
  backoffLimit: 6
{{- if $recvd }}
  # No deadline: its Pod waits for the Secret of each value pushed here (a
  # volume that is not optional), for that Secret to hold the epoch of the
  # value's path (birth.sh step 0) and for this region's store to bind its
  # ServiceAccount (birth.sh step 1) however late, and writes nothing before.
{{- else if $copyOnly }}
  # No deadline: this Job only copies Secrets into mounted/, and its Pod
  # waits for each (a volume that is not optional) however late it lands.
{{- else if $peerList }}
  # No deadline: its Pod waits for this region's store to bind its
  # ServiceAccount and for the store of each peer region to answer and to
  # trust this region (birth.sh step 1) however late, logs on every try what
  # it waits for, and writes nothing before.
{{- else }}
  # No deadline: its Pod waits for this region's store to bind its
  # ServiceAccount (birth.sh step 1) however late, and writes nothing before.
{{- end }}
  # Exit 3: something was written and the run failed after it. A retry could
  # write a second value; the Job ends and the epoch is raised instead.
  podFailurePolicy:
    rules:
      - action: FailJob
        onExitCodes:
          containerName: birth
          operator: In
          values: [3]
  template:
    metadata:
      # No instance label here: a policy or Service of the product that selects
      # on the instance alone would take this Pod for one of its own.
      labels:
        app.kubernetes.io/name: secrets-birth
        secrets.openova.io/library: secrets-lib
    spec:
      restartPolicy: Never
      serviceAccountName: {{ $sa }}
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 100
        runAsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: birth
          image: {{ $image | quote }}
          imagePullPolicy: IfNotPresent
          command: ["/bin/sh"]
          args: ["/etc/secrets-birth/plan/birth.sh"]
          env:
            - {name: BAO_ADDR, value: {{ $addr | quote }}}
            - {name: BAO_CACERT, value: /etc/openbao-listener/ca.crt}
            - {name: BAO_K8S_AUTH_PATH, value: kubernetes}
{{- if .readers }}
            - {name: BAO_ROLE, value: {{ printf "secrets-birth-readers-%s" $ns | quote }}}
{{- else }}
            - {name: BAO_ROLE, value: secrets-birth}
{{- end }}
            - {name: JWT_FILE, value: /var/run/secrets/openova-birth/jwt}
            - {name: SELF_REGION, value: {{ $self | toString | quote }}}
            - {name: PEERS, value: {{ join " " $peerList | quote }}}
            - {name: PEER_ROLE, value: {{ printf "secrets-birth-%s" $ns | quote }}}
            - {name: PEER_OIDC_ROLE, value: {{ printf "openbao-peer-birth-%s" $ns | quote }}}
            - {name: PLAN_FILE, value: /etc/secrets-birth/plan/plan}
            - {name: WORK_DIR, value: /work}
            - {name: MOUNT, value: {{ .mount }}}
{{- if $seeds }}
            - {name: KUBE_API, value: "https://kubernetes.default.svc"}
            - {name: KUBE_NAMESPACE, value: {{ $ns | quote }}}
            - {name: KUBE_DIR, value: /var/run/secrets/openova-birth-kube}
{{- end }}
          resources:
            requests:
              cpu: "10m"
              memory: "16Mi"
            limits:
              cpu: "200m"
              memory: "64Mi"
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ALL]
          volumeMounts:
            - {name: plan, mountPath: /etc/secrets-birth/plan, readOnly: true}
            - {name: jwt, mountPath: /var/run/secrets/openova-birth, readOnly: true}
            - {name: work, mountPath: /work}
            - {name: openbao-ca, mountPath: /etc/openbao-listener, readOnly: true}
{{- if $seeds }}
            - {name: kube, mountPath: /var/run/secrets/openova-birth-kube, readOnly: true}
{{- end }}
{{- range $copies }}
            - {name: {{ .volume }}, mountPath: {{ printf "/etc/secrets-birth/%s" .volume }}, readOnly: true}
{{- end }}
      volumes:
        - name: plan
          configMap:
            name: {{ $jobName }}
        - name: jwt
          projected:
            sources:
              - serviceAccountToken:
                  audience: openbao
                  expirationSeconds: 600
                  path: jwt
        - name: openbao-ca
{{- if $peerList }}
          # The listener CA of this region and of each peer (SEC-330): the
          # openbao peer job writes it, and the Pod waits until it has.
          configMap:
            name: openbao-listener-peer-ca
            items: [{key: ca.crt, path: ca.crt}]
{{- else }}
          configMap:
            name: {{ .trust }}
            items: [{key: ca.crt, path: ca.crt}]
{{- end }}
        - name: work
          emptyDir:
            medium: Memory
            sizeLimit: 1Mi
{{- if $seeds }}
        - name: kube
          projected:
            sources:
              - serviceAccountToken:
                  expirationSeconds: 600
                  path: token
              - configMap:
                  name: kube-root-ca.crt
                  items:
                    - {key: ca.crt, path: ca.crt}
{{- end }}
{{- range $copies }}
        - name: {{ .volume }}
          secret:
            secretName: {{ .secret }}
{{- if .all }}
            # Every key: the value received and the epoch it was read at.
{{- else }}
            items:
              - {key: password, path: password}
{{- end }}
{{- end }}
{{- end -}}

{{- /*
openova.secretsNamespace (SEC-217) — the namespace of a template's objects:
the input's namespace when it is given (not absent, not null), else the
release's namespace. Input: dict "in" <the template's input> "ctx" <the
chart's root context>. A given namespace must be a namespace name (a DNS
label: [a-z0-9-], at most 63 characters, a letter or digit at each end).
*/ -}}
{{- define "openova.secretsNamespace" -}}
{{- $ns := .ctx.Release.Namespace -}}
{{- if and (hasKey .in "namespace") (not (kindIs "invalid" .in.namespace)) -}}
{{- $ns = toString .in.namespace -}}
{{- if or (gt (len $ns) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $ns)) }}{{ fail (printf "openova.secrets: namespace %q is not a namespace name (a DNS label)" $ns) }}{{ end -}}
{{- end -}}
{{- $ns -}}
{{- end -}}

{{- /*
openova.secretsReleaseName (SEC-264) — the name of a value, or of a copy of
it, in its objects and store paths: <release name>-<name> when the value sets
perRelease true, else <name>. The birth identity (ServiceAccount
secrets-birth, Role and RoleBinding secrets-birth-seed) is always per
release. Input: dict "spec" (the value) "name" "ctx" "where". A perRelease that is not a boolean fails the render, and so does a
per-release name that is not at most 63 characters of [a-z0-9-] (a DNS label,
as a namespace; a Helm release name may hold 53 characters and dots). The
name becomes the value's ExternalSecret and Secret, whose writer External
Secrets 0.16.2 records as field manager
externalsecrets.external-secrets.io/<name>, which the API takes up to 128
characters.
*/ -}}
{{- define "openova.secretsReleaseName" -}}
{{- $n := .name -}}
{{- if hasKey .spec "perRelease" -}}
{{- if not (kindIs "bool" .spec.perRelease) }}{{ fail (printf "%s: perRelease must be true or false" .where) }}{{ end -}}
{{- if .spec.perRelease -}}
{{- $n = printf "%s-%s" .ctx.Release.Name .name -}}
{{- if or (gt (len $n) 63) (not (regexMatch "^[a-z0-9-]+$" $n)) }}{{ fail (printf "%s: the per-release name %q must be at most 63 characters of [a-z0-9-] (a DNS label): shorten the release's name or the value's" .where $n) }}{{ end -}}
{{- end -}}
{{- end -}}
{{- $n -}}
{{- end -}}

{{- /*
openova.secretsExternalSecret (SEC-219) — one ExternalSecret of a synced
value: the value's own target <name>, or a copy. Input: dict "name" (as it
is written), "ns", "reg" (the register id), "writer" (SEC-228: the writer of
a value given from outside; empty for a generated one), "tpl" (the template,
or absent) and "entries" (secretKey and remote key per value the Secret
carries: the value itself as password, then each joined value under its
name) and "epoch" (SEC-224: in a region that receives the pushed value, its
epoch, whose literal the template carries beside the value; else absent).
The epoch is in the spec (the remote key and the template), and annotation
force-sync carries it too, the way External Secrets documents to sync an
object at once. Without a template, a writer and an epoch the object is the
one of SEC-200, byte for byte.
*/ -}}
{{- define "openova.secretsExternalSecret" }}
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: {{ .name }}
  namespace: {{ .ns | quote }}
  labels:
    secrets.openova.io/library: secrets-lib
  annotations:
    secrets.openova.io/register-id: {{ .reg | quote }}
{{- with .writer }}
    secrets.openova.io/writer: {{ . | quote }}
{{- end }}
{{- with .epoch }}
    force-sync: {{ . | quote }}
{{- end }}
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: openbao
  target:
    name: {{ .name }}
    creationPolicy: Owner
{{- with .tpl }}
    template:
      engineVersion: v2
{{- if hasKey . "type" }}
      type: {{ .type | quote }}
{{- end }}
{{- if or .labels .annotations }}
      metadata:
{{- $t := . }}
{{- range $f := list "labels" "annotations" }}
{{- with index $t $f }}
        {{ $f }}:
{{- range $k, $v := . }}
          {{ $k | quote }}: {{ $v | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- with .data }}
      data:
{{- range $k, $v := . }}
        {{ $k | quote }}: {{ $v | quote }}
{{- end }}
{{- end }}
{{- end }}
  data:
{{- range .entries }}
    - secretKey: {{ .secretKey }}
      remoteRef:
        key: {{ .key }}
        property: password
{{- end }}
{{- end -}}

{{- /*
openova.secretsCheckTemplate (SEC-219) — fails the render on a template that
is not a map of type (a Secret type), labels, annotations and data (maps of
strings; a data key is a Secret key). Input: dict "t" "where". Renders nothing.
*/ -}}
{{- define "openova.secretsCheckTemplate" -}}
{{- $w := .where -}}
{{- if not (kindIs "map" .t) }}{{ fail (printf "%s: template must be a map of type, labels, annotations and data" $w) }}{{ end -}}
{{- range $f, $_ := .t }}{{ if not (has $f (list "type" "labels" "annotations" "data")) }}{{ fail (printf "%s: template field %q is none of type, labels, annotations and data" $w $f) }}{{ end }}{{ end -}}
{{- if hasKey .t "type" }}{{ if not (kindIs "string" .t.type) }}{{ fail (printf "%s: template type must be a Secret type (a string)" $w) }}{{ end }}{{ if not (regexMatch "^[A-Za-z0-9][-._/A-Za-z0-9]*$" .t.type) }}{{ fail (printf "%s: template type %q is not a Secret type" $w .t.type) }}{{ end }}{{ end -}}
{{- range $f := list "labels" "annotations" "data" -}}
{{- if hasKey $.t $f -}}
{{- $m := index $.t $f -}}
{{- if not (kindIs "map" $m) }}{{ fail (printf "%s: template %s must be a map of strings" $w $f) }}{{ end -}}
{{- range $k, $v := $m -}}
{{- if not (kindIs "string" $v) }}{{ fail (printf "%s: template %s %q must be a string (quote it)" $w $f $k) }}{{ end -}}
{{- if and (eq $f "data") (not (regexMatch "^[-._a-zA-Z0-9]+$" $k)) }}{{ fail (printf "%s: template data key %q must match [-._a-zA-Z0-9]+" $w $k) }}{{ end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
