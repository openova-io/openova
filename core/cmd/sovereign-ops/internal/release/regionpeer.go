package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The login of a further region. First boot makes the account handover-peer in
// every region but the first and gives its login to the parent, which passes
// it on: the installation reaches its further regions with it. access-revoke
// gives each of those regions an account of the installation's own,
// region-peer, moves every user of the login to it and only then ends
// handover-peer.
//
// One region's API server does not accept the projected token of another
// region, so what crosses from region to region is a login the other region
// issued. Its readers install, roll and read in every namespace there, so the
// account is bound to cluster-admin as the one it replaces.
const (
	// peerTokenPath is where access-revoke keeps the installation's own login
	// of a further region.
	peerTokenPath = "catalyst/tofu/region-peer/" // #nosec G101 -- a path in the store
	// formerTokenPath is where it keeps the login the parent held, so that it
	// can be tried once it is ended.
	formerTokenPath = "catalyst/tofu/handover-peer/" // #nosec G101 -- a path in the store

	kubeSystem   = "/api/v1/namespaces/kube-system"
	regionPeer   = "region-peer"
	regionPeerSA = kubeSystem + "/serviceaccounts/" + regionPeer
	// regionPeerToken is a fixed name: a repeat finds the login it made.
	regionPeerToken = regionPeer + "-token"

	formerPeer      = "handover-peer"
	formerPeerToken = formerPeer + "-token"

	bindingsPath = "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings"
	loginsPath   = "/api/v1/internal/region-logins/renew"

	// loginTries, each loginWait apart, are how long a new login may take
	// until the region has issued it and its rights are in force.
	loginTries = 30
	loginWait  = 2 * time.Second
)

// formerObjects are the API paths of the account whose login the parent held,
// in every region but the first. The token Secrets go with the account.
var formerObjects = []string{
	kubeSystem + "/secrets/" + formerPeerToken,
	kubeSystem + "/serviceaccounts/" + formerPeer,
	bindingsPath + "/" + formerPeer,
}

// loginAnswer asks a region with one login: true when the region knows the
// login (whatever it may do), false when it refuses it (401). Any other answer
// is an error, never a refusal.
func loginAnswer(ctx context.Context, c cluster) (bool, error) {
	code, body, err := c.Get(ctx, regionPeerSA)
	switch {
	case err != nil:
		return false, err
	case code == http.StatusUnauthorized:
		return false, nil
	case code == http.StatusForbidden, code == http.StatusNotFound:
		return true, nil
	}
	return true, status(http.MethodGet, regionPeerSA, code, body)
}

// ownLogin returns region g reached with the installation's own login. It
// makes the account and its token once; a login that an earlier run stored is
// kept while it opens the region.
func (r *releaser) ownLogin(ctx context.Context, g region) (cluster, string, error) {
	rec, err := r.bao.get(ctx, peerTokenPath+g.name)
	if err != nil {
		return nil, "", err
	}
	if tok, _ := rec["token"].(string); strings.TrimSpace(tok) != "" {
		r.red.add(tok)
		c := g.withToken(tok)
		code, body, err := c.Get(ctx, regionPeerSA)
		if err != nil {
			return nil, "", err
		}
		switch code {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		default:
			return c, tok, status(http.MethodGet, regionPeerSA, code, body)
		}
	}
	for _, o := range []struct {
		path string
		body map[string]interface{}
	}{
		{kubeSystem + "/serviceaccounts", map[string]interface{}{"apiVersion": "v1", "kind": "ServiceAccount",
			"metadata": map[string]interface{}{"name": regionPeer, "namespace": "kube-system"}}},
		{bindingsPath, map[string]interface{}{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
			"metadata": map[string]interface{}{"name": regionPeer},
			"roleRef":  map[string]string{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "cluster-admin"},
			"subjects": []map[string]string{{"kind": "ServiceAccount", "name": regionPeer, "namespace": "kube-system"}}}},
		{kubeSystem + "/secrets", map[string]interface{}{"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/service-account-token",
			"metadata": map[string]interface{}{"name": regionPeerToken, "namespace": "kube-system",
				"annotations": map[string]string{"kubernetes.io/service-account.name": regionPeer}}}},
	} {
		body, err := json.Marshal(o.body)
		if err != nil {
			return nil, "", err
		}
		if err := g.c.create(ctx, o.path, body); err != nil {
			return nil, "", err
		}
	}
	for i := 0; ; i++ {
		data, err := g.c.secretData(ctx, "kube-system", regionPeerToken)
		if err != nil {
			return nil, "", err
		}
		why := "the token controller has not filled kube-system/" + regionPeerToken
		if tok := data["token"]; tok != "" {
			r.red.add(tok)
			c := g.withToken(tok)
			// The account may read itself only once its binding is in force.
			code, body, err := c.Get(ctx, regionPeerSA)
			if err != nil {
				return nil, "", err
			}
			if err = status(http.MethodGet, regionPeerSA, code, body); err == nil {
				return c, tok, r.bao.put(ctx, peerTokenPath+g.name, map[string]interface{}{
					"token": tok, "secret": regionPeerToken, "storedAt": r.d.now().UTC().Format(time.RFC3339)})
			}
			why = err.Error()
		}
		if i+1 == loginTries {
			return nil, "", ops.Transient(fmt.Errorf("the new login does not open the region: %s", why))
		}
		if err := r.d.sleep(ctx, loginWait); err != nil {
			return nil, "", err
		}
	}
}

