package suite

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// testCA is one authority of the fake PKI of check NET-G16.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// issue makes a certificate signed by parent (by itself when parent is nil):
// an authority when host is "", else a leaf for host. It returns the PEM.
func (w *issuerWorld) issue(cn, host string, parent *testCA) (*testCA, []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		w.t.Fatal(err)
	}
	w.serial++
	tpl := &x509.Certificate{SerialNumber: big.NewInt(w.serial), Subject: pkix.Name{CommonName: cn},
		NotBefore: w.clock.Add(-time.Hour), NotAfter: w.clock.Add(48 * time.Hour), BasicConstraintsValid: true}
	if host == "" {
		tpl.IsCA, tpl.KeyUsage = true, x509.KeyUsageCertSign
	} else {
		tpl.DNSNames, tpl.ExtKeyUsage = []string{host}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	}
	signer, signKey := tpl, key
	if parent != nil {
		signer, signKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, signer, &key.PublicKey, signKey)
	if err != nil {
		w.t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		w.t.Fatal(err)
	}
	return &testCA{c, key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// issuerWorld is the fake cluster of check NET-G16: regions whose issuer signs
// from an intermediate of one root, cert-manager setting ca.crt to that root.
// The Certificate is Ready at the third reading. fault names what is wrong;
// "" is a Sovereign whose mesh issuer meets its contract.
type issuerWorld struct {
	t      *testing.T
	clock  time.Time
	fault  string
	serial int64
	root   *testCA
	rootPM []byte
	ns     string         // the namespace of the first create
	host   string         // the DNS name of the Certificate the check created
	reads  map[string]int // region -> readings of its Certificate
	calls  []string       // the writes, in order
}

func (w *issuerWorld) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	joined, b := strings.Join(args, " "), r.ID == "region-b"
	cond := func(t, s, reason, msg string) obj {
		return obj{"type": t, "status": s, "reason": reason, "message": msg}
	}
	switch {
	case joined == "get clusterissuers.cert-manager.io sovereign-mesh-ca -o json":
		switch {
		case w.fault == "no issuer" && b:
			return nil, errors.New(`Error from server (NotFound): clusterissuers.cert-manager.io "sovereign-mesh-ca" not found`)
		case w.fault == "issuer not ready" && b:
			return json.Marshal(obj{"status": obj{"conditions": []any{cond("Ready", "False", "VaultError", "permission denied")}}})
		}
		return json.Marshal(obj{"status": obj{"conditions": []any{cond("Ready", "True", "VaultVerified", "Vault verified")}}})
	case joined == "create namespace "+w.ns || (w.ns == "" && strings.HasPrefix(joined, "create namespace net-g16-")):
		w.ns, w.calls = args[2], append(w.calls, "namespace "+r.ID)
		return nil, nil
	case joined == "create -f -":
		w.calls = append(w.calls, "certificate "+r.ID)
		var m struct {
			Metadata struct{ Namespace, Name string }
			Spec     struct {
				SecretName, CommonName, Duration string
				DNSNames                         []string
				IssuerRef                        struct{ Group, Kind, Name string }
			}
		}
		body, _ := io.ReadAll(stdin)
		if err := json.Unmarshal(body, &m); err != nil || m.Metadata.Namespace != w.ns || m.Metadata.Name != "mesh-issuer" || m.Spec.SecretName != "mesh-issuer" ||
			len(m.Spec.DNSNames) != 1 || m.Spec.DNSNames[0] != w.ns+".mesh.cilium.io" || m.Spec.CommonName != m.Spec.DNSNames[0] ||
			m.Spec.IssuerRef != (struct{ Group, Kind, Name string }{"cert-manager.io", "ClusterIssuer", "sovereign-mesh-ca"}) {
			w.t.Errorf("the check created %s", body)
		}
		w.host = m.Spec.DNSNames[0]
		if w.fault == "refused" && b {
			return nil, errors.New("admission webhook denied the request")
		}
		return nil, nil
	case joined == "get certificates.cert-manager.io mesh-issuer -n "+w.ns+" -o json":
		w.reads[r.ID]++
		ready := cond("Ready", "False", "DoesNotExist", "Issuing certificate as Secret does not exist")
		conds := []any{ready, cond("Issuing", "True", "DoesNotExist", "Issuing certificate as Secret does not exist")}
		switch {
		case w.fault == "flaky" && w.reads[r.ID] == 1:
			return nil, errors.New("Unable to connect to the server: EOF")
		case w.fault == "failed" && b && w.reads[r.ID] == 2:
			conds[1] = cond("Issuing", "False", "Failed", "The certificate request has failed to complete and will be retried: permission denied")
		case w.reads[r.ID] >= 3 && w.fault != "never ready":
			conds = []any{cond("Ready", "True", "Ready", "Certificate is up to date and has not expired")}
		}
		return json.Marshal(obj{"status": obj{"conditions": conds}})
	case joined == "get secret mesh-issuer -n "+w.ns+" -o "+meshIssuerFields:
		return w.secret(r.ID), nil
	case joined == "delete namespace "+w.ns+" --wait=false --ignore-not-found":
		w.calls = append(w.calls, "delete "+r.ID)
		if w.fault == "delete refused" && !b {
			return nil, errors.New("Unable to connect to the server: EOF")
		}
		return nil, nil
	}
	w.t.Errorf("the fake cluster cannot answer kubectl %s", joined)
	return nil, fmt.Errorf("the fake cluster cannot answer kubectl %s", joined)
}

