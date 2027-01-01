package capools

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
)

// `sovereign-ops actor-pools` is the birth of the three signing pools by which
// the Substrate knows its actors: the pool that signs an actor's token
// (actor-id-jwt-pool), the CA of an actor's certificate (actor-id-ca-pool) and
// the CA with which the egress proxy opens an actor's TLS (egress-mitm-ca-pool).
//
// Several workloads must hold the same pool, and OpenBao lets a ServiceAccount
// read its own subtree only. So the pools are born once as one document in the
// subtree of the birth ServiceAccount (the master), and every reader gets a
// copy of the parts it reads, and no other part. The role secrets-birth cannot
// read; the master is read back with the role workload, as the same
// ServiceAccount. A run that ends between two copies is therefore finished by
// the next one with the same keys: the copies are always made from the master
// that is in the store, never from memory, and every write is create-only.

const (
	// The keys of the master document. actorCA and mitmCA are localca pools.
	actorJWT = "actor-id-jwt-pool"
	actorCA  = "actor-id-ca-pool"
	mitmCA   = "egress-mitm-ca-pool"

	// actorEntry is the name of the entry in every subtree.
	actorEntry = "actor-pools"
	// syncedPath is where the ExternalSecret of the one reader that takes the
	// Kubernetes API and no file reads its copy, in the mount "secret".
	syncedPath = "openova/apps/%s/" + mitmCA
)

var dnsName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// actorConfig is what the Job gives the program: the store, the namespace and
// the ServiceAccounts, whose names the charts choose.
type actorConfig struct {
	addr, jwtFile, birthRole, readRole string
	namespace                          string
	birthSA, apiSA, idpSA, egressSA    string
}

func actorConfigFrom(args []string, getenv func(string) string) (actorConfig, error) {
	c := actorConfig{
		addr:      strings.TrimRight(getenv("BAO_ADDR"), "/"),
		jwtFile:   getenv("JWT_FILE"),
		birthRole: getenv("BAO_ROLE"),
		readRole:  getenv("BAO_READ_ROLE"),
		namespace: getenv("NAMESPACE"),
		birthSA:   getenv("BIRTH_SERVICE_ACCOUNT"),
		apiSA:     getenv("API_SERVER_SERVICE_ACCOUNT"),
		idpSA:     getenv("IDP_SERVER_SERVICE_ACCOUNT"),
		egressSA:  getenv("EGRESS_SERVICE_ACCOUNT"),
	}
	if len(args) != 0 {
		return c, errors.New("usage: actor-pools (no argument)")
	}
	if c.addr == "" || c.jwtFile == "" || c.birthRole == "" || c.readRole == "" {
		return c, errors.New("BAO_ADDR, JWT_FILE, BAO_ROLE and BAO_READ_ROLE must be set")
	}
	seen := map[string]bool{}
	for _, sa := range []string{c.birthSA, c.apiSA, c.idpSA, c.egressSA} {
		if !dnsName.MatchString(sa) || seen[sa] {
			return c, fmt.Errorf("ServiceAccount %q: not a name, or given twice", sa)
		}
		seen[sa] = true
	}
	if !dnsName.MatchString(c.namespace) {
		return c, fmt.Errorf("NAMESPACE %q: not a name", c.namespace)
	}
	return c, nil
}

// ActorPoolsMain is the subcommand actor-pools.
func ActorPoolsMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c, err := actorConfigFrom(args, os.Getenv)
	if err != nil {
		return nil, err
	}
	client := storetls.New(30*time.Second, os.Getenv("BAO_CACERT"))
	return untilDone(ctx, retry, stderr, func() ([]string, error) { return actorAttempt(ctx, c, client) })
}

// entry is one document of the store.
type entry struct {
	mount, path string
	data        map[string]string
}

// actorAttempt makes the master when it was never made, then every copy that
// was never made.
func actorAttempt(ctx context.Context, c actorConfig, client *http.Client) ([]string, error) {
	birth, err := login(ctx, client, c.addr, c.birthRole, c.jwtFile)
	if err != nil {
		return nil, err
	}
	master := entry{mount: "mounted", path: c.own(c.birthSA)}
	line, err := createOnce(ctx, birth, master, newActorPools)
	if err != nil {
		return nil, err
	}
	evidence := []string{line}

	read, err := login(ctx, client, c.addr, c.readRole, c.jwtFile)
	if err != nil {
		return nil, err
	}
	data, err := read.value(ctx, master.mount, master.path)
	if err != nil {
		return nil, err
	}
	copies, err := c.copies(data)
	if err != nil {
		return nil, fmt.Errorf("mounted/%s: %w", master.path, err)
	}
	for _, e := range copies {
		line, err := createOnce(ctx, birth, e, func() (map[string]string, error) { return e.data, nil })
		if err != nil {
			return nil, err
		}
		evidence = append(evidence, line)
	}
	return evidence, nil
}

