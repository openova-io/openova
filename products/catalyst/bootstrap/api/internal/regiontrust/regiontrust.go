// Package regiontrust gives the follower regions of a new Sovereign the trust
// they cannot fetch by themselves before the regions are joined: the first
// signature of a follower's certificate authority, and each region's public
// OpenBao listener authority, in the network registry of its peers.
//
// Why the parent carries it. A follower asks the primary region for that
// signature under public names, https://bao-<region>.<domain>, in both
// directions. Those names have certificates only once the DNS zone is
// delegated; the zone is delegated once the name server of every region
// answers; a follower's name server answers once it holds the zone-transfer
// key; that key is made once every region's OpenBao accepts the primary; and
// that travels over the mesh, whose certificates the unsigned authority would
// issue. The parent reaches the API server of every region from the start of
// phase 1 and needs none of it.
//
// What it uses. In each region, the service account openbao-pki-bootstrap and
// the auth role its own Job logs in with, through the API server's proxy to
// the Service openbao. The keys stay in the stores: only a signing request and
// a certificate, both public, pass through the parent. A name is signed only
// when the follower's own Services, the primary's list of peers and the
// primary's root agree on it, so a follower never gets another region's name.
// The lifetime and the login are the parent's own (terms), never the follower's.
// The same three agree before a listener authority goes to a peer. The parent
// writes no bundle: the region's own CronJob openbao-listener-ca owns it and
// takes from the registry what it cannot fetch yet.
package regiontrust

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// The names platform/openbao/chart renders.
const (
	namespace      = "openbao"
	bootstrapName  = "openbao-pki-bootstrap" // the Job's label and its service account
	audience       = "openbao"
	proxiedService = "https:openbao:8202"
	regionLabel    = "openova.io/region"
	componentLabel = "catalyst.openova.io/component"
	ownService     = "openbao-region-service"
	peerService    = "openbao-region-service-stub"
	ownCA          = "openbao-listener-ca"
	caKey          = "ca.crt"
	tokenSeconds   = int64(600)
)

// terms are the lifetime of a region's authority and the login of the Job.
type terms struct{ ttl, authPath, role string }

// chartTerms are the ones platform/openbao/chart renders in every region. The
// parent signs and logs in with these alone: what a follower's Job states is
// under the control of whoever controls the follower.
var chartTerms = terms{ttl: "8760h", authPath: "kubernetes", role: "pki-bootstrap"}

// authorityName is the common name of the authority a region issues with.
func authorityName(domain, region string) string { return domain + " " + region + " intermediate" }

// errNotYet marks a state that the installation itself still changes: it is
// logged and left to the next pass, never shown as a warning.
var errNotYet = errors.New("not there yet")

// Region is one region's cluster. Key is the parent's own name of it, for
// logs only; the region's identity is read from the cluster. Dynamic is the
// client the network registry is delivered with.
type Region struct {
	Key     string
	Client  kubernetes.Interface
	Dynamic func() (dynamic.Interface, error)
}

// Exchange is one pass over the regions of a deployment.
type Exchange struct {
	DeploymentID string
	Primary      Region
	Followers    []Region
	CallTimeout  time.Duration
	Log          *slog.Logger
	Emit         func(level, message string)
}

type member struct {
	Region
	id    string
	peers []string
	ca    string
}

// Run signs what a follower's Job waits for and hands each region the listener
// authorities of its peers. Best effort: what is not ready is left to the next
// pass; a signed authority is never replaced.
func (x Exchange) Run(ctx context.Context) {
	primary, err := x.member(ctx, x.Primary)
	if err != nil {
		x.report(x.Primary.Key, "read the region's OpenBao identity", err)
		return
	}
	members, claims := []member{primary}, map[string]int{primary.id: 1}
	for _, f := range x.Followers {
		if f.Client == nil {
			x.report(f.Key, "reach the region", fmt.Errorf("the cluster client: %w", errNotYet))
			continue
		}
		m, err := x.member(ctx, f)
		if err != nil {
			x.report(f.Key, "read the region's OpenBao identity", err)
			continue
		}
		members = append(members, m)
		claims[m.id]++
	}
	vouched := map[string]string{}
	if claims[primary.id] == 1 {
		vouched[primary.id] = primary.ca
	}
	for _, m := range members[1:] {
		if claims[m.id] > 1 {
			x.report(m.Key, "sign the region's authority", fmt.Errorf("%d clusters say they are region %q: refused", claims[m.id], m.id))
			continue
		}
		idle, err := x.sign(ctx, primary, m)
		if err != nil {
			x.report(m.Key, "sign the region's authority", err)
			continue
		}
		if err := x.vouch(ctx, primary, m); err != nil {
			if idle != "" {
				err = fmt.Errorf("%w; nothing was signed: %s", err, idle)
			}
			x.report(m.Key, "vouch for the region's listener authority", err)
			continue
		}
		vouched[m.id] = m.ca
	}
	for _, m := range members {
		if err := x.deliver(ctx, m, vouched); err != nil {
			x.report(m.Key, "deliver the peers' listener authorities", err)
		}
	}
}

