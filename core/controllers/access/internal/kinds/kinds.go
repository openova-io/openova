// Package kinds holds what differs between the session kinds of the access
// plane (ADR-0033): a Kind turns a target and a session into a Plan, with no
// API call. A session's objects (its network policy, its mount class and its
// pod) are built from the plan here, so every kind's pod has one fixed shape.
package kinds

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// The labels and annotations of a session's objects.
const (
	LabelSession      = "access.openova.io/session"
	LabelSessionUID   = "access.openova.io/session-uid"
	LabelKind         = "access.openova.io/kind"
	AnnotationConfig  = "access.openova.io/config"
	AnnotationSession = "access.openova.io/session-ref" // <namespace>/<name> of the session
	MountDir          = "/var/run/secrets/openova"
)

// The chunks of a recording: at most ChunkBytes, sent once ChunkSeconds have
// passed since their first byte; the ingest takes chunks of up to 4 MiB.
// ChunkSeconds bounds how late a watcher of the session sees a typed line
// (ACC-230: within 5 s), so a chunk leaves the pod 2 s after its first byte.
const (
	ChunkBytes   = 1 << 20
	ChunkSeconds = 2
)

// Env is what a kind needs from the controller.
type Env struct {
	AccessNamespace string            // the controller's namespace, guacamole
	ProxyHost       string            // the exec proxy's Service DNS name
	ProxyPort       int               // 8443
	Images          map[string]string // "guacd", "agent", "dbProxy", "toolPsql", "browser" -> repository@digest
	Ingest          string            // the base address of the controller's internal port
	RecordingLimit  resource.Quantity // access.session.recordingVolumeSizeLimit
	// PullSecrets are the names of the image pull secrets of every session pod
	// (access.session.imagePullSecrets), each a Secret of the pod's namespace.
	PullSecrets []string
	// ProxyCA is the public certificate of the exec proxy's own authority
	// (PEM), the one that signs the server certificate the proxy presents
	// on ProxyPort; the controller reads it from its file at each start.
	ProxyCA string
}

// Object is one file the mount provider fetches into MountDir.
type Object struct {
	Name, Path, Method, Key string            // file name, OpenBao path, GET or PUT, response key
	Args                    map[string]string // request arguments, nil for GET
}

// EgressRule is one egress rule of a session's network policy, in Cilium's
// field names (core/controllers does not depend on Cilium's Go module).
// A rule names its peers one way: pods by label (toEndpoints), one address
// (toCIDR), one DNS name (toFQDNs) or the cluster's nodes (toEntities: a
// toCIDR rule does not match a node's address); the others stay out of the
// JSON.
type EgressRule struct {
	ToEndpoints []map[string]map[string]string   `json:"toEndpoints,omitempty"` // [{"matchLabels": {...}}]
	ToCIDR      []string                         `json:"toCIDR,omitempty"`      // ["192.0.2.10/32"]
	ToFQDNs     []map[string]string              `json:"toFQDNs,omitempty"`     // [{"matchName": "host.example"}]
	ToEntities  []string                         `json:"toEntities,omitempty"`  // ["host", "remote-node"]
	ToPorts     []map[string][]map[string]string `json:"toPorts"`               // [{"ports": [{"port", "protocol"}]}]
}

// Plan is everything that differs between kinds.
type Plan struct {
	PodNamespace, RoleName, Protocol string            // the pod's namespace, the mount's OpenBao role, the guacd protocol
	Objects                          []Object          // the files of the mount
	Params                           map[string]string // literal guacd parameters, never a credential
	ParamFiles                       map[string]string // guacd parameter -> Object.Name
	Terminal                         bool
	Extra                            []corev1.Container // beside guacd and agent; none for kind pod
	Egress                           []EgressRule       // the kind's rules of the session's policy
	Fill                             *Fill              // a web target's sign-in; nil for every other session
}

// Fill is the sign-in the agent runs before it reports a session of kind web
// ready (ACC-212): the page's fields by their selectors, the two files of the
// mount that hold the account, and the browser launcher's socket as the agent
// sees it, under FillMount. It holds no secret.
type Fill struct {
	UsernameSelector string `json:"usernameSelector"`
	PasswordSelector string `json:"passwordSelector"`
	SubmitSelector   string `json:"submitSelector"`
	SuccessSelector  string `json:"successSelector"` // "" when the target names none
	UsernameFile     string `json:"usernameFile"`
	PasswordFile     string `json:"passwordFile"`
	Socket           string `json:"socket"`
}

// FillMount is where the agent of a session with a Fill mounts the pod's
// memory /tmp, read-only, to reach the launcher's socket.
const FillMount = "/run/browser"

