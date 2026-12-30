package kinds

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// testCA is a self-signed authority of a test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func mkCA(cn string) testCA {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// sign issues tmpl from ca and returns the certificate and key as PEM.
func (ca testCA) sign(t *testing.T, tmpl *x509.Certificate) (string, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl.SerialNumber, tmpl.NotBefore, tmpl.NotAfter = big.NewInt(time.Now().UnixNano()), time.Now().Add(-time.Minute), time.Now().Add(5*time.Minute)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalECPrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: k}))
}

var (
	t0      = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	proxyCA = mkCA("ca.k8s-ws-proxy.catalyst-system") // stands for the exec proxy chart's own authority
	env     = Env{AccessNamespace: "guacamole", ProxyHost: "k8s-ws-proxy.catalyst-system.svc.cluster.local", ProxyPort: 8443,
		Images: map[string]string{"guacd": "r/guacd@sha256:aa", "agent": "r/access-session-agent@sha256:bb"},
		Ingest: "http://access-controller.guacamole.svc.cluster.local:8081", RecordingLimit: resource.MustParse("2Gi"), ProxyCA: proxyCA.pem}
	target = &accessv1.AccessTarget{ObjectMeta: metav1.ObjectMeta{Name: "shell", Namespace: "acme"},
		Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindPod, Pod: &accessv1.PodTarget{Selector: map[string]string{"app": "api"}}}}
	session = &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-01jce1q7v8", Namespace: "acme", UID: "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"},
		Spec: accessv1.AccessSessionSpec{Subject: accessv1.Subject{Email: "jane.roe@example.org"}, NotAfter: metav1.NewTime(t0.Add(30 * time.Minute))}}
	objName = "access-5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"
)

func podPlan(t *testing.T) Plan {
	t.Helper()
	k, ok := Get(accessv1.KindPod)
	if !ok {
		t.Fatal("kind pod is not registered")
	}
	p, err := k.Plan(target, session, HostPod{Name: "api-7d9f", Container: "main"}, env)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestPodShape: the pod a plan produces has the fixed fields of a session
// pod: no token, hardened containers by digest, the session labels, the
// deadline a minute after notAfter, and the credentials in the agent only.
func TestPodShape(t *testing.T) {
	pod, err := Pod(accessv1.KindPod, podPlan(t), session, env, t0)
	if err != nil {
		t.Fatal(err)
	}
	s, l := pod.Spec, pod.Labels
	sc, csi := s.SecurityContext, s.Volumes[2].CSI
	checks := map[string]bool{
		"name and namespace": pod.Name == objName && pod.Namespace == "guacamole",
		"labels": l[LabelSession] == "true" && l[LabelSessionUID] == string(session.UID) && l[LabelKind] == "pod" &&
			l["app.kubernetes.io/managed-by"] == "access-controller",
		"account without a token":         s.ServiceAccountName == "access-session" && s.AutomountServiceAccountToken != nil && !*s.AutomountServiceAccountToken,
		"never restarted, no links":       s.RestartPolicy == "Never" && s.EnableServiceLinks != nil && !*s.EnableServiceLinks,
		"deadline notAfter plus a minute": s.ActiveDeadlineSeconds != nil && *s.ActiveDeadlineSeconds == 30*60+60,
		"20 seconds to end":               s.TerminationGracePeriodSeconds != nil && *s.TerminationGracePeriodSeconds == 20,
		"pod security": sc != nil && *sc.RunAsNonRoot && *sc.RunAsUser == 10001 && *sc.RunAsGroup == 10001 && *sc.FSGroup == 10001 &&
			sc.SeccompProfile.Type == "RuntimeDefault",
		"guacd and agent, guacd on loopback": len(s.Containers) == 2 && s.Containers[0].Name == "guacd" && s.Containers[1].Name == "agent" &&
			slices.Equal(s.Containers[0].Command[1:3], []string{"-b", "127.0.0.1"}),
		"the recording volume's limit": s.Volumes[0].Name == "rec" && s.Volumes[0].EmptyDir.SizeLimit.String() == "2Gi",
		"the mount of the class":       csi != nil && csi.Driver == "secrets-store.csi.k8s.io" && *csi.ReadOnly && csi.VolumeAttributes["secretProviderClass"] == objName,
	}
	for _, c := range s.Containers {
		x := c.SecurityContext
		checks[c.Name+" hardened"] = x != nil && !*x.AllowPrivilegeEscalation && *x.ReadOnlyRootFilesystem && slices.Equal(x.Capabilities.Drop, []corev1.Capability{"ALL"})
		checks[c.Name+" by digest"] = strings.Contains(c.Image, "@sha256:")
		checks[c.Name+" mounts the credentials only as the agent"] = slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "creds" }) == (c.Name == "agent")
	}
	for what, ok := range checks {
		if !ok {
			t.Errorf("the session pod breaks its shape: %s", what)
		}
	}
	var cfg map[string]any // the twelve fields the agent requires, and no other
	_ = json.Unmarshal([]byte(pod.Annotations[AnnotationConfig]), &cfg)
	if len(cfg) != 12 || cfg["schema"] != "openova.io/access-session-config/v1" || cfg["protocol"] != "kubernetes" || cfg["chunkSeconds"] != 2.0 ||
		cfg["sessionUID"] != string(session.UID) || cfg["chunkBytes"] != 1048576.0 || cfg["ingest"] != env.Ingest {
		t.Fatalf("the agent configuration is %v", cfg)
	}
	env2 := env
	env2.Images = map[string]string{"guacd": "r/guacd@sha256:aa"}
	if _, err := Pod(accessv1.KindPod, podPlan(t), session, env2, t0); err == nil {
		t.Fatal("a pod was built without the agent's image")
	}
}

