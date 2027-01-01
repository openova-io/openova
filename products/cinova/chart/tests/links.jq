# The links between the objects of one render, for render.sh. Its input is the list of all objects, with the
# files of each SecretProviderClass as a list and not as text, and with the class of the cache password, which the
# instance of bp-valkey-instance brings.
#   faults     a line for everything that leads nowhere or to another thing than its own
#   outsiders  the selectors of pods that this release does not render, with the ports it calls there
#   addresses  every host:port in the settings and commands of the pods
#   services   every Service, as host:port
def at: "\(.kind)/\(.metadata.name)";
def component: "app.kubernetes.io/component";
def of: .metadata.labels[component];
def named($kind): map(select(.kind == $kind) | {key: .metadata.name, value: .}) | from_entries;
def services: .[] | select(.kind == "Service") | "\(.metadata.name):\(.spec.ports[].port)";

# Every pod: the object that makes it, its labels and its spec.
def pods: .[] | . as $o
  | (if .kind == "CronJob" then .spec.jobTemplate.spec.template elif .kind == "Pod" then . else .spec.template // empty end)
  | {from: ($o | at), kind: $o.kind, labels: .metadata.labels, spec};

# Every selector of pods, with the ports of those pods that it opens or calls. The subject of an object is the
# pods it is about; its other selectors are peers.
def peer: (.podSelector // {}) + (if .namespaceSelector then {namespace: .namespaceSelector} else {} end);
def selectors: .[] | . as $o
  | (if .kind == "Service" then {subject: true, matchLabels: .spec.selector, ports: [.spec.ports[].targetPort]}
     elif .kind == "Deployment" then .spec.selector + {subject: true, ports: []}
     elif .kind == "NetworkPolicy" then
       (.spec.podSelector + {subject: true, ports: [.spec.ingress[]?.ports[]?.port]}),
       (.spec.ingress[]?.from[]? | peer + {ports: []}),
       (.spec.egress[]? | [.ports[]?.port] as $ports | .to[]? | peer + {$ports})
     elif .kind == "CiliumNetworkPolicy" then
       (.spec.endpointSelector + {subject: true, ports: [.spec.ingress[]?.toPorts[]?.ports[]?.port]}),
       (.spec.ingress[]?.fromEndpoints[]? + {ports: []}),
       (.spec.egress[]? | [.toPorts[]?.ports[]?.port] as $ports | .toEndpoints[]? + {$ports})
     else empty end)
  | .ports |= (map(tonumber? // .) | unique)
  | . + {at: ($o | at), policy: ($o.kind | endswith("Policy")), of: ($o | of)};
def ours: (.matchLabels // {})["app.kubernetes.io/name"] == "bp-cinova";
def picks($pod): ((.matchLabels // {}) | to_entries | all($pod.labels[.key] == .value))
  and ((.matchExpressions // []) | all(.key as $key | .operator == "In" and (.values | any(. == $pod.labels[$key]))));

def selector_faults: [pods] as $pods | selectors | select(ours) | . as $s
  | [$pods[] | select(. as $pod | $s | picks($pod))] as $picked
  | (select($picked == []) | "its selector finds no pod"),
    (select(.matchLabels["app.kubernetes.io/instance"] != "cinova") | "its selector does not name the release"),
    (select(.matchLabels[component] == null and .matchExpressions == null) | "its selector names no component"),
    (.matchExpressions[]? | .key as $key | (.values - [$picked[].labels[$key]])[] | "no pod is \(.)"),
    (.ports[] as $port | $picked[] | select([.spec.containers[].ports[]? | .name, .containerPort] | any(. == $port) | not)
      | "\(.from) has no port \($port)"),
    (select(.subject) | $picked[] | select(.labels[component] != $s.of) | "its selector finds \(.from)")
  | "\($s.at): \(.)";

def policy_faults: [selectors | select(.policy and .subject)] as $policies
  | pods | select(.labels["app.kubernetes.io/name"] == "bp-cinova") | . as $pod
  | [$policies[] | select(picks($pod))] | length | select(. != 1) | "\($pod.from): \(.) policies and not one";

def route_faults: [services] as $services | .[] | select(.kind == "HTTPRoute") | at as $at
  | .spec.rules[].backendRefs[] | "\(.name):\(.port)" | select(IN($services[]) | not) | "\($at): no Service \(.)";

def class($volume): $volume.csi.volumeAttributes.secretProviderClass // empty;
def class_faults: [pods | class(.spec.volumes[]?)] as $mounted
  | named("SecretProviderClass") | keys[] | select(IN($mounted[]) | not) | "SecretProviderClass/\(.): no pod mounts it";

def pod_faults: named("SecretProviderClass") as $classes | named("ConfigMap") as $maps | named("ServiceAccount") as $accounts
  | pods | . as $pod | .spec as $spec
  | [.spec | .containers[], .initContainers[]?] as $containers
  | [$containers[].volumeMounts[]?] as $mounts
  | [$containers[].envFrom[]?.configMapRef.name] as $settings
  | [$mounts[] as $m | $spec.volumes[]? | select(.name == $m.name) | $m + {volume: .}] as $places
  | [$places[] | "\(.mountPath)/\($classes[class(.volume)].spec.parameters.objects[]?.objectName)"] as $files
  | [$places[] | select((.volume | has("emptyDir")) and .readOnly != true) | .mountPath] as $folders
  | (([$mounts[].name] - [$spec.volumes[]?.name])[] | "it mounts \(.), which is no volume"),
    (([$spec.volumes[]?.name] - [$mounts[].name])[] | "nothing mounts its volume \(.)"),
    (([class($spec.volumes[]?)] - ($classes | keys))[] | "no SecretProviderClass \(.)"),
    (([$settings[], ($spec.volumes[]?.configMap.name // empty)] - ($maps | keys))[] | "no ConfigMap \(.)"),
    (([$spec.serviceAccountName] - ($accounts | keys))[] | "no ServiceAccount \(.)"),
    ($settings[] | select($maps[.] and ($maps[.] | of) != $pod.labels[component]) | "it reads the settings \(.)"),
    ($containers[] | [.ports[]? | .name, .containerPort] as $ports | .livenessProbe, .readinessProbe, .startupProbe
      | (.httpGet // .tcpSocket // empty).port | select(IN($ports[]) | not) | "a probe asks for a port \(.)"),
    ($containers[] | .name as $name | $spec.securityContext + .securityContext
      | select((.runAsUser // 0) <= 0 or .runAsNonRoot != true) | "\($name) may run as root"),
    (select(($spec.restartPolicy // "Always") != (if .kind == "Deployment" then "Always"
        elif .labels[component] == "function-test" then "OnFailure" else "Never" end))
      | "its restartPolicy is \($spec.restartPolicy // "Always")"),
    ($maps[$settings[]].data // {} | to_entries[] | select(.value != "")
      | select((.key | endswith("_FILE")) and (.value | IN($files[]) | not)
            or (.key | endswith("_DIR")) and (.value | IN($mounts[].mountPath) | not))
      | "\(.key) names \(.value), and nothing is mounted there"),
    ([$containers[].args[]? | scan("/(?:var/run/secrets|run|bindings)/[\\w./-]+")] | group_by(.)[]
      | length as $uses | .[0] | select(IN($files[]) | not)
      | if sub("/[^/]*$"; "") | IN($folders[]) | not then "its command names \(.), and nothing is mounted there"
        elif $uses < 2 then "its command writes \(.) and does not read it, or reads it and does not write it"
        else empty end)
  | "\($pod.from): \(.)";

def faults: selector_faults, policy_faults, route_faults, class_faults, pod_faults;
def outsiders: [selectors | select(ours | not)
  | "\(.ports | join(",")) \({matchLabels, matchExpressions, namespace} | with_entries(select(.value)) | tojson)"] | unique[];
def addresses: [(.[] | select(.kind == "ConfigMap") | .data // {} | .[]), (pods | .spec.containers[].args[]?)
  | scan("//([\\w.-]+:[0-9]+)")[]] | unique[];