// HostPod is the pod a session of kind pod enters, resolved by the controller.
type HostPod struct{ Name, Container string }

// Kind builds the plan of one session; it makes no API call.
type Kind interface {
	Name() string
	Validate(t *accessv1.AccessTarget) field.ErrorList
	Plan(t *accessv1.AccessTarget, s *accessv1.AccessSession, host HostPod, env Env) (Plan, error)
}

var registry sync.Map

// Register adds a kind; each kind calls it from its init.
func Register(k Kind) { registry.Store(k.Name(), k) }

// Get returns the kind of a name.
func Get(name string) (Kind, bool) {
	k, ok := registry.Load(name)
	if !ok {
		return nil, false
	}
	return k.(Kind), true
}

// Name is the name of every object of a session: access-<session UID>. The
// objects of a session live in its plan's PodNamespace (the controller's
// namespace for kind pod, the target's for kinds ssh, rdp, database and web), and two sessions never
// share a UID, so an object found under this name is always the session's own.
func Name(s *accessv1.AccessSession) string { return "access-" + string(s.UID) }

// Rule is an egress rule to the pods of a namespace with a label, on a TCP port.
func Rule(namespace, key, value, port string) EgressRule {
	return EgressRule{ToEndpoints: []map[string]map[string]string{{"matchLabels": {"io.kubernetes.pod.namespace": namespace, key: value}}},
		ToPorts: []map[string][]map[string]string{{"ports": {{"port": port, "protocol": "TCP"}}}}}
}

// Config is the agent's configuration, the pod annotation
// access.openova.io/config (schema openova.io/access-session-config/v1). It
// holds no secret. Every session is recorded: the agent cuts each stream into
// chunks of at most ChunkBytes, or of what ChunkSeconds gathered, and puts
// them to the controller (ACC-111); it never sees chunkBytes 0, which would
// switch the recording off.
type Config struct {
	Schema       string                   `json:"schema"`
	SessionUID   string                   `json:"sessionUID"`
	Kind         string                   `json:"kind"`
	Subject      string                   `json:"subject"`
	Protocol     string                   `json:"protocol"`
	Params       map[string]string        `json:"params"`
	ParamFiles   map[string]string        `json:"paramFiles"`
	Controls     accessv1.SessionControls `json:"controls"`
	Terminal     bool                     `json:"terminal"`
	Ingest       string                   `json:"ingest"`
	ChunkBytes   int                      `json:"chunkBytes"`
	ChunkSeconds int                      `json:"chunkSeconds"`
	Fill         *Fill                    `json:"fill,omitempty"`
}

// Policy is the session's own CiliumNetworkPolicy: it selects the session's
// pod alone and lets it send to the controller's internal port (its ready
// and closed reports) and to what the kind names.
func Policy(kind string, p Plan, s *accessv1.AccessSession, env Env) *unstructured.Unstructured {
	egress := append([]EgressRule{Rule(env.AccessNamespace, "app.kubernetes.io/name", "access-controller", "8081")}, p.Egress...)
	return object(map[string]any{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": meta(kind, p, s),
		"spec": map[string]any{"endpointSelector": map[string]any{"matchLabels": map[string]string{LabelSessionUID: string(s.UID)}}, "egress": egress}})
}

// MountClass is the session's SecretProviderClass. It never sets
// secretObjects, so the mount driver writes no Secret. It names no address
// (SEC-330): the provider dials the TLS listener it is configured with and
// trusts the listener CA (platform/openbao/chart/values.yaml, csi).
func MountClass(kind string, p Plan, s *accessv1.AccessSession) *unstructured.Unstructured {
	objects := []map[string]any{}
	for _, o := range p.Objects {
		objects = append(objects, map[string]any{"objectName": o.Name, "secretPath": o.Path, "secretKey": o.Key, "method": o.Method, "secretArgs": o.Args})
	}
	list, _ := json.Marshal(objects)
	return object(map[string]any{"apiVersion": "secrets-store.csi.x-k8s.io/v1", "kind": "SecretProviderClass", "metadata": meta(kind, p, s),
		"spec": map[string]any{"provider": "openbao", "parameters": map[string]string{"roleName": p.RoleName,
			"audience": "openbao", "objects": string(list)}}})
}

func meta(kind string, p Plan, s *accessv1.AccessSession) map[string]any {
	return map[string]any{"name": Name(s), "namespace": p.PodNamespace,
		"labels":      map[string]string{"app.kubernetes.io/managed-by": "access-controller", LabelSessionUID: string(s.UID), LabelKind: kind},
		"annotations": map[string]string{AnnotationSession: s.Namespace + "/" + s.Name}}
}

