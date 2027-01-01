// parent_access.go: providers.ParentAccess of this adapter. The module makes
// one firewall for the Sovereign, catalyst-<fqdn dashed>-fw, whose rule of port
// 6443 lists the ranges of the sovereign-admin and of the parent together
// (infra/providers/hetzner/main.tf, hcloud_firewall.main). The cloud replaces
// the rules of a firewall as a whole, so the adapter sends back every rule it
// read, less the parent's ranges.

package hetzner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.ParentAccess = (*Provider)(nil)

// firewall is one firewall. A rule stays a map, so that no field of it is lost
// on the way back to the cloud.
type firewall struct {
	ID    int64             `json:"id"`
	Name  string            `json:"name"`
	Rules *[]map[string]any `json:"rules"`
}

// CloseParentAccess implements providers.ParentAccess.
func (p *Provider) CloseParentAccess(ctx context.Context, in providers.ParentAccessInput) error {
	fw, err := p.sovereignFirewall(ctx, in)
	if err != nil {
		return err
	}
	rules, changed := make([]map[string]any, 0, len(*fw.Rules)), false
	for _, r := range *fw.Rules {
		if r["direction"] != "in" || r["protocol"] != "tcp" || r["port"] != strconv.Itoa(providers.APIPort) {
			rules = append(rules, r)
			continue
		}
		sources, err := ruleSources(r)
		if err != nil {
			return fmt.Errorf("hetzner: the firewall %s: %w", fw.Name, err)
		}
		kept := slices.DeleteFunc(slices.Clone(sources), func(s string) bool { return slices.Contains(in.Sources, s) })
		if len(kept) == len(sources) {
			rules = append(rules, r)
			continue
		}
		changed = true
		if len(kept) > 0 {
			r["source_ips"] = kept
			rules = append(rules, r)
		}
	}
	if !changed {
		return nil
	}
	body, err := json.Marshal(map[string]any{"rules": rules})
	if err != nil {
		return fmt.Errorf("hetzner: the rules of the firewall %s: %w", fw.Name, err)
	}
	if _, err := p.call(ctx, in.Creds.Get(tokenKey), http.MethodPost, "/firewalls/"+strconv.FormatInt(fw.ID, 10)+"/actions/set_rules", body); err != nil {
		return fmt.Errorf("hetzner: set the rules of the firewall %s: %w", fw.Name, err)
	}
	return nil
}

// OpenParentAccess implements providers.ParentAccess.
func (p *Provider) OpenParentAccess(ctx context.Context, in providers.ParentAccessInput) ([]string, error) {
	fw, err := p.sovereignFirewall(ctx, in)
	if err != nil {
		return nil, err
	}
	var open []string
	for _, r := range *fw.Rules {
		if r["direction"] != "in" || r["protocol"] != "tcp" {
			continue
		}
		port, _ := r["port"].(string)
		covers, err := coversAPI(port)
		if err != nil {
			return nil, fmt.Errorf("hetzner: the firewall %s: %w", fw.Name, err)
		}
		if !covers {
			continue
		}
		sources, err := ruleSources(r)
		if err != nil {
			return nil, fmt.Errorf("hetzner: the firewall %s: %w", fw.Name, err)
		}
		for _, s := range sources {
			if slices.Contains(in.Sources, s) {
				open = append(open, providers.ParentAccessLine("the firewall "+fw.Name, "", s))
			}
		}
	}
	return open, nil
}

// coversAPI reports whether port, one port, a range or "any", covers APIPort.
func coversAPI(port string) (bool, error) {
	if port == "any" {
		return true, nil
	}
	from, to, isRange := strings.Cut(port, "-")
	if !isRange {
		to = from
	}
	low, errLow := strconv.Atoi(from)
	high, errHigh := strconv.Atoi(to)
	if errLow != nil || errHigh != nil {
		return false, fmt.Errorf("the port %q of a rule cannot be read", port)
	}
	return low <= providers.APIPort && providers.APIPort <= high, nil
}

// ruleSources are the source ranges of an incoming rule.
func ruleSources(rule map[string]any) ([]string, error) {
	raw, ok := rule["source_ips"].([]any)
	if !ok {
		return nil, errors.New("a rule carries no source ranges")
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("a source range of a rule cannot be read")
		}
		out = append(out, s)
	}
	return out, nil
}

// sovereignFirewall reads the one firewall the module made for the Sovereign.
// The cloud keeps firewall names unique in a project. A firewall that is not
// listed is an error: the module made it.
func (p *Provider) sovereignFirewall(ctx context.Context, in providers.ParentAccessInput) (firewall, error) {
	token := in.Creds.Get(tokenKey)
	if token == "" {
		return firewall{}, errors.New("hetzner: hcloud_token is required")
	}
	if err := in.Check(); err != nil {
		return firewall{}, fmt.Errorf("hetzner: %w", err)
	}
	fqdn := strings.TrimSpace(in.SovereignFQDN)
	if fqdn == "" {
		return firewall{}, errors.New("hetzner: no Sovereign FQDN, so no name selects the firewall")
	}
	name := "catalyst-" + strings.ReplaceAll(fqdn, ".", "-") + "-fw"
	body, err := p.call(ctx, token, http.MethodGet, "/firewalls?name="+url.QueryEscape(name), nil)
	if err != nil {
		return firewall{}, fmt.Errorf("hetzner: the firewall %s is not known: %w", name, err)
	}
	var answer struct {
		Firewalls []firewall `json:"firewalls"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return firewall{}, fmt.Errorf("hetzner: the firewall %s is not known: the answer cannot be read: %w", name, err)
	}
	if len(answer.Firewalls) != 1 || answer.Firewalls[0].Name != name || answer.Firewalls[0].Rules == nil {
		return firewall{}, fmt.Errorf("hetzner: the cloud does not list the one firewall %s with its rules", name)
	}
	return answer.Firewalls[0], nil
}

// call sends one request of the cloud's API and returns the body of an answer
// of status 2xx; any other answer, or none, is an error.
func (p *Provider) call(ctx context.Context, token, method, path string, body []byte) ([]byte, error) {
	base, client := p.api, p.client
	if base == "" {
		base = defaultAPI
	}
	if client == nil {
		client = defaultClient
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build the request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the cloud did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	if err != nil {
		return nil, fmt.Errorf("the answer cannot be read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, statusError(resp.StatusCode, answer)
	}
	return answer, nil
}
