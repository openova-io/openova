// inventory.go — the server list and the liveness probe of the adapter.
//
// A deployment's servers are found by their names and by nothing else. The
// module contract (infra/providers/PROVIDER-INTERFACE.md, section 3, "Names,
// tags and labels") names every cloud resource of a deployment
// catalyst-<Sovereign FQDN, dots as dashes>-<first 8 characters of the
// deployment id>, and says the server list and the liveness probe rely on
// that prefix alone: no label, no tag, no project-wide answer. The match ends
// at the separator: a name is the deployment's when it equals the prefix or
// continues it with a dash, so the prefix of one Sovereign never selects a
// name that only begins with it.
//
// Both calls only read: the cloud's server list, page after page, to the
// last page. Not known is never none. A refused identity, a missing token, a
// transport error, an answer other than 200 (a rate limit among them), a page
// that cannot be decoded or that does not say whether another page follows
// each end the call with an error that names the reason, and no list: an
// empty list would read as "no servers", and a caller may act on it.
//
// The module of this pack still names its servers without the deployment's
// part (PROVIDER-INTERFACE.md section 7). A server whose name carries the
// Sovereign's part but no deployment identity after it cannot be attributed
// to a deployment, so a list that meets one is not known either.
package hetzner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.LivenessProber = (*Provider)(nil)

// defaultAPI is the base address of the Hetzner Cloud API.
const defaultAPI = "https://api.hetzner.cloud/v1"

// tokenKey is the credential field of the profile that holds the API token.
const tokenKey = "hcloud_token"

const (
	perPage      = 50      // the largest page the server list returns
	maxPages     = 200     // 10,000 servers; a list longer than that is not known
	maxPageBytes = 8 << 20 // one page larger than this is not read
)

// defaultClient bounds each request; the caller's context bounds the call.
var defaultClient = &http.Client{Timeout: 30 * time.Second}

// nameScope selects the resources of one deployment by their names.
type nameScope struct {
	prefix string // catalyst-<fqdn dashed>-<first 8 characters of the deployment id>
	stem   string // catalyst-<fqdn dashed>-: the Sovereign's part, shared by its deployments
}

// newNameScope is the selector of the deployment (sovereignFQDN,
// deploymentID). It refuses an empty FQDN and a deployment id that does not
// start with 8 lowercase hexadecimal characters (the contract's deployment_id
// is 16 of them, the first 8 in the prefix): without both it could only
// select by a name other deployments share, or the whole project.
func newNameScope(sovereignFQDN, deploymentID string) (nameScope, error) {
	fqdn, dep := strings.TrimSpace(sovereignFQDN), strings.TrimSpace(deploymentID)
	if fqdn == "" {
		return nameScope{}, errors.New("the Sovereign FQDN is empty, so no name prefix selects the deployment's servers, and the adapter never lists the whole project")
	}
	if len(dep) < 8 || !isIdentity(dep[:8]) {
		return nameScope{}, fmt.Errorf("the deployment id %q does not start with 8 lowercase hexadecimal characters, so no name prefix selects the deployment's servers, and the adapter never lists the whole project", dep)
	}
	stem := "catalyst-" + strings.ReplaceAll(fqdn, ".", "-") + "-"
	return nameScope{prefix: stem + dep[:8], stem: stem}, nil
}

// isIdentity reports whether s is the deployment part of a name prefix:
// exactly 8 lowercase hexadecimal characters.
func isIdentity(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// owns reports whether name carries the deployment's prefix, ending at the
// separator.
func (s nameScope) owns(name string) bool {
	return name == s.prefix || strings.HasPrefix(name, s.prefix+"-")
}

// unattributed reports whether name carries the Sovereign's part but no
// deployment identity after it, so it may be any deployment's of the
// Sovereign, this one's included.
func (s nameScope) unattributed(name string) bool {
	if name+"-" == s.stem {
		return true
	}
	rest, ok := strings.CutPrefix(name, s.stem)
	if !ok {
		return false
	}
	seg, _, _ := strings.Cut(rest, "-")
	return !isIdentity(seg)
}

// hetznerServer is the part of one entry of the server list the adapter reads.
type hetznerServer struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Datacenter struct {
		Location struct {
			Name string `json:"name"`
		} `json:"location"`
	} `json:"datacenter"`
	ServerType struct {
		Name string `json:"name"`
	} `json:"server_type"`
	PublicNet struct {
		IPv4 *struct {
			IP string `json:"ip"`
		} `json:"ipv4"`
	} `json:"public_net"`
	PrivateNet []struct {
		IP string `json:"ip"`
	} `json:"private_net"`
}

// serverPage is one page of the server list. Servers is a pointer so that a
// page without the key is told from an empty page.
type serverPage struct {
	Servers *[]hetznerServer `json:"servers"`
	Meta    *struct {
		Pagination *struct {
			Page     int  `json:"page"`
			NextPage *int `json:"next_page"`
		} `json:"pagination"`
	} `json:"meta"`
}

// apiError is the error body of the Hetzner Cloud API.
type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// listAllServers reads every page of the project's server list. It returns
// an error, and no list, unless every page was read and the last one said
// that no page follows.
func (p *Provider) listAllServers(ctx context.Context, token string) ([]hetznerServer, error) {
	base, client := p.api, p.client
	if base == "" {
		base = defaultAPI
	}
	if client == nil {
		client = defaultClient
	}
	var all []hetznerServer
	seen := map[int64]bool{}
	page := 1
	for read := 0; ; read++ {
		if read == maxPages {
			return nil, fmt.Errorf("the server list has more than %d pages; a list cut short is not complete", maxPages)
		}
		got, next, err := readServerPage(ctx, client, base, token, page)
		if err != nil {
			return nil, fmt.Errorf("page %d of the server list: %w", page, err)
		}
		for _, s := range got {
			if !seen[s.ID] {
				seen[s.ID] = true
				all = append(all, s)
			}
		}
		if next == 0 {
			return all, nil
		}
		page = next
	}
}