// secret is what the jsonpath of step 4 prints for the Secret of one region.
func (w *issuerWorld) secret(region string) []byte {
	b := region == "region-b"
	root, rootPEM := w.root, w.rootPM
	if w.fault == "two roots" && b {
		root, rootPEM = w.issue("other root", "", nil)
	}
	inter, interPEM := w.issue("t1 "+region+" intermediate", "", root)
	signer, host := inter, w.host
	switch {
	case w.fault == "foreign leaf" && b:
		signer, _ = w.issue("t1 stray intermediate", "", nil)
	case w.fault == "other name" && b:
		host = "clustermesh-apiserver.cilium.io"
	}
	_, leafPEM := w.issue(host, host, signer)
	tls, ca, kind, issuer := append(leafPEM, interPEM...), rootPEM, "ClusterIssuer", "sovereign-mesh-ca"
	switch {
	case w.fault == "intermediate as ca.crt":
		ca = interPEM // the bundle set-signed without the root gives cert-manager no root
	case w.fault == "no ca.crt" && b:
		ca = nil
	case w.fault == "ca bundle" && b:
		ca = append(append([]byte{}, rootPEM...), interPEM...)
	case w.fault == "other issuer" && b:
		issuer = "openbao-internal"
	case w.fault == "no tls.crt" && b:
		tls = []byte("-----BEGIN PRIVATE KEY-----\nAA==\n-----END PRIVATE KEY-----\n")
	}
	enc := base64.StdEncoding.EncodeToString
	return []byte(enc(tls) + "|" + enc(ca) + "|" + kind + "|" + issuer)
}

