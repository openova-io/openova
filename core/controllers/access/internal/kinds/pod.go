package kinds

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/util/validation/field"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// pod is kind pod: a shell in one container of a pod of the target's own
// namespace, entered through the exec proxy with a client certificate whose
// URI name opens that namespace, pod and container alone.
type pod struct{}

func init() { Register(pod{}) }

func (pod) Name() string { return accessv1.KindPod }

// Validate wants the pod block with a selector.
func (pod) Validate(t *accessv1.AccessTarget) field.ErrorList {
	if t.Spec.Pod == nil || len(t.Spec.Pod.Selector) == 0 {
		return field.ErrorList{field.Required(field.NewPath("spec", "pod", "selector"), "a target of kind pod names its pods by labels")}
	}
	return nil
}

// Plan runs the session pod in the controller's namespace and mounts the
// client certificate of pki/issue/access-exec for the resolved pod and
// container. Two authorities, two directions: the proxy verifies that client
// certificate by the access authority, and guacd verifies the proxy's server
// certificate by the proxy's own authority, env.ProxyCA, a public
// certificate and so a literal parameter. The pod may send to the exec proxy
// on its TLS port.
func (pod) Plan(t *accessv1.AccessTarget, s *accessv1.AccessSession, host HostPod, env Env) (Plan, error) {
	if host.Name == "" || host.Container == "" {
		return Plan{}, fmt.Errorf("target %s/%s: no host pod and container were resolved", t.Namespace, t.Name)
	}
	if err := publicCertificate(env.ProxyCA); err != nil {
		return Plan{}, fmt.Errorf("the exec proxy's authority: %w", err)
	}
	args := map[string]string{"common_name": "session-" + string(s.UID), "ttl": "5m",
		"uri_sans": "urn:openova:access:exec:" + t.Namespace + ":" + host.Name + ":" + host.Container}
	objects := []Object{}
	for _, f := range [][2]string{{"exec-cert", "certificate"}, {"exec-key", "private_key"}} {
		objects = append(objects, Object{Name: f[0], Path: "pki/issue/access-exec", Method: "PUT", Key: f[1], Args: args})
	}
	return Plan{
		PodNamespace: env.AccessNamespace,
		RoleName:     "access-session-platform",
		Objects:      objects,
		Protocol:     "kubernetes",
		Params: map[string]string{"hostname": env.ProxyHost, "port": strconv.Itoa(env.ProxyPort), "use-ssl": "true", "ca-cert": env.ProxyCA,
			"namespace": t.Namespace, "pod": host.Name, "container": host.Container, "exec-command": "/bin/sh"},
		ParamFiles: map[string]string{"client-cert": "exec-cert", "client-key": "exec-key"},
		Terminal:   true,
		Egress:     []EgressRule{Rule("catalyst-system", "app.kubernetes.io/instance", "k8s-ws-proxy", strconv.Itoa(env.ProxyPort))},
	}, nil
}

// publicCertificate holds when text is PEM of certificates only, at least one.
// guacd trusts the first of them.
func publicCertificate(text string) error {
	n := 0
	for rest := []byte(text); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if _, err := x509.ParseCertificate(b.Bytes); b.Type != "CERTIFICATE" || err != nil {
			return fmt.Errorf("a PEM block of type %s is not a certificate", b.Type)
		}
		n++
	}
	if n == 0 {
		return errors.New("its file is not mounted or holds no certificate")
	}
	return nil
}
