// oauth_applications.go: the OAuth2 applications a Gitea server lets people
// connect (SVC-638). The four calls of one application:
//
//	GET    /user/applications/oauth2       (paged)
//	POST   /user/applications/oauth2
//	PATCH  /user/applications/oauth2/{id}  (Gitea issues a new secret)
//	DELETE /user/applications/oauth2/{id}
//
// An application belongs to the user that calls, here the admin identity of
// the control plane. Gitea answers the secret only to the call that creates
// or changes the application and never shows it again.
//
// Each region's Git server has its own database, so an application exists in
// one region only: OAuthRegions gives one client for each region.
package gitea

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
)

// OAuthApplication is one application registered at a Gitea server.
type OAuthApplication struct {
	ID           int64    `json:"id"`
	Name         string   `json:"name"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"` //nolint:gosec // G117: the field of Gitea's answer, never logged
	Confidential bool     `json:"confidential_client"`
	RedirectURIs []string `json:"redirect_uris"`
}

// oauthApplicationWrite is the body of a create and of a change.
type oauthApplicationWrite struct {
	Name         string   `json:"name"`
	Confidential bool     `json:"confidential_client"`
	RedirectURIs []string `json:"redirect_uris"`
}

// oauthApplicationPages bounds the walk over the list: a server that answers
// the same page for ever is an error, never an endless loop.
const oauthApplicationPages = 1000

const oauthApplicationsPath = "/user/applications/oauth2"

// ListOAuthApplications returns every application of the calling user. The
// server caps the page size itself, so the walk ends at the first empty page
// and never at a short one.
func (c *Client) ListOAuthApplications(ctx context.Context) ([]OAuthApplication, error) {
	var out []OAuthApplication
	for page := 1; page <= oauthApplicationPages; page++ {
		var got []OAuthApplication
		if _, _, err := c.do(ctx, http.MethodGet, oauthApplicationsPath+"?limit=50&page="+strconv.Itoa(page), nil, &got); err != nil {
			return nil, fmt.Errorf("gitea: list OAuth applications: %w", err)
		}
		if len(got) == 0 {
			return out, nil
		}
		out = append(out, got...)
	}
	return nil, fmt.Errorf("gitea: list OAuth applications: no empty page after %d pages", oauthApplicationPages)
}

// CreateOAuthApplication registers a confidential application with one exact
// redirect address. The answer carries the secret.
func (c *Client) CreateOAuthApplication(ctx context.Context, name, redirectURI string) (*OAuthApplication, error) {
	return c.writeOAuthApplication(ctx, http.MethodPost, oauthApplicationsPath, name, redirectURI)
}

// UpdateOAuthApplication sets the name and the redirect address of an
// application. Gitea issues a new secret with every change; the client id
// stays.
func (c *Client) UpdateOAuthApplication(ctx context.Context, id int64, name, redirectURI string) (*OAuthApplication, error) {
	return c.writeOAuthApplication(ctx, http.MethodPatch, oauthApplicationsPath+"/"+strconv.FormatInt(id, 10), name, redirectURI)
}

func (c *Client) writeOAuthApplication(ctx context.Context, method, path, name, redirectURI string) (*OAuthApplication, error) {
	var got OAuthApplication
	body := oauthApplicationWrite{Name: name, Confidential: true, RedirectURIs: []string{redirectURI}}
	if _, _, err := c.do(ctx, method, path, body, &got); err != nil {
		return nil, fmt.Errorf("gitea: write OAuth application %q: %w", name, err)
	}
	if got.ClientID == "" || got.ClientSecret == "" {
		return nil, fmt.Errorf("gitea: write OAuth application %q: the answer carries no client id or no secret", name)
	}
	return &got, nil
}

// DeleteOAuthApplication removes an application; Gitea revokes every grant of
// it. An absent application is not an error.
func (c *Client) DeleteOAuthApplication(ctx context.Context, id int64) error {
	_, _, err := c.do(ctx, http.MethodDelete, oauthApplicationsPath+"/"+strconv.FormatInt(id, 10), nil, nil)
	if err != nil && !IsNotFound(err) {
		return fmt.Errorf("gitea: delete OAuth application %d: %w", id, err)
	}
	return nil
}

// OAuthRegion is the Git server of one region.
type OAuthRegion struct {
	// Region is the region id; "" is the writer's own region.
	Region string
	Client *Client
}

// OAuthRegions returns the writer's own Git server first, then one client
// for every follower region.
func (c *Client) OAuthRegions() []OAuthRegion {
	out := []OAuthRegion{{Client: c}}
	for _, f := range c.Followers {
		out = append(out, OAuthRegion{Region: f.Region, Client: c.follower(f)})
	}
	return out
}