// readServerPage reads one page. next is 0 when the page says no page
// follows (next_page null); a next page that is not after this one is an
// error.
func readServerPage(ctx context.Context, client *http.Client, base, token string, page int) ([]hetznerServer, int, error) {
	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	q.Set("per_page", strconv.Itoa(perPage))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+"/servers?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("the answer could not be read: %w", err)
	}
	if len(body) > maxPageBytes {
		return nil, 0, fmt.Errorf("the answer is larger than %d bytes", maxPageBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, statusError(resp.StatusCode, body)
	}
	var decoded serverPage
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, 0, fmt.Errorf("the answer is not a server list: %w", err)
	}
	if decoded.Servers == nil {
		return nil, 0, errors.New("the answer holds no servers key")
	}
	if decoded.Meta == nil || decoded.Meta.Pagination == nil {
		return nil, 0, errors.New("the answer does not say whether another page follows")
	}
	next := 0
	if n := decoded.Meta.Pagination.NextPage; n != nil {
		if *n <= page {
			return nil, 0, fmt.Errorf("the answer names page %d as the next one, so the list cannot be read to its end", *n)
		}
		next = *n
	}
	return *decoded.Servers, next, nil
}

// statusError names an answer other than 200: its status and the code and
// message of the API's error body, when it has one.
func statusError(status int, body []byte) error {
	what := "the API answered status " + strconv.Itoa(status)
	if status == http.StatusTooManyRequests {
		what = "the API's rate limit was reached (status 429)"
	}
	var e apiError
	if json.Unmarshal(body, &e) == nil && (e.Error.Code != "" || e.Error.Message != "") {
		return fmt.Errorf("%s: %s: %s", what, e.Error.Code, e.Error.Message)
	}
	return errors.New(what)
}

// deploymentServers lists the servers that carry the deployment's prefix,
// sorted by name. Any reason the list is not known is an error that starts
// with "the servers of deployment <id> are not known".
func (p *Provider) deploymentServers(ctx context.Context, deploymentID, sovereignFQDN string, creds providers.ProviderCreds) ([]hetznerServer, error) {
	notKnown := func(err error) error {
		return fmt.Errorf("hetzner: the servers of deployment %q are not known: %w", strings.TrimSpace(deploymentID), err)
	}
	scope, err := newNameScope(sovereignFQDN, deploymentID)
	if err != nil {
		return nil, notKnown(err)
	}
	token := creds.Get(tokenKey)
	if token == "" {
		return nil, notKnown(errors.New("the credentials hold no " + tokenKey))
	}
	all, err := p.listAllServers(ctx, token)
	if err != nil {
		return nil, notKnown(err)
	}
	var own []hetznerServer
	for _, s := range all {
		switch {
		case scope.owns(s.Name):
			own = append(own, s)
		case scope.unattributed(s.Name):
			return nil, notKnown(fmt.Errorf("the server %q carries the Sovereign's name but no deployment identity after it (a name from before the contract's prefix), so it may be this deployment's", s.Name))
		}
	}
	sort.Slice(own, func(i, j int) bool { return own[i].Name < own[j].Name })
	return own, nil
}

// ListServers returns the servers of one deployment: every server of the
// project whose name carries the deployment's prefix. It only reads. An
// empty list means every page was read and none carries the prefix; anything
// that is not known is an error, never an empty list.
func (p *Provider) ListServers(ctx context.Context, deploymentID, sovereignFQDN string, creds providers.ProviderCreds) ([]providers.ServerInfo, error) {
	own, err := p.deploymentServers(ctx, deploymentID, sovereignFQDN, creds)
	if err != nil {
		return nil, err
	}
	out := make([]providers.ServerInfo, 0, len(own))
	for _, s := range own {
		info := providers.ServerInfo{
			ID:     strconv.FormatInt(s.ID, 10),
			Name:   s.Name,
			Region: s.Datacenter.Location.Name,
			Status: serverStatus(s.Status),
			Labels: map[string]string{"server_type": s.ServerType.Name},
		}
		if s.PublicNet.IPv4 != nil {
			info.PublicIP = s.PublicNet.IPv4.IP
		}
		if len(s.PrivateNet) > 0 {
			info.PrivateIP = s.PrivateNet[0].IP
		}
		out = append(out, info)
	}
	return out, nil
}

// HasLiveInfrastructure implements providers.LivenessProber with the same
// read as ListServers: true when a server of the project carries the
// deployment's prefix, whatever its state (a server being deleted is still
// there); false only when every page was read and none does. When the answer
// is not known it returns true with the reason, so a caller never reads a
// probe that could not see the cloud as "gone".
func (p *Provider) HasLiveInfrastructure(ctx context.Context, deploymentID, sovereignFQDN string, creds providers.ProviderCreds) (bool, error) {
	own, err := p.deploymentServers(ctx, deploymentID, sovereignFQDN, creds)
	if err != nil {
		return true, err
	}
	return len(own) > 0, nil
}

// serverStatus maps a Hetzner server status to the states of
// providers.ServerInfo. A status it does not know is "error".
func serverStatus(status string) string {
	switch status {
	case "running":
		return "running"
	case "initializing", "starting", "rebuilding", "migrating":
		return "creating"
	case "stopping", "off":
		return "stopped"
	case "deleting":
		return "deleting"
	default:
		return "error"
	}
}
