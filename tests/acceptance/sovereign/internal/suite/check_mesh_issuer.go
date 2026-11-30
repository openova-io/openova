package suite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check NET-G16, the mesh issuer: in every region a certificate from the
// cert-manager ClusterIssuer sovereign-mesh-ca becomes Ready, and all of them
// chain to one root. The mesh takes its certificates from that issuer, and the
// trust it gives a peer region is the ca.crt of its own Secrets, so the ca.crt
// of every issued Secret must be the Sovereign's one root, byte for byte the
// same in every region (the contract of the mesh authority, clause 2). The
// issuer is rendered by bp-cert-manager-issuers
// (templates/clusterissuer-openbao-internal.yaml) and signs at role mesh of
// pki/ in the region's own OpenBao (bp-openbao). The check:
//  1. reads ClusterIssuer sovereign-mesh-ca in every region: its condition
//     Ready is True;
//  2. creates in every region a namespace net-g16-<run> of its own and in it
//     Certificate mesh-issuer from that issuer, for one name below
//     mesh.cilium.io, one hour, ECDSA P-256;
//  3. waits until the Certificate of every region is Ready, at most 5
//     minutes; one whose condition Issuing is False with reason Failed has
//     failed (cert-manager tries again only after its backoff of an hour);
//  4. reads of each Secret mesh-issuer tls.crt, ca.crt and the two issuer
//     annotations, never tls.key, and judges: the Secret names ClusterIssuer
//     sovereign-mesh-ca; ca.crt is one certificate, a CA that signed itself;
//     the first certificate of tls.crt names the requested name and verifies
//     to ca.crt through the other certificates of tls.crt; ca.crt is byte for
//     byte the ca.crt of the first region that passed;
//  5. deletes the namespace in every region it sent a create to, also when
//     the create returned an error, whatever happened before.
//
// The namespace takes the Certificate, its CertificateRequest and the Secret
// with it. OpenBao keeps its record of the issued leaf until a tidy.
const (
	meshIssuerID    = "NET-G16"
	meshIssuerName  = "sovereign-mesh-ca"
	meshIssuerCert  = "mesh-issuer" // the Certificate and its Secret
	meshIssuerKind  = "clusterissuers.cert-manager.io"
	meshIssuerCerts = "certificates.cert-manager.io"
	meshIssuerLimit = 5 * time.Minute
	meshIssuerPoll  = 5 * time.Second
	// meshIssuerFields is what step 4 reads of the Secret, joined by "|".
	meshIssuerFields = `jsonpath={.data.tls\.crt}{"|"}{.data.ca\.crt}{"|"}` +
		`{.metadata.annotations.cert-manager\.io/issuer-kind}{"|"}{.metadata.annotations.cert-manager\.io/issuer-name}`
)

// meshIssuerCertificate is the Certificate the check creates: namespace, name,
// secret name, common name, DNS name, issuer.
const meshIssuerCertificate = `{"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
  "metadata": {"namespace": %q, "name": %q, "labels": {"app.kubernetes.io/managed-by": "acceptance-suite"}},
  "spec": {"secretName": %q, "commonName": %q, "dnsNames": [%q], "duration": "1h",
    "privateKey": {"algorithm": "ECDSA", "size": 256},
    "issuerRef": {"group": "cert-manager.io", "kind": "ClusterIssuer", "name": %q}}}`

type meshIssuerCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error // waits d, or until ctx ends
}

func init() {
	RegisterCheck(meshIssuerCheck{kubectl: kube.Region.Run, now: time.Now, wait: rebootWait})
}

func (meshIssuerCheck) ID() string { return meshIssuerID }

// object reads one object as JSON.
func (c meshIssuerCheck) object(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, append(append([]string{"get"}, args...), "-o", "json")...)
	if err != nil {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("[%s] decode %s: %w", region.ID, strings.Join(args, " "), err)
	}
	return o, nil
}