// TestPod_NamesThePullSecrets: a session pod of every kind names the pull
// secrets the controller was given, in their order, and none without them.
// The service account of a session carries none, so the pod is the one place.
func TestPod_NamesThePullSecrets(t *testing.T) {
	for _, kind := range []string{accessv1.KindPod, accessv1.KindSSH, accessv1.KindRDP, accessv1.KindDatabase, accessv1.KindWeb} {
		e := env
		for _, want := range [][]string{nil, {"ghcr-pull"}, {"own-registry", "second"}} {
			e.PullSecrets = want
			pod, err := Pod(kind, podPlan(t), session, e, t0)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range pod.Spec.ImagePullSecrets {
				got = append(got, r.Name)
			}
			if !slices.Equal(got, want) {
				t.Errorf("a session pod of kind %s names the pull secrets %q, want %q", kind, got, want)
			}
		}
	}
}

// TestPlans_NoSecretInParams: no literal parameter of a kind's plan is a
// credential; credentials reach guacd only as files the mount fetches. The
// one certificate among the literals is the exec proxy's public authority,
// and only that.
func TestPlans_NoSecretInParams(t *testing.T) {
	credential := []string{"client-cert", "client-key", "private-key", "public-key", "password", "passphrase"}
	sshPlan, err := (ssh{}).Plan(sshTarget(accessv1.SSHTarget{Host: "192.0.2.10", Principals: []string{"ops"}, HostKey: knownHostLine}), sshSession("ops"), HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	dbPlan, err := (database{}).Plan(dbTarget(accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}}, "55m"), sshSession("ro"), HostPod{}, dbEnv)
	if err != nil {
		t.Fatal(err)
	}
	rdpPlan, err := (rdp{}).Plan(rdpTarget(accessv1.RDPTarget{Host: "192.0.2.20", Domain: "CORP", Library: []string{"svc-acc-01"}}, "55m"), sshSession(""), HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	webPlan, err := (web{}).Plan(webTarget(accessv1.WebTarget{URL: "https://app.acme.example/", AllowedHosts: []string{"app.acme.example"}}), sshSession(""), HostPod{}, webEnv)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]Plan{accessv1.KindPod: podPlan(t), accessv1.KindSSH: sshPlan, accessv1.KindDatabase: dbPlan, accessv1.KindRDP: rdpPlan, accessv1.KindWeb: webPlan} {
		files := map[string]bool{}
		for _, o := range p.Objects {
			files[o.Name] = true
		}
		for k, v := range p.Params {
			if _, file := p.ParamFiles[k]; file || slices.Contains(credential, k) || files[v] || strings.Contains(v, "PRIVATE KEY") || strings.HasPrefix(v, MountDir) ||
				(k == "ca-cert") != (v == env.ProxyCA) || (strings.Contains(v, "-----BEGIN") && k != "ca-cert") {
				t.Errorf("kind %s: the literal parameter %s=%q is a credential or a mounted file", name, k, v)
			}
		}
		for k, f := range p.ParamFiles {
			if !files[f] {
				t.Errorf("kind %s: the parameter %s names the file %s, which the mount does not fetch", name, k, f)
			}
		}
		// Kind web alone signs in to nothing: its browser holds no credential.
		if (len(p.ParamFiles) == 0) != (name == accessv1.KindWeb) {
			t.Errorf("kind %s passes %d credential files", name, len(p.ParamFiles))
		}
	}
}