func TestMeshIssuerCheck(t *testing.T) {
	both := []string{"region-a", "region-b"}
	for name, tc := range map[string]struct {
		fault   string
		regions []string
		fails   string // a part of the reason; "" when the check passes
		created int    // the regions the check sends a create to, and must send a delete to
	}{
		"both regions issue under one root":        {created: 2},
		"a Sovereign of one region":                {regions: both[:1], created: 1},
		"a failed reading is no failure":           {fault: "flaky", created: 2},
		"the issuer is missing in one region":      {fault: "no issuer", fails: `clusterissuers.cert-manager.io "sovereign-mesh-ca" not found`},
		"the issuer is not Ready in one region":    {fault: "issuer not ready", fails: `[region-b] ClusterIssuer sovereign-mesh-ca is not Ready ("False" VaultError: permission denied)`},
		"the Certificate is refused":               {fault: "refused", created: 2, fails: "admission webhook denied the request"},
		"the Certificate never becomes Ready":      {fault: "never ready", created: 2, fails: "after 5m0s 0 of 2 Certificates are Ready"},
		"the issuance fails in one region":         {fault: "failed", created: 2, fails: "[region-b] Certificate net-g16-"},
		"ca.crt is the region's intermediate":      {fault: "intermediate as ca.crt", created: 2, fails: `[region-a] ca.crt is "CN=t1 region-a intermediate", issued by "CN=t1 root": not a root that signed itself`},
		"the regions have two roots":               {fault: "two roots", created: 2, fails: `[region-b] ca.crt (CN=other root sha256:`},
		"the leaf does not chain to ca.crt":        {fault: "foreign leaf", created: 2, fails: `[region-b] the leaf of tls.crt does not chain to ca.crt "CN=t1 root"`},
		"the leaf is not the requested one":        {fault: "other name", created: 2, fails: "[region-b] the leaf of tls.crt names [clustermesh-apiserver.cilium.io], want net-g16-"},
		"ca.crt is empty":                          {fault: "no ca.crt", created: 2, fails: "[region-b] ca.crt holds no certificate"},
		"ca.crt holds more than the root":          {fault: "ca bundle", created: 2, fails: "[region-b] ca.crt holds 2 certificates, want the one root"},
		"the Secret is of another issuer":          {fault: "other issuer", created: 2, fails: `[region-b] the Secret mesh-issuer names the issuer "ClusterIssuer" "openbao-internal"`},
		"tls.crt holds no certificate":             {fault: "no tls.crt", created: 2, fails: "[region-b] tls.crt holds a block PRIVATE KEY that is no certificate"},
		"the namespace is not deleted in a region": {fault: "delete refused", created: 2, fails: "Unable to connect to the server: EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &issuerWorld{t: t, clock: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), fault: tc.fault, reads: map[string]int{}}
			w.root, w.rootPM = w.issue("t1 root", "", nil)
			c := meshIssuerCheck{kubectl: w.kubectl, now: func() time.Time { return w.clock },
				wait: func(_ context.Context, d time.Duration) error { w.clock = w.clock.Add(d); return nil }}
			ids, regions := tc.regions, []kube.Region{}
			if ids == nil {
				ids = both
			}
			for _, id := range ids {
				regions = append(regions, kube.Region{ID: id})
			}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			m := &Manifest{Checks: []ManifestCheck{entry(meshIssuerID, StateExpectedFail)}}
			r.runChecks(context.Background(), m, []Check{c}, &CheckContext{RunIn: RunInCloud, Regions: regions}, true)
			res := r.run.Checks[0]
			if (res.Status == Pass) != (tc.fails == "") || !strings.Contains(res.Reason, tc.fails) {
				t.Errorf("the check is %s (%s), want the reason %q", res.Status, res.Reason, tc.fails)
			}
			want := []string{}
			for _, region := range both[:tc.created] {
				want = append(want, "namespace "+region, "certificate "+region)
			}
			for _, region := range both[:tc.created] {
				want = append(want, "delete "+region)
			}
			if strings.Join(w.calls, ", ") != strings.Join(want, ", ") {
				t.Errorf("the writes are %v, want %v", w.calls, want)
			}
			if tc.fails == "" {
				sum := sha256.Sum256(w.root.cert.Raw)
				fp := "CN=t1 root sha256:" + hex.EncodeToString(sum[:])
				for _, s := range r.run.Steps {
					if s.ID == meshIssuerID+".4" && (s.Evidence["region-a"] != fp || (len(regions) == 2) != (s.Evidence["region-b"] == fp)) {
						t.Errorf("step 4 recorded %v, want the root %s in every region", s.Evidence, fp)
					}
				}
			}
		})
	}
}