func (x Exchange) report(region, what string, err error) {
	if errors.Is(err, errNotYet) || apierrors.IsNotFound(err) {
		x.Log.Info("regiontrust: waiting", "id", x.DeploymentID, "region", region, "step", what, "why", err.Error())
		return
	}
	x.Log.Warn("regiontrust: failed, tried again at the next pass", "id", x.DeploymentID, "region", region, "step", what, "err", err)
	x.emit("warn", fmt.Sprintf("Region trust: region %q: could not %s: %v", region, what, err))
}

func (x Exchange) emit(level, message string) {
	if x.Emit != nil {
		x.Emit(level, message)
	}
}

// member reads who the region is and who its peers are from the Services its
// own OpenBao release renders, and its public listener authority.
func (x Exchange) member(ctx context.Context, r Region) (member, error) {
	m := member{Region: r}
	ctx, cancel := context.WithTimeout(ctx, x.CallTimeout)
	defer cancel()
	list, err := r.Client.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{LabelSelector: componentLabel + " in (" + ownService + "," + peerService + ")"})
	if err != nil {
		return m, fmt.Errorf("list the Services of namespace %s: %w", namespace, err)
	}
	for i := range list.Items {
		id := list.Items[i].Labels[regionLabel]
		switch {
		case id == "":
		case list.Items[i].Labels[componentLabel] == peerService:
			m.peers = append(m.peers, id)
		case m.id != "" && m.id != id:
			return m, fmt.Errorf("two own regions, %q and %q", m.id, id)
		default:
			m.id = id
		}
	}
	if m.id == "" {
		return m, fmt.Errorf("the region Service of OpenBao: %w", errNotYet)
	}
	slices.Sort(m.peers)
	cm, err := r.Client.CoreV1().ConfigMaps(namespace).Get(ctx, ownCA, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return m, fmt.Errorf("read ConfigMap %s: %w", ownCA, err)
	}
	if err == nil {
		m.ca = authorities(cm.Data[caKey])
	}
	return m, nil
}

// vouch: the primary lists the follower as its peer, and the authority the
// follower issues with is signed by the primary's root for that very region, in
// the domain of that root. A follower the primary's root did not sign is not a
// region of this Sovereign, whatever name it gives.
func (x Exchange) vouch(ctx context.Context, primary, f member) error {
	if !slices.Contains(primary.peers, f.id) {
		return fmt.Errorf("the primary region does not list the region as its peer: %w", errNotYet) // sign refuses it aloud
	}
	root, err := store{x, primary.Client}.certificate(ctx, "pki-root/ca/pem")
	if err != nil {
		return fmt.Errorf("the root of the primary region: %w", err)
	}
	own, err := store{x, f.Client}.certificate(ctx, "pki/ca/pem")
	if err != nil {
		return fmt.Errorf("the authority of the region: %w", err)
	}
	if err := own.CheckSignatureFrom(root); err != nil {
		return fmt.Errorf("the authority of the region is not of the primary region's root: %w: refused", err)
	}
	domain, ok := strings.CutSuffix(root.Subject.CommonName, " root")
	if want := authorityName(domain, f.id); !ok || own.Subject.CommonName != want {
		return fmt.Errorf("the authority of the region is %q, the root of the primary region is %q and the region is %q: refused", own.Subject.CommonName, root.Subject.CommonName, f.id)
	}
	return nil
}