// TestPolicyAndMountClass: the policy selects the session's pod alone and
// lets it send to the controller's internal port and the exec proxy; the
// mount asks for one certificate scoped to the resolved target and sets no
// secretObjects.
func TestPolicyAndMountClass(t *testing.T) {
	p := podPlan(t)
	pol := Policy(accessv1.KindPod, p, session, env)
	b, _ := json.Marshal(pol.Object["spec"])
	rule := func(ns, key, value, port string) string {
		return `{"toEndpoints":[{"matchLabels":{"` + key + `":"` + value + `","io.kubernetes.pod.namespace":"` + ns + `"}}],"toPorts":[{"ports":[{"port":"` + port + `","protocol":"TCP"}]}]}`
	}
	want := `{"egress":[` + rule("guacamole", "app.kubernetes.io/name", "access-controller", "8081") + `,` + rule("catalyst-system", "app.kubernetes.io/instance", "k8s-ws-proxy", "8443") +
		`],"endpointSelector":{"matchLabels":{"access.openova.io/session-uid":"5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"}}}`
	if pol.GetKind() != "CiliumNetworkPolicy" || pol.GetName() != objName || pol.GetNamespace() != "guacamole" || string(b) != want {
		t.Fatalf("the policy is %s %s/%s %s", pol.GetKind(), pol.GetNamespace(), pol.GetName(), b)
	}
	mc := MountClass(accessv1.KindPod, p, session)
	spec, _ := mc.Object["spec"].(map[string]any)
	params, _ := spec["parameters"].(map[string]any)
	var objects []map[string]any
	_ = json.Unmarshal([]byte(params["objects"].(string)), &objects)
	if _, has := spec["secretObjects"]; has || mc.GetKind() != "SecretProviderClass" || mc.GetName() != objName || params["roleName"] != "access-session-platform" || len(objects) != 2 {
		t.Fatalf("the mount class is %v", mc.Object)
	}
	// SEC-330: the class names no address, so the provider dials the TLS
	// listener it is configured with and trusts the listener CA.
	for _, key := range []string{"vaultAddress", "openbaoAddress", "vaultSkipTLSVerify", "vaultCACertPath"} {
		if _, has := params[key]; has {
			t.Fatalf("the mount class sets %s: %v", key, params)
		}
	}
	args, _ := objects[1]["secretArgs"].(map[string]any)
	if objects[0]["objectName"] != "exec-cert" || objects[1]["objectName"] != "exec-key" || objects[1]["secretKey"] != "private_key" ||
		objects[0]["secretPath"] != "pki/issue/access-exec" || objects[0]["method"] != "PUT" ||
		args["uri_sans"] != "urn:openova:access:exec:acme:api-7d9f:main" || args["ttl"] != "5m" || args["common_name"] != "session-"+string(session.UID) {
		t.Fatalf("the mount objects are %v", objects)
	}
	if _, err := (pod{}).Plan(target, session, HostPod{Name: "api-7d9f"}, env); err == nil {
		t.Fatal("kind pod planned a session without a container")
	}
	_, key := proxyCA.sign(t, &x509.Certificate{Subject: pkix.Name{CommonName: "x"}})
	for what, ca := range map[string]string{"no authority": "", "a key, not a certificate": key, "a certificate beside a key": proxyCA.pem + key} {
		bad := env
		bad.ProxyCA = ca
		if _, err := (pod{}).Plan(target, session, HostPod{Name: "api-7d9f", Container: "main"}, bad); err == nil {
			t.Fatalf("kind pod planned a session with %s as the exec proxy's authority", what)
		}
	}
	if errs := (pod{}).Validate(&accessv1.AccessTarget{}); len(errs) == 0 {
		t.Fatal("kind pod accepted a target without a selector")
	}
}

