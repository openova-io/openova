package catalystapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// UpdateApplicationRequest is the body of PUT /api/v1/org/applications/{name}
// for an agent that is limited to a project (internal/agentproject in the
// catalyst-api): the version, the whole tree of parameters as one JSON object,
// or both. No Parameters leaves the Application's own; {} clears them.
type UpdateApplicationRequest struct {
	Version    string          `json:"version,omitempty"`
	Parameters json.RawMessage `json:"parameters,omitempty"`
}

// CommittedParameters reads the parameters of Application name of the
// caller's own Organization as its file in Git holds them, and the revision of
// that file, which UpdateApplicationOrg takes back. The cluster may still run
// an earlier revision.
func (c *Client) CommittedParameters(ctx context.Context, name, bearer string) (parameters json.RawMessage, revision string, err error) {
	var out struct {
		Parameters json.RawMessage `json:"parameters"`
	}
	header, err := c.send(ctx, http.MethodGet, orgApplicationPath(name)+"?committed=true", bearer, c.orgHeaders(), nil, &out)
	if err != nil {
		return nil, "", err
	}
	return out.Parameters, header.Get("ETag"), nil
}

// UpdateApplicationOrg changes Application name of the caller's own
// Organization. revision, when it is not "", is the one CommittedParameters
// returned: a file that moved since then is a 409 and stays as it is.
func (c *Client) UpdateApplicationOrg(ctx context.Context, name string, req UpdateApplicationRequest, revision, bearer string) (map[string]any, error) {
	headers := c.orgHeaders()
	headers["If-Match"] = revision
	var out map[string]any
	if _, err := c.send(ctx, http.MethodPut, orgApplicationPath(name), bearer, headers, req, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RemoveApplicationOrg removes Application name of the caller's own
// Organization. The catalyst-api lets an agent remove only what it staged in
// its project itself.
func (c *Client) RemoveApplicationOrg(ctx context.Context, name, bearer string) (map[string]any, error) {
	var out map[string]any
	if _, err := c.send(ctx, http.MethodDelete, orgApplicationPath(name), bearer, c.orgHeaders(), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func orgApplicationPath(name string) string {
	return "/api/v1/org/applications/" + url.PathEscape(name)
}

// orgHeaders are the headers of an own-Organization route: the host by which
// the catalyst-api finds the Organization.
func (c *Client) orgHeaders() map[string]string {
	return map[string]string{"X-Tenant-Host": c.tenantHost}
}
