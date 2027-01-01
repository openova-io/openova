package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// nightAPI reads the mothership's deployments as the owner of the nights: read only. The session is
// the one scripts/sovereign-lifecycle.sh signs (_tok); a fire and a wipe go through that script alone.
type nightAPI struct {
	url, key, owner string
	now             func() time.Time
}

// deployment is what the nights read of one. The mark is in the answer for one deployment only.
type deployment struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	FQDN      string `json:"sovereignFQDN"`
	StartedAt string `json:"startedAt"`
	Mark      string `json:"orgName"`
}

func (d deployment) gone() bool {
	return slices.Contains([]string{"", "wiped", "deleted", "gone"}, d.Status)
}

func (a *nightAPI) token() (string, error) {
	b, err := os.ReadFile(a.key)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return "", errors.New("the mothership's key is no PEM file")
	}
	var priv *rsa.PrivateKey
	if priv, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return "", errors.New("the mothership's key cannot be read")
		}
		var ok bool
		if priv, ok = k.(*rsa.PrivateKey); !ok {
			return "", errors.New("the mothership's key is no RSA key")
		}
	}
	iss, _, _ := strings.Cut(a.url, "/sovereign/")
	now := a.now().Unix()
	claims, err := json.Marshal(map[string]any{"iss": iss, "typ": "session", "email": a.owner, "sub": a.owner,
		"realm_access": map[string]any{"roles": []string{"catalyst-owner"}}, "tier": "owner", "iat": now, "exp": now + 900})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString
	text := enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(claims)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return text + "." + enc(sig), nil
}

