// region_stores.go: one writer, the secret store of every region.
//
// OpenBao does not copy between regions. A value that a peer region needs is
// written into that region's store by the writer itself: its own store signs an
// identity token of audience openbao-peer-<role>, and the peer's store
// exchanges it for <role>, whose policy holds the paths of that one kind of
// value (platform/openbao/chart, peer trust).
package iacbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

// regionStores reaches the store of each region: the own one with the own
// sign-in, a peer's with the role there.
type regionStores struct {
	own  *OpenBaoStore
	self string
	role string
	peer *http.Client
}

// newRegionStores: a nil peer trusts PeerCAFile only.
func newRegionStores(own *OpenBaoStore, self, role string, peer *http.Client) *regionStores {
	if peer == nil {
		peer = storetls.New(15*time.Second, PeerCAFile)
	}
	return &regionStores{own: own, self: self, role: role, peer: peer}
}

// call sends one request to mounted/<kind>/<path> of region's store; "" is the
// own region.
func (s *regionStores) call(ctx context.Context, region, method, kind, path string, body []byte) (*http.Response, error) {
	if region == "" || region == s.self {
		return s.own.callPath(ctx, path, method, kind, body)
	}
	token, err := s.own.login(ctx)
	if err != nil {
		return nil, err
	}
	addr, err := peerStoreAddr(s.own.cfg.Addr, region)
	if err != nil {
		return nil, err
	}
	if token, err = s.peerLogin(ctx, addr, token); err != nil {
		return nil, fmt.Errorf("the store of region %s: %w", region, err)
	}
	return send(ctx, s.peer, addr, token, method, "mounted/"+kind+"/"+path, body)
}

// peerLogin exchanges this region's signed identity for a token of the role at
// the peer's store.
func (s *regionStores) peerLogin(ctx context.Context, addr, ownToken string) (string, error) {
	if s.self == "" {
		return "", errors.New("this region has no id, so no peer can know its identity")
	}
	var identity struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := exchange(ctx, s.own.cfg.HTTPClient, s.own.cfg.Addr, ownToken, http.MethodGet, "identity/oidc/token/openbao-peer-"+s.role, nil, &identity); err != nil {
		return "", fmt.Errorf("sign the identity: %w", err)
	}
	if identity.Data.Token == "" {
		return "", errors.New("sign the identity: no token in the answer")
	}
	body, _ := json.Marshal(map[string]string{"role": s.role, "jwt": identity.Data.Token})
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := exchange(ctx, s.peer, addr, "", http.MethodPost, "auth/jwt-peer-"+s.self+"/login", body, &login); err != nil {
		return "", fmt.Errorf("log in: %w", err)
	}
	if login.Auth.ClientToken == "" {
		return "", errors.New("log in: no client token in the answer")
	}
	return login.Auth.ClientToken, nil
}

// exchange sends one request and decodes its 200 answer. The answer carries a
// token: an error names the status only when the store refused.
func exchange(ctx context.Context, hc *http.Client, addr, token, method, path string, body []byte, dst any) error {
	resp, err := send(ctx, hc, addr, token, method, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errors.New(status(resp))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(dst); err != nil {
		return errors.New("the answer is not JSON")
	}
	return nil
}

// peerStoreAddr is the address of a peer region's store: the global Service
// openbao-<region>, at the listener stage of the own address.
func peerStoreAddr(own, region string) (string, error) {
	if !validRobot(region) {
		return "", fmt.Errorf("region %q is not [a-z0-9-]+", region)
	}
	u, err := url.Parse(own)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("the own store's address %q is no URL", own)
	}
	port := u.Port()
	if port == "" {
		port = "8202"
		if strings.EqualFold(u.Scheme, "http") {
			port = "8200"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort("openbao-"+region+".openbao.svc.cluster.local", port), nil
}