// TestPodPlan_HandshakeWithTheProxy: two authorities, two directions. A TLS
// server stands for the exec proxy: its certificate is signed by an authority
// standing for the proxy chart's own, and it wants a client certificate of
// the access authority. The agent's connection settings are built from kind
// pod's plan exactly as the session pod gets them: the literal parameters of
// the pod's annotation, and the parameter files of the mount, each holding
// the key of pki/issue/access-exec its object names. guacd trusts the first
// certificate of ca-cert alone and checks the host name. With the proxy's
// authority as env.ProxyCA the handshake succeeds both ways; with the access
// authority in its place it fails.
func TestPodPlan_HandshakeWithTheProxy(t *testing.T) {
	access := mkCA("pki intermediate")
	srvCert, srvKey := proxyCA.sign(t, &x509.Certificate{Subject: pkix.Name{CommonName: "k8s-ws-proxy"}, DNSNames: []string{env.ProxyHost},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature})
	srvPair, err := tls.X509KeyPair([]byte(srvCert), []byte(srvKey))
	if err != nil {
		t.Fatal(err)
	}
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(access.cert)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{srvPair},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	served := make(chan error, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			served <- c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()
	dial := func(proxyAuthority string) error {
		e := env
		e.ProxyCA = proxyAuthority
		p, err := (pod{}).Plan(target, session, HostPod{Name: "api-7d9f", Container: "main"}, e)
		if err != nil {
			return err
		}
		sp, err := Pod(accessv1.KindPod, p, session, e, t0)
		if err != nil {
			return err
		}
		var cfg Config
		if err := json.Unmarshal([]byte(sp.Annotations[AnnotationConfig]), &cfg); err != nil {
			return err
		}
		// The mount: one file per object of the class, the key it names of
		// one issue of pki/issue/access-exec with the object's arguments.
		var objects []map[string]any
		_ = json.Unmarshal([]byte(MountClass(accessv1.KindPod, p, session).Object["spec"].(map[string]any)["parameters"].(map[string]any)["objects"].(string)), &objects)
		args := objects[0]["secretArgs"].(map[string]any)
		uri, _ := url.Parse(args["uri_sans"].(string))
		cert, key := access.sign(t, &x509.Certificate{Subject: pkix.Name{CommonName: args["common_name"].(string)}, URIs: []*url.URL{uri},
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature})
		issued, dir := map[string]string{"certificate": cert, "private_key": key, "issuing_ca": access.pem}, t.TempDir()
		for _, o := range objects {
			if err := os.WriteFile(filepath.Join(dir, o["objectName"].(string)), []byte(issued[o["secretKey"].(string)]+"\n"), 0o600); err != nil {
				return err
			}
		}
		settings := maps.Clone(cfg.Params)
		for k, name := range cfg.ParamFiles {
			b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
			if err != nil {
				return err
			}
			settings[k] = strings.TrimSuffix(string(b), "\n")
		}
		roots := x509.NewCertPool()
		if b, _ := pem.Decode([]byte(settings["ca-cert"])); b != nil {
			first, _ := x509.ParseCertificate(b.Bytes)
			roots.AddCert(first)
		}
		pair, err := tls.X509KeyPair([]byte(settings["client-cert"]), []byte(settings["client-key"]))
		if err != nil || settings["use-ssl"] != "true" || settings["hostname"] != env.ProxyHost {
			return fmt.Errorf("the settings are not a TLS connection to the proxy with a client certificate: %v %v", settings, err)
		}
		conn, err := tls.Dial("tcp", ln.Addr().String(),
			&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: settings["hostname"], Certificates: []tls.Certificate{pair}})
		if err != nil {
			<-served
			return err
		}
		_ = conn.Close()
		return <-served // the proxy's side: the client certificate chains to the access authority
	}
	if err := dial(proxyCA.pem); err != nil {
		t.Fatalf("a session pod does not complete its handshake with the exec proxy: %v", err)
	}
	if err := dial(access.pem); err == nil {
		t.Fatal("a session pod that trusts the access authority for the proxy completed the handshake")
	}
}