func (a *nightAPI) get(path string, into any) error {
	if a.url == "" || a.owner == "" {
		return errors.New("the address of the mothership (-api) or the owner (SOVEREIGN_OWNER_EMAIL) is not given")
	}
	tok, err := a.token()
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, a.url+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return fmt.Errorf("the mothership does not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the mothership answers HTTP %d to %s", resp.StatusCode, "deployments"+path)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// list is every deployment; an answer that is no list is an error, never an empty list.
func (a *nightAPI) list() ([]deployment, error) {
	var raw json.RawMessage
	if err := a.get("", &raw); err != nil {
		return nil, err
	}
	var plain []deployment
	if json.Unmarshal(raw, &plain) == nil && plain != nil {
		return plain, nil
	}
	var in struct {
		Deployments *[]deployment `json:"deployments"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || in.Deployments == nil {
		return nil, errors.New("the mothership's answer is no list of deployments")
	}
	return *in.Deployments, nil
}

func (a *nightAPI) one(id string) (deployment, error) {
	var d deployment
	err := a.get("/"+id, &d)
	if err == nil && d.ID != id {
		err = fmt.Errorf("the mothership answers for %q when asked for %s", d.ID, id)
	}
	return d, err
}

var installationNumber = regexp.MustCompile(`^hw([0-9]+)\.`)

// Four fires on one parent domain in seven days (scripts/prov-preflight.sh, check 2b).
const (
	domainFires  = 4
	domainPeriod = 7 * 24 * time.Hour
)

// target names the night's new installation, once every other deployment of the mothership is a
// standing one of the configuration or is gone. It prints the outputs of the flight's step target.
func (n *nights) target(id string, api *nightAPI) error {
	r, err := n.of(id, nightStarted)
	if err != nil {
		return err
	}
	conf, err := readNightConf(n.conf)
	if err != nil {
		return err
	}
	if conf == nil {
		return fmt.Errorf("%s is not there: no night", n.conf)
	}
	past, err := n.history()
	if err != nil {
		return err
	}
	removed := map[string]bool{}
	top := conf.numberFrom - 1
	number := func(fqdn string) {
		if m := installationNumber.FindStringSubmatch(fqdn); m != nil {
			if v, err := strconv.Atoi(m[1]); err == nil {
				top = max(top, v)
			}
		}
	}
	for _, p := range past {
		number(p.FQDN)
		if p.State == nightRemoved {
			removed[p.DeploymentID] = true
		}
	}
	all, err := api.list()
	if err != nil {
		return err
	}
	protected := slices.Clone(conf.standing)
	fires := map[string]int{}
	for _, d := range all {
		number(d.FQDN)
		_, pool, _ := strings.Cut(d.FQDN, ".")
		if at, err := time.Parse(time.RFC3339, d.StartedAt); err == nil && n.now().Sub(at) < domainPeriod {
			fires[pool]++
		}
		switch {
		case d.gone() || slices.Contains(conf.standing, d.FQDN):
		case removed[d.ID]:
			// Its owner removed it and a sweep of the cloud found nothing: the parent keeps the record
			// of a released installation as it was, so the pre-flight has to leave it out by its name.
			protected = append(protected, d.FQDN)
		case d.ID == r.Previous:
			return fmt.Errorf("the deployment %s, given as removed last, is %s", d.ID, d.Status)
		case d.Status == "failed":
			// A failed installation is not live to the mothership, but its machines may stand. The
			// prefix is good enough to refuse by; nothing is ever removed by it.
			full, err := api.one(d.ID)
			if err != nil {
				return err
			}
			if strings.HasPrefix(full.Mark, nightMarkPrefix) {
				return fmt.Errorf("the installation %s of an earlier night still stands (failed): no second one is made beside it", d.ID)
			}
		default:
			return fmt.Errorf("the installation %s (%s, %s) stands and the configuration of the nights does not name it: no night is made beside it", d.ID, d.FQDN, d.Status)
		}
	}
	if top < 1 {
		return errors.New("no number of an installation is known: give number-from in the configuration")
	}
	pool := ""
	for _, d := range conf.domains {
		if fires[d] < domainFires && (pool == "" || fires[d] < fires[pool]) {
			pool = d
		}
	}
	if pool == "" {
		return fmt.Errorf("every parent domain of the nights had %d fires in seven days", domainFires)
	}
	r.FQDN = fmt.Sprintf("hw%d.%s", top+1, pool)
	if err := writeWhole(n.path("owner"), []byte(api.owner)); err != nil {
		return err
	}
	if err := n.save(r); err != nil {
		return err
	}
	// The pre-flight compares the front of a name: a deployment's whole name, a machine's with dashes.
	for _, p := range slices.Clone(protected) {
		protected = append(protected, strings.ReplaceAll(p, ".", "-")+"-")
	}
	_, err = fmt.Fprintf(n.out, "id=%s\nfqdn=%s\nlabel=hw%d\ngiven=%s\nmark=%s\nprotected=%s\nkeep=%s\nlast_vars=%s\n", r.Previous, r.FQDN, top+1,
		r.Candidate, r.Mark, strings.Join(protected, ","), strings.Join(conf.keep, ","), n.path("last", "vars.sealed"))
	return err
}

// mayRemove is the one permission of a removal. It prints the deployment to remove only when the
// mothership itself says that this night made it: the same id, the same whole name and the night's
// mark in full. how is wipe, or sweep when it is gone already and only the cloud has to be listed.
func (n *nights) mayRemove(id string, api *nightAPI) error {
	r, err := n.of(id, nightRemoving)
	if err != nil {
		return err
	}
	if r.HasFailed && r.LogReadBy == "" {
		return fmt.Errorf("%s failed (%s) and nobody has said that its first-boot log was read: it stays", id, r.Why)
	}
	if r.Released && r.OwnerDone == "" {
		return fmt.Errorf("%s is released and nobody has said that its owner removed it: it stays", id)
	}
	conf, err := readNightConf(n.conf)
	if err != nil {
		return err
	}
	if conf != nil && slices.Contains(conf.standing, r.FQDN) {
		return fmt.Errorf("%s is a standing installation of the configuration: it stays", r.FQDN)
	}
	allow := func(d deployment, how string) error {
		r.State, r.DeploymentID = nightRemoving, d.ID
		if err := n.save(r); err != nil {
			return err
		}
		_, err := fmt.Fprintf(n.out, "id=%s\nfqdn=%s\nhow=%s\nvars=%s\nlogs=%s\n", d.ID, d.FQDN, how, n.path("vars.sealed"), n.path("logs"))
		return err
	}
	all, err := api.list()
	if err != nil {
		return err
	}
	var mine []deployment
	for _, d := range all {
		if r.DeploymentID != "" && d.ID != r.DeploymentID || r.DeploymentID == "" && d.FQDN != r.FQDN {
			continue
		}
		if d.FQDN != r.FQDN {
			return fmt.Errorf("the deployment %s bears the name %s, not %s of %s: it stays", d.ID, d.FQDN, r.FQDN, r.ID)
		}
		if r.DeploymentID != "" && d.gone() {
			return allow(d, "sweep")
		}
		full, err := api.one(d.ID)
		if err != nil {
			return err
		}
		if full.Mark != r.Mark {
			return fmt.Errorf("the deployment %s bears the name %s but not the mark of %s: it stays", d.ID, d.FQDN, r.ID)
		}
		mine = append(mine, d)
	}
	switch {
	case len(mine) == 1 && r.Released:
		return allow(mine[0], "sweep")
	case len(mine) == 1:
		return allow(mine[0], "wipe")
	case len(mine) == 0 && r.DeploymentID != "":
		// Its record is gone too: only the cloud is left to be listed.
		return allow(deployment{ID: r.DeploymentID, FQDN: r.FQDN}, "sweep")
	case len(mine) == 0:
		// The create request was never taken: the whole list holds nothing of this name.
		if err := n.end(r, nightNotInstalled, "the mothership holds no deployment of it"); err != nil {
			return err
		}
		_, err := fmt.Fprintln(n.out, "how=none")
		return err
	}
	return fmt.Errorf("the mothership lists %d deployments of %s with the id %q: nothing is removed", len(mine), r.ID, r.DeploymentID)
}
