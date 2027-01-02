package hetzner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.AccountMatcher = (*Provider)(nil)

// accountURL is the root of the reads of MatchAccount. A package variable only
// so a test can point it at a fake cloud.
var accountURL = "https://api.hetzner.cloud/v1/"

// accountPaths are the resource types whose object is read by its id.
var accountPaths = map[string]string{
	"hcloud_network":       "networks",
	"hcloud_server":        "servers",
	"hcloud_load_balancer": "load_balancers",
	"hcloud_firewall":      "firewalls",
	"hcloud_ssh_key":       "ssh_keys",
	"hcloud_volume":        "volumes",
}

// MatchAccount implements providers.AccountMatcher. The cloud does not name the
// project of a token, but a token sees the objects of its own project only: one
// object of the installation that it sees is the proof. When it sees none, only
// the token the installation was made with fits: its objects are gone. Where that
// token is not kept either, nothing tells the project (providers.ErrAccountNotRecorded).
func (p *Provider) MatchAccount(ctx context.Context, creds providers.ProviderCreds, made providers.Made) error {
	const field = "hcloud_token"
	token := creds.Get(field)
	if token == "" && !made.Kept(field) {
		return errors.Join(&providers.FieldError{Field: field, Message: "no token was given, and the one the installation was made with is not kept"}, providers.ErrAccountNotRecorded)
	}
	for _, r := range made.Resources {
		path, id := accountPaths[r.Type], r.Attribute("id")
		if path == "" || id == "" || strings.Trim(id, "0123456789") != "" {
			continue
		}
		status, err := readObject(ctx, accountURL+path+"/"+id, token)
		if err != nil {
			return err
		}
		switch status {
		case http.StatusOK:
			return nil
		case http.StatusNotFound:
		case http.StatusUnauthorized:
			return &providers.FieldError{Field: field, Message: "the cloud does not accept this token"}
		default:
			return fmt.Errorf("the read of one object of the installation was answered with status %d", status)
		}
	}
	if made.SameAccess(creds, field) {
		return nil
	}
	other := &providers.FieldError{Field: field, Message: "none of the installation's objects is in the project this token opens, and it is not the token the installation was made with"}
	if !made.Kept(field) {
		return errors.Join(other, providers.ErrAccountNotRecorded)
	}
	return other
}

func readObject(ctx context.Context, url, token string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, errors.New("the read of one object of the installation could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := probeClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}