func (c meshIssuerCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	ns := "net-g16-" + strings.ToLower(NewRunID(c.now()))
	host := ns + ".mesh.cilium.io"
	created := []kube.Region{}

	ok := checkStep(rec, meshIssuerID, 1, "ClusterIssuer "+meshIssuerName+" is Ready in every region", func(ev Evidence) error {
		wrong := []string{}
		for _, region := range cc.Regions {
			o, err := c.object(ctx, region, meshIssuerKind, meshIssuerName)
			if err != nil {
				return err
			}
			s, reason, msg, _ := o.Condition("Ready")
			ev[region.ID] = s + " " + reason + ": " + msg
			if s != "True" {
				wrong = append(wrong, fmt.Sprintf("[%s] ClusterIssuer %s is not Ready (%q %s: %s)", region.ID, meshIssuerName, s, reason, msg))
			}
		}
		if len(wrong) > 0 {
			return errors.New(strings.Join(wrong, "; "))
		}
		return nil
	})
	ok = ok && checkStep(rec, meshIssuerID, 2, "a namespace "+ns+" and Certificate "+meshIssuerCert+" from "+meshIssuerName+" in it are created in every region", func(ev Evidence) error {
		ev["namespace"], ev["name"] = ns, host
		for _, region := range cc.Regions {
			// a create whose answer is lost may still have stored the namespace:
			// step 5 deletes in every region a create was sent to (--ignore-not-found)
			created = append(created, region)
			if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
				return err
			}
			manifest := fmt.Sprintf(meshIssuerCertificate, ns, meshIssuerCert, meshIssuerCert, host, host, meshIssuerName)
			if _, err := c.kubectl(region, ctx, strings.NewReader(manifest), "create", "-f", "-"); err != nil {
				return err
			}
		}
		return nil
	})
	ok = ok && checkStep(rec, meshIssuerID, 3, "the Certificate of every region is Ready within "+meshIssuerLimit.String(), func(ev Evidence) error {
		return c.waitReady(ctx, cc.Regions, ns, ev)
	})
	if ok {
		checkStep(rec, meshIssuerID, 4, "the certificate of every region verifies to its ca.crt, a self-signed root, the same in every region", func(ev Evidence) error {
			var first []byte
			from, wrong := "", []string{}
			for _, region := range cc.Regions {
				out, err := c.kubectl(region, ctx, nil, "get", "secret", meshIssuerCert, "-n", ns, "-o", meshIssuerFields)
				if err != nil {
					return err
				}
				ca, root, err := meshIssuerJudge(string(out), host, c.now())
				if err != nil {
					wrong = append(wrong, "["+region.ID+"] "+err.Error())
					continue
				}
				sum := sha256.Sum256(root.Raw)
				ev[region.ID] = root.Subject.String() + " sha256:" + hex.EncodeToString(sum[:])
				if first == nil {
					first, from = ca, region.ID
				} else if !bytes.Equal(ca, first) {
					wrong = append(wrong, fmt.Sprintf("[%s] ca.crt (%s) is not the ca.crt of %s (%s)", region.ID, ev[region.ID], from, ev[from]))
				}
			}
			if len(wrong) > 0 {
				return errors.New(strings.Join(wrong, "; "))
			}
			return nil
		})
	}
	if len(created) > 0 {
		checkStep(rec, meshIssuerID, 5, "the namespace "+ns+" is deleted in every region", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			deleted, failed := []string{}, []string{}
			for _, region := range created {
				if _, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found"); err != nil {
					failed = append(failed, err.Error())
					continue // the namespaces of the other regions are still deleted
				}
				deleted = append(deleted, region.ID)
				ev["deleted"] = deleted
			}
			if len(failed) > 0 {
				return errors.New(strings.Join(failed, "; "))
			}
			return nil
		})
	}
	return nil
}