// value is the newest version of an entry.
func (s store) value(ctx context.Context, mount, path string) (map[string]string, error) {
	var doc struct {
		Data struct {
			Data map[string]string `json:"data"`
		} `json:"data"`
	}
	what := "read back " + mount + "/" + path
	if found, err := s.call(ctx, what, http.MethodGet, "/v1/"+mount+"/data/"+path, nil, &doc); err != nil {
		return nil, err
	} else if !found {
		return nil, fmt.Errorf("%s: the answer is status 404", what)
	}
	return doc.Data.Data, nil
}

func createOnce(ctx context.Context, s store, e entry, data func() (map[string]string, error)) (string, error) {
	n, err := s.version(ctx, e.mount, e.path)
	if err != nil {
		return "", err
	}
	if n > 0 {
		return fmt.Sprintf("%s/%s is there, version %d; left as it is", e.mount, e.path, n), nil
	}
	d, err := data()
	if err != nil {
		return "", err
	}
	if err := s.create(ctx, e.mount, e.path, d); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%s created", e.mount, e.path), nil
}

// own is the entry in a ServiceAccount's own subtree.
func (c actorConfig) own(sa string) string {
	return c.namespace + "/sa/" + sa + "/" + actorEntry
}

// copies is what each reader gets. The egress proxy gets the public root of the
// actors' CA, and the CA it signs with as a PEM pair.
func (c actorConfig) copies(master map[string]string) ([]entry, error) {
	if master[actorJWT] == "" {
		return nil, errors.New("holds no " + actorJWT)
	}
	actorRoot, _, err := pemOf(master[actorCA])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", actorCA, err)
	}
	mitmRoot, mitmKey, err := pemOf(master[mitmCA])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", mitmCA, err)
	}
	return []entry{
		{"mounted", c.own(c.apiSA), map[string]string{actorJWT: master[actorJWT], actorCA: master[actorCA]}},
		{"mounted", c.own(c.idpSA), map[string]string{actorJWT: master[actorJWT]}},
		{"mounted", c.own(c.egressSA), map[string]string{
			"actor-id-ca.crt": actorRoot, "egress-mitm-tls.crt": mitmRoot, "egress-mitm-tls.key": mitmKey}},
		{"secret", fmt.Sprintf(syncedPath, c.namespace), map[string]string{"pool": master[mitmCA]}},
	}, nil
}

// pemOf is the active CA of a pool as PEM: its certificate and its key.
func pemOf(raw string) (cert, key string, err error) {
	var p pool
	if json.Unmarshal([]byte(raw), &p) != nil { // the error could quote the value
		return "", "", errors.New("is not a pool")
	}
	for _, a := range p.CAs {
		if a.ID == p.ActiveForSigning {
			return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.RootCertificateDER})),
				string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: a.SigningKeyPKCS8})), nil
		}
	}
	return "", "", errors.New("has no active CA")
}

// jwtPool and jwtAuthority are the Substrate's jwt pool, as pool and ca are its
// localca.Pool.
type jwtPool struct {
	Authorities      []jwtAuthority
	ActiveForSigning string
}

type jwtAuthority struct {
	ID              string
	Algorithm       string
	SigningKeyPKCS8 []byte
}

// newActorPools makes the master document, with the algorithms of upstream's
// installer: ES256 for the tokens, ED25519 for the actors' CA, and ECDSA P-256
// for the CA whose certificates every TLS client of an actor must accept.
func newActorPools() (map[string]string, error) {
	tokenKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(tokenKey)
	if err != nil {
		return nil, err
	}
	tokens, err := json.Marshal(jwtPool{Authorities: []jwtAuthority{{ID: poolID, Algorithm: "ES256", SigningKeyPKCS8: der}}, ActiveForSigning: poolID})
	if err != nil {
		return nil, err
	}
	actors, err := newPool(time.Now())
	if err != nil {
		return nil, err
	}
	mitmKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	mitm, err := poolOf(time.Now(), mitmKey)
	if err != nil {
		return nil, err
	}
	return map[string]string{actorJWT: string(tokens), actorCA: actors, mitmCA: mitm}, nil
}