func object(m map[string]any) *unstructured.Unstructured {
	b, _ := json.Marshal(m)
	u := &unstructured.Unstructured{}
	_ = u.UnmarshalJSON(b)
	return u
}

// Pod is the session pod of the fixed shape: no service-account token, every
// container hardened and by digest, the session labels, a deadline one
// minute after notAfter; only the agent mounts the credential files, and the
// containers of a kind's Extra that are given them (kind database's db-proxy).
// It names the pull secrets itself: a session's service account has none, and a
// Sovereign's own registry serves the first-party images only with a login.
func Pod(kind string, p Plan, s *accessv1.AccessSession, env Env, now time.Time) (*corev1.Pod, error) {
	if env.Images["guacd"] == "" || env.Images["agent"] == "" {
		return nil, errors.New("the images of guacd and the agent are not set (ACCESS_IMAGE_GUACD, ACCESS_IMAGE_AGENT)")
	}
	cfg, _ := json.Marshal(Config{Schema: "openova.io/access-session-config/v1", SessionUID: string(s.UID), Kind: kind, Subject: s.Spec.Subject.Email,
		Protocol: p.Protocol, Params: p.Params, ParamFiles: p.ParamFiles, Controls: s.Spec.Controls, Terminal: p.Terminal, Ingest: env.Ingest,
		ChunkBytes: ChunkBytes, ChunkSeconds: ChunkSeconds, Fill: p.Fill})
	no, yes, user, grace := false, true, int64(10001), int64(20)
	deadline := int64(s.Spec.NotAfter.Sub(now).Seconds()) + 60
	hardened := &corev1.SecurityContext{AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes, Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	res := func(cpu, mem, limit string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}}
	}
	mount := func(name, path string, ro bool) corev1.VolumeMount {
		return corev1.VolumeMount{Name: name, MountPath: path, ReadOnly: ro}
	}
	agentMounts := []corev1.VolumeMount{mount("rec", "/rec", true), mount("creds", MountDir, true), mount("config", "/etc/access", true)}
	if p.Fill != nil {
		// The launcher's socket lies in the browser's /tmp; connecting to a
		// socket needs no write to the mount.
		agentMounts = append(agentMounts, mount("tmp", FillMount, true))
	}
	// The kubelet starts a pod's containers one at a time in this order, each
	// after its image is pulled: what the agent waits for before it reports
	// ready (the Extra containers, then guacd) comes before the agent.
	containers := append(slices.Clone(p.Extra),
		corev1.Container{Name: "guacd", Image: env.Images["guacd"], Command: []string{"/opt/guacamole/sbin/guacd", "-b", "127.0.0.1", "-l", "4822", "-f"},
			Env: []corev1.EnvVar{{Name: "HOME", Value: "/tmp"}}, Resources: res("50m", "64Mi", "512Mi"),
			VolumeMounts: []corev1.VolumeMount{mount("rec", "/rec", false), mount("tmp", "/tmp", false)}},
		corev1.Container{Name: "agent", Image: env.Images["agent"], Ports: []corev1.ContainerPort{{Name: "tunnel", ContainerPort: 8443, Protocol: corev1.ProtocolTCP}},
			Resources: res("10m", "32Mi", "128Mi"), VolumeMounts: agentMounts},
	)
	for i := range containers {
		containers[i].SecurityContext = hardened
	}
	var pull []corev1.LocalObjectReference
	for _, name := range env.PullSecrets {
		pull = append(pull, corev1.LocalObjectReference{Name: name})
	}
	limit := env.RecordingLimit
	config := corev1.DownwardAPIVolumeFile{Path: "config.json", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + AnnotationConfig + "']"}}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: Name(s), Namespace: p.PodNamespace,
			Labels:      map[string]string{LabelSession: "true", LabelSessionUID: string(s.UID), LabelKind: kind, "app.kubernetes.io/managed-by": "access-controller"},
			Annotations: map[string]string{AnnotationConfig: string(cfg), AnnotationSession: s.Namespace + "/" + s.Name}},
		Spec: corev1.PodSpec{
			ServiceAccountName: "access-session", AutomountServiceAccountToken: &no, RestartPolicy: corev1.RestartPolicyNever, ImagePullSecrets: pull,
			ActiveDeadlineSeconds: &deadline, TerminationGracePeriodSeconds: &grace, EnableServiceLinks: &no, Containers: containers,
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user, FSGroup: &user,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Volumes: []corev1.Volume{
				{Name: "rec", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &limit}}},
				{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
				{Name: "creds", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: "secrets-store.csi.k8s.io", ReadOnly: &yes,
					VolumeAttributes: map[string]string{"secretProviderClass": Name(s)}}}},
				{Name: "config", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{config}}}}}}},
			},
		},
	}, nil
}