// keepFormer stores the login the parent held of region name, read with c,
// before anything of it is removed. When the region holds it no more, what an
// earlier run kept stays.
func (r *releaser) keepFormer(ctx context.Context, name string, c cluster) error {
	data, err := c.secretData(ctx, "kube-system", formerPeerToken)
	if err != nil || data["token"] == "" {
		return err
	}
	r.red.add(data["token"])
	return r.bao.put(ctx, formerTokenPath+name, map[string]interface{}{"token": data["token"], "secret": formerPeerToken})
}

// formerAccepted tries the login the parent held in region g; tried is false
// when none was ever read, as the region held no such Secret.
func (r *releaser) formerAccepted(ctx context.Context, g region) (accepted, tried bool, err error) {
	rec, err := r.bao.get(ctx, formerTokenPath+g.name)
	if err != nil {
		return false, false, err
	}
	tok, _ := rec["token"].(string)
	if strings.TrimSpace(tok) == "" {
		return false, false, nil
	}
	r.red.add(tok)
	accepted, err = loginAnswer(ctx, g.withToken(tok))
	return accepted, true, err
}

// moveLogins has the console API carry the new logins, by the key of each
// region's kubeconfig, in every kubeconfig the installation keeps of its
// further regions. The API proves each new document before it stores one, and
// it is asked with the step's own ServiceAccount token. It gets the logins and
// does not fetch them, so a run also ends well when its stored kubeconfigs
// carry a login that is refused by now.
func (r *releaser) moveLogins(ctx context.Context, logins map[string]string) error {
	doc, err := json.Marshal(map[string]interface{}{"logins": logins})
	if err != nil {
		return err
	}
	code, body, err := r.apiWith(ctx, http.MethodPost, loginsPath, doc, func(h http.Header) { h.Set("Authorization", "Bearer "+r.d.saToken) })
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return apiError(http.MethodPost, loginsPath, code, body)
	}
	return nil
}

// notCarried names every further region that the installation does not reach
// with its own login: the kubeconfigs its services and Jobs read are read back
// and each is used once.
func (r *releaser) notCarried(ctx context.Context, want map[string]string) ([]string, error) {
	if len(want) == 0 {
		return nil, nil
	}
	files, err := r.d.cluster.secretData(ctx, r.cfg.statusNS, r.cfg.peerSecret)
	if err != nil {
		return nil, err
	}
	held, err := r.d.parsePeers(r.kit, files)
	if err != nil {
		return nil, fmt.Errorf("the kubeconfigs in %s/%s: %w", r.cfg.statusNS, r.cfg.peerSecret, err)
	}
	var out []string
	found := map[string]bool{}
	for _, g := range held {
		if want[g.name] == "" {
			continue
		}
		found[g.name] = true
		if g.token != want[g.name] {
			out = append(out, "region "+g.name+": the installation's kubeconfig does not carry its own login")
			continue
		}
		code, body, err := g.c.Get(ctx, regionPeerSA)
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		if err := status(http.MethodGet, regionPeerSA, code, body); err != nil {
			return nil, fmt.Errorf("region %s: %w", g.name, err)
		}
	}
	for name := range want {
		if !found[name] {
			out = append(out, "region "+name+": the installation holds no kubeconfig of it")
		}
	}
	sort.Strings(out)
	return out, nil
}