// deliver puts the vouched listener authorities of m's peers in the network
// registry m holds.
func (x Exchange) deliver(ctx context.Context, m member, vouched map[string]string) error {
	peers, missing := map[string]string{}, []string{}
	for _, p := range m.peers {
		switch {
		case p == m.id:
		case vouched[p] != "":
			peers[p] = vouched[p]
		default:
			missing = append(missing, p)
		}
	}
	var wait error
	if len(missing) > 0 {
		wait = fmt.Errorf("no vouched listener authority of region %v: %w", missing, errNotYet)
	}
	if len(peers) == 0 {
		return wait
	}
	if m.Dynamic == nil {
		return errors.New("the region has no client for its network registry")
	}
	dyn, err := m.Dynamic()
	if err != nil {
		return fmt.Errorf("the client of the network registry: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, x.CallTimeout)
	defer cancel()
	added, err := lifecycle.DeliverPeerAuthorities(ctx, dyn, peers)
	if err != nil {
		return fmt.Errorf("the network registry: %w", err)
	}
	if len(added) > 0 {
		x.emit("info", fmt.Sprintf("Region trust: the network registry of region %q carries the OpenBao listener authority of %s", m.id, strings.Join(added, ", ")))
	}
	return wait
}

// request is what the follower's waiting Job asks for.
type request struct {
	domain, region string
	terms
}

// waiting reads the request from the follower's Job. The Job is deleted when
// it ends, so a region without one waits for nothing.
func (x Exchange) waiting(ctx context.Context, f member) (request, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, x.CallTimeout)
	defer cancel()
	jobs, err := f.Client.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + bootstrapName})
	if err != nil {
		return request{}, false, fmt.Errorf("list the Jobs of namespace %s: %w", namespace, err)
	}
	for i := range jobs.Items {
		env := environment(&jobs.Items[i])
		if env["PRIMARY_ADDR"] == "" || jobs.Items[i].DeletionTimestamp != nil {
			continue
		}
		r := request{domain: env["DOMAIN"], region: env["REGION"], terms: terms{ttl: env["INTERMEDIATE_TTL"], authPath: env["BAO_K8S_AUTH_PATH"], role: env["BAO_ROLE"]}}
		if r.domain == "" || r.region == "" || r.ttl == "" || r.authPath == "" || r.role == "" {
			return r, false, fmt.Errorf("the Job %s names no domain, region, lifetime or login", jobs.Items[i].Name)
		}
		return r, true, nil
	}
	return request{}, false, nil
}

func environment(job *batchv1.Job) map[string]string {
	env := map[string]string{}
	for _, c := range job.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			env[e.Name] = e.Value
		}
	}
	return env
}

// sign gives the follower the authorities its waiting Job asks for. When there
// is nothing to sign it returns why, for the log of a region that still waits.
func (x Exchange) sign(ctx context.Context, primary, f member) (idle string, err error) {
	req, ok, err := x.waiting(ctx, f)
	if err != nil {
		return "", err
	}
	if !ok {
		return "no Job of the region asks for an authority", nil
	}
	if req.region != f.id || !slices.Contains(primary.peers, f.id) {
		return "", fmt.Errorf("the Job asks for region %q, the cluster is region %q and the peers of the primary region are %v: refused", req.region, f.id, primary.peers)
	}
	if req.terms != chartTerms {
		return "", fmt.Errorf("the Job asks for an authority of %s with the login %s/%s, the parent has one signed for %s with the login %s/%s only: refused",
			req.ttl, req.authPath, req.role, chartTerms.ttl, chartTerms.authPath, chartTerms.role)
	}
	from, to := store{x, f.Client}, store{x, primary.Client}
	names := map[string]string{"pki": authorityName(req.domain, req.region), "pki-partner": req.domain + " " + req.region + " partner intermediate"}
	var empty []string
	for _, mount := range []string{"pki", "pki-partner"} {
		has, err := from.hasIssuer(ctx, mount)
		if err != nil {
			return "", err
		}
		if !has {
			empty = append(empty, mount)
		}
	}
	if len(empty) == 0 {
		return "its store holds both authorities", nil
	}
	// The primary first: a request made in the follower leaves a key there.
	if err := to.isRootOf(ctx, req.domain); err != nil {
		return "", err
	}
	signer, err := to.login(ctx)
	if err != nil {
		return "", fmt.Errorf("log in at the primary region: %w", err)
	}
	defer to.revoke(ctx, signer)
	asker, err := from.login(ctx)
	if err != nil {
		return "", fmt.Errorf("log in at the region: %w", err)
	}
	defer from.revoke(ctx, asker)
	for _, mount := range empty {
		if err := signMount(ctx, from, to, asker, signer, mount, names[mount]); err != nil {
			return "", err
		}
		x.emit("info", fmt.Sprintf("Region trust: the primary region signed %q", names[mount]))
	}
	return "", nil
}