// waitReady reads the Certificate of every region until each is Ready, one
// has failed, or meshIssuerLimit has passed.
func (c meshIssuerCheck) waitReady(ctx context.Context, regions []kube.Region, ns string, ev Evidence) error {
	deadline, state := c.now().Add(meshIssuerLimit), map[string]string{}
	var last error
	for {
		ready := 0
		for _, region := range regions {
			o, err := c.object(ctx, region, meshIssuerCerts, meshIssuerCert, "-n", ns)
			if err != nil {
				last = err // a reading that fails is no observation
				continue
			}
			s, reason, msg, _ := o.Condition("Ready")
			state[region.ID] = s + " " + reason + ": " + msg
			ev["ready"] = state
			if s == "True" {
				ready++
			} else if is, ir, im, _ := o.Condition("Issuing"); is == "False" && ir == "Failed" {
				return fmt.Errorf("[%s] Certificate %s/%s failed: %s", region.ID, ns, meshIssuerCert, im)
			}
		}
		if ready == len(regions) {
			return nil
		}
		if !c.now().Before(deadline) {
			return fmt.Errorf("after %s %d of %d Certificates are Ready: %v (last failed reading: %v)", meshIssuerLimit, ready, len(regions), state, last)
		}
		if err := c.wait(ctx, meshIssuerPoll); err != nil {
			return err
		}
	}
}

// meshIssuerJudge judges what step 4 reads of one Secret and returns its
// ca.crt and the root in it.
func meshIssuerJudge(fields, host string, now time.Time) ([]byte, *x509.Certificate, error) {
	f := strings.Split(strings.TrimSpace(fields), "|")
	if len(f) != 4 {
		return nil, nil, fmt.Errorf("the Secret %s: %d fields read, want 4", meshIssuerCert, len(f))
	}
	if f[2] != "ClusterIssuer" || f[3] != meshIssuerName {
		return nil, nil, fmt.Errorf("the Secret %s names the issuer %q %q, want ClusterIssuer %s", meshIssuerCert, f[2], f[3], meshIssuerName)
	}
	_, chain, err := meshIssuerPEM("tls.crt", f[0])
	if err != nil {
		return nil, nil, err
	}
	ca, roots, err := meshIssuerPEM("ca.crt", f[1])
	if err != nil {
		return nil, nil, err
	}
	if len(roots) != 1 {
		return nil, nil, fmt.Errorf("ca.crt holds %d certificates, want the one root", len(roots))
	}
	root, leaf := roots[0], chain[0]
	if !root.IsCA || !bytes.Equal(root.RawSubject, root.RawIssuer) || root.CheckSignatureFrom(root) != nil {
		return nil, nil, fmt.Errorf("ca.crt is %q, issued by %q: not a root that signed itself", root.Subject, root.Issuer)
	}
	if !slices.Contains(leaf.DNSNames, host) {
		return nil, nil, fmt.Errorf("the leaf of tls.crt names %v, want %s", leaf.DNSNames, host)
	}
	pool, inter := x509.NewCertPool(), x509.NewCertPool()
	pool.AddCert(root)
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	opts := x509.VerifyOptions{Roots: pool, Intermediates: inter, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
	if _, err := leaf.Verify(opts); err != nil {
		return nil, nil, fmt.Errorf("the leaf of tls.crt does not chain to ca.crt %q: %v", root.Subject, err)
	}
	return ca, root, nil
}

// meshIssuerPEM decodes one base64 key of the Secret into its PEM text and its
// certificates; it fails on an empty key and on a block that is no certificate.
func meshIssuerPEM(key, b64 string) ([]byte, []*x509.Certificate, error) {
	text, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", key, err)
	}
	certs, rest := []*x509.Certificate{}, text
	for {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if b.Type != "CERTIFICATE" || err != nil {
			return nil, nil, fmt.Errorf("%s holds a block %s that is no certificate (%v)", key, b.Type, err)
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, nil, fmt.Errorf("%s holds no certificate", key)
	}
	return text, certs, nil
}