// replacePeerLogins moves the installation to its own login of every further
// region and returns those regions reached with it. Nothing is removed here:
// when one region is not reached with its new login the former one stays in
// use in all of them.
func (r *releaser) replacePeerLogins(ctx context.Context, peers []region) ([]reached, error) {
	var out []reached
	want, logins := map[string]string{}, map[string]string{}
	for _, g := range peers {
		c, tok, err := r.ownLogin(ctx, g)
		if err == nil {
			err = r.keepFormer(ctx, g.name, c)
		}
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		want[g.name], logins[g.key] = tok, tok
		out = append(out, reached{name: g.name, c: c, token: tok})
	}
	if len(peers) == 0 {
		return nil, nil
	}
	if err := r.moveLogins(ctx, logins); err != nil {
		return nil, err
	}
	left, err := r.notCarried(ctx, want)
	if err != nil {
		return nil, err
	}
	if len(left) > 0 {
		return nil, errors.New(strings.Join(left, "; "))
	}
	return out, nil
}

// endFormerLogins removes the account whose login the parent held from every
// further region and tries that login: only a refusal passes. The kubeconfigs
// are read back once more, as a delivery that was under way until now may have
// brought the former login again; the next run then replaces it.
func (r *releaser) endFormerLogins(ctx context.Context, peers []region, at []reached) (string, error) {
	for _, g := range at {
		for _, p := range formerObjects {
			if err := g.c.remove(ctx, p); err != nil {
				return "", fmt.Errorf("region %s: %w", g.name, err)
			}
		}
	}
	if err := r.d.sleep(ctx, tokenCacheAge); err != nil {
		return "", err
	}
	refused := 0
	for _, g := range peers {
		accepted, tried, err := r.formerAccepted(ctx, g)
		if err != nil {
			return "", fmt.Errorf("region %s: %w", g.name, err)
		}
		if accepted {
			return "", errors.New(formerStillAccepted(g.name))
		}
		if tried {
			refused++
		}
	}
	want := map[string]string{}
	for _, g := range at {
		want[g.name] = g.token
	}
	left, err := r.notCarried(ctx, want)
	if err != nil {
		return "", err
	}
	if len(left) > 0 {
		return "", ops.Transient(errors.New(strings.Join(left, "; ")))
	}
	return fmt.Sprintf("%d further regions are reached with the installation's own login, %s is deleted there and the login the parent held is refused in %d of them", len(at), formerPeer, refused), nil
}

func formerStillAccepted(region string) string {
	return "region " + region + " still accepts the login the parent held"
}

// peerLoginsLeft names what is left of the former logins: a further region
// without an own login that opens it, an object of the former account, a
// kubeconfig that does not carry the own login, and a former login that is
// still accepted. It returns the further regions reached with their own login.
func (r *releaser) peerLoginsLeft(ctx context.Context) ([]reached, []string, error) {
	at, peers, missing, err := r.regions(ctx)
	if err != nil {
		return nil, nil, err
	}
	var left []string
	var open []reached
	want := map[string]string{}
	for _, m := range missing {
		left = append(left, "region "+m+" has no login of the installation's own in OpenBao")
	}
	for _, g := range at[1:] {
		known, err := loginAnswer(ctx, g.c)
		if err != nil {
			return nil, nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		if !known {
			left = append(left, "region "+g.name+" refuses the installation's own login")
			continue
		}
		open, want[g.name] = append(open, g), g.token
		for _, p := range formerObjects {
			ok, err := g.c.exists(ctx, p)
			if err != nil {
				return nil, nil, fmt.Errorf("region %s: %w", g.name, err)
			}
			if ok {
				left = append(left, "region "+g.name+" still has "+p)
			}
		}
	}
	not, err := r.notCarried(ctx, want)
	if err != nil {
		return nil, nil, err
	}
	left = append(left, not...)
	for _, g := range peers {
		accepted, _, err := r.formerAccepted(ctx, g)
		if err != nil {
			return nil, nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		if accepted {
			left = append(left, formerStillAccepted(g.name))
		}
	}
	return append(at[:1:1], open...), left, nil
}