func signMount(ctx context.Context, from, to store, asker, signer, mount, name string) error {
	// pki/ gets the root's public certificate with its own: cert-manager writes
	// the top of the chain into ca.crt, and the regions' meshes trust that one
	// authority. The partner mount stays alone (PRD-504). The root is read
	// before the request, because a request leaves a key in the mount.
	var root *x509.Certificate
	if mount == "pki" {
		var err error
		if root, err = to.certificate(ctx, "pki-root/ca/pem"); err != nil {
			return err
		}
	}
	csr, err := from.write(ctx, asker, mount+"/intermediate/generate/internal", "csr",
		map[string]any{"common_name": name, "key_type": "ec", "key_bits": 256})
	if err != nil {
		return err
	}
	cert, err := to.write(ctx, signer, "pki-root/root/sign-intermediate", "certificate",
		map[string]any{"csr": csr, "common_name": name, "ttl": chartTerms.ttl})
	if err != nil {
		return err
	}
	if root != nil {
		cert = strings.TrimSpace(cert) + "\n" + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
	}
	// The store refuses a certificate that is not of a key it holds.
	_, err = from.write(ctx, asker, mount+"/intermediate/set-signed", "", map[string]any{"certificate": cert})
	return err
}

// store is a region's OpenBao behind that region's API server.
type store struct {
	x      Exchange
	client kubernetes.Interface
}

// call sends one request; a status OpenBao answers is no error here. The body
// of an answer never reaches a log: it may hold a token.
func (s store) call(ctx context.Context, method, path, token string, list bool, in any) (int, []byte, error) {
	c := s.client.CoreV1().RESTClient()
	if rc, ok := c.(*rest.RESTClient); c == nil || (ok && rc == nil) {
		return 0, nil, errors.New("the cluster client has no REST client")
	}
	ctx, cancel := context.WithTimeout(ctx, s.x.CallTimeout)
	defer cancel()
	r := c.Verb(method).Namespace(namespace).Resource("services").Name(proxiedService).SubResource("proxy").Suffix("v1", path)
	if token != "" {
		r = r.SetHeader("X-Vault-Token", token)
	}
	if list {
		r = r.Param("list", "true")
	}
	if in != nil {
		body, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		r = r.SetHeader("Content-Type", "application/json").Body(body)
	}
	code := 0
	res := r.Do(ctx)
	raw, err := res.StatusCode(&code).Raw()
	if code == 0 {
		return 0, nil, fmt.Errorf("OpenBao through the API server: %w", err)
	}
	return code, raw, nil
}

type answer struct {
	Kind   string         `json:"kind"`
	Errors *[]string      `json:"errors"`
	Data   map[string]any `json:"data"`
	Auth   struct {
		ClientToken string `json:"client_token"`
	} `json:"auth"`
}

// refusal is an answer other than the one asked for, in the store's words. An
// API server that has no ready OpenBao behind the Service answers for itself.
// A mount that is not made yet (404) and a store that is sealed or starting
// (5xx) are states the installation still changes.
func refusal(path string, code int, raw []byte) error {
	who, why := "the API server", ""
	var a answer
	if json.Unmarshal(raw, &a) == nil && a.Errors != nil {
		who, why = "OpenBao", ": "+strings.Join(*a.Errors, "; ")
	}
	if code >= http.StatusInternalServerError || code == http.StatusNotFound {
		return fmt.Errorf("%s: %s answers %d%s (%w)", path, who, code, why, errNotYet)
	}
	return fmt.Errorf("%s: %s answers %d%s", path, who, code, why)
}

// hasIssuer: the mount holds an authority it can issue with, a certificate
// whose key it has. OpenBao answers an empty list with 404 and an empty list of
// errors, but with 200 and no keys when the answer carries a warning, and it
// warns of the parameter "timeout" that client-go adds to every request of a
// client with a timeout. So the status alone says nothing about the list. A
// mount that does not exist names an error.
func (s store) hasIssuer(ctx context.Context, mount string) (bool, error) {
	path := mount + "/issuers"
	code, raw, err := s.call(ctx, http.MethodGet, path, "", true, nil)
	if err != nil {
		return false, err
	}
	if code == http.StatusOK {
		var list struct {
			Data *struct {
				KeyInfo map[string]struct {
					KeyID string `json:"key_id"`
				} `json:"key_info"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &list); err != nil || list.Data == nil {
			return false, fmt.Errorf("%s: the answer is no list of OpenBao", path)
		}
		for _, issuer := range list.Data.KeyInfo {
			if issuer.KeyID != "" {
				return true, nil
			}
		}
		return false, nil
	}
	var a answer
	if code == http.StatusNotFound && json.Unmarshal(raw, &a) == nil && a.Kind == "" && a.Errors != nil && len(*a.Errors) == 0 {
		return false, nil
	}
	return false, refusal(path, code, raw)
}

// certificate reads the public certificate a mount issues with. A mount that
// has none yet answers without one.
func (s store) certificate(ctx context.Context, path string) (*x509.Certificate, error) {
	code, raw, err := s.call(ctx, http.MethodGet, path, "", false, nil)
	if err != nil {
		return nil, err
	}
	b, _ := pem.Decode(raw)
	if code != http.StatusOK || b == nil {
		return nil, errNotYet
	}
	return x509.ParseCertificate(b.Bytes)
}

// isRootOf: the store holds the root of this very domain.
func (s store) isRootOf(ctx context.Context, domain string) error {
	cert, err := s.certificate(ctx, "pki-root/ca/pem")
	if err != nil {
		return fmt.Errorf("the root of the primary region: %w", err)
	}
	if cert.Subject.CommonName != domain+" root" {
		return fmt.Errorf("the root of the primary region is %q, the region asks for domain %q: refused", cert.Subject.CommonName, domain)
	}
	return nil
}

// login takes a token of the Job's own service account, for the audience of
// OpenBao only, to the auth role the chart gives that Job.
func (s store) login(ctx context.Context) (string, error) {
	tctx, cancel := context.WithTimeout(ctx, s.x.CallTimeout)
	defer cancel()
	seconds := tokenSeconds
	tr, err := s.client.CoreV1().ServiceAccounts(namespace).CreateToken(tctx, bootstrapName,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{Audiences: []string{audience}, ExpirationSeconds: &seconds}}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("a token of service account %s: %w", bootstrapName, err)
	}
	path := "auth/" + chartTerms.authPath + "/login"
	code, raw, err := s.call(ctx, http.MethodPost, path, "", false, map[string]any{"role": chartTerms.role, "jwt": tr.Status.Token})
	if err != nil {
		return "", err
	}
	var a answer
	if code != http.StatusOK || json.Unmarshal(raw, &a) != nil || a.Auth.ClientToken == "" {
		// The reconciler of the region binds the role after OpenBao starts.
		return "", fmt.Errorf("%w (%w)", refusal(path, code, raw), errNotYet)
	}
	return a.Auth.ClientToken, nil
}

func (s store) revoke(ctx context.Context, token string) {
	// The token ends by itself in minutes when this call does not arrive.
	_, _, _ = s.call(ctx, http.MethodPost, "auth/token/revoke-self", token, false, map[string]any{})
}

// write posts in and returns the named string of the answer.
func (s store) write(ctx context.Context, token, path, field string, in map[string]any) (string, error) {
	code, raw, err := s.call(ctx, http.MethodPost, path, token, false, in)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK && code != http.StatusNoContent {
		return "", refusal(path, code, raw)
	}
	if field == "" {
		return "", nil
	}
	var a answer
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("%s: the answer is no JSON", path)
	}
	v, _ := a.Data[field].(string)
	if v == "" {
		return "", fmt.Errorf("%s: the answer holds no %s", path, field)
	}
	return v, nil
}

// authorities returns the certificates of an authority in raw and nothing else.
func authorities(raw string) string {
	var out strings.Builder
	for left := []byte(raw); ; {
		var b *pem.Block
		if b, left = pem.Decode(left); b == nil {
			return out.String()
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		if cert, err := x509.ParseCertificate(b.Bytes); err == nil && cert.IsCA {
			out.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b.Bytes}))
		}
	}
}
