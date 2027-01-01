// members.go: the people of an Organization at a Gitea server (ACC-639). The
// calls behind a team and its members:
//
//	GET    /admin/users?source_id=&login_name=   the account of one identity
//	POST   /admin/users                          an account bound to an identity
//	GET    /orgs/{org}/teams                     (paged)
//	POST   /orgs/{org}/teams
//	PATCH  /teams/{id}
//	GET    /teams/{id}/members                   (paged)
//	PUT    /teams/{id}/members/{username}
//	DELETE /teams/{id}/members/{username}
//	GET    /teams/{id}/repos                     (paged)
//	PUT    /teams/{id}/repos/{org}/{repo}
//	DELETE /teams/{id}/repos/{org}/{repo}
//	DELETE /orgs/{org}/members/{username}        every team of the org at once
//
// A person is known here by the identity of the sign-in (source_id and
// login_name), never by a name or an address: both can be another person's.
package gitea

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
)

// ErrAccountTaken says that the Git server refused a new account because its
// name or its address belongs to another account.
var ErrAccountTaken = errors.New("gitea: the name or the address belongs to another account")

// memberPages bounds each walk over a list (see oauthApplicationPages).
const memberPages = 1000

// SourceUser is an account that signs in through an authentication source.
type SourceUser struct {
	SourceID  int64
	LoginName string // the subject the identity provider answers
	Username  string
	Email     string
}

// sourceUserCreate is the body of POST /admin/users for an account without a
// password: it opens through its source only. Nobody but the people who share
// an Organization with it sees a private account.
type sourceUserCreate struct {
	SourceID           int64  `json:"source_id"`
	LoginName          string `json:"login_name"`
	Username           string `json:"username"`
	Email              string `json:"email"`
	Visibility         string `json:"visibility"`
	MustChangePassword bool   `json:"must_change_password"`
	SendNotify         bool   `json:"send_notify"`
}

// Team is a team of a Gitea organization.
type Team struct {
	ID          int64  `json:"id,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Permission is the least the units carry; Gitea derives it from
	// UnitsMap and changes the units only when it is present.
	Permission              string            `json:"permission"`
	UnitsMap                map[string]string `json:"units_map"`
	IncludesAllRepositories bool              `json:"includes_all_repositories"`
	CanCreateOrgRepo        bool              `json:"can_create_org_repo"`
}

// IsPerson says whether the account signs in through an authentication
// source. The administrator and the robots are local accounts.
func (u AdminUser) IsPerson() bool { return u.SourceID != 0 && u.LoginName != "" }

// FindSourceUser returns the account bound to the identity, or
// ErrUserNotFound.
func (c *Client) FindSourceUser(ctx context.Context, sourceID int64, loginName string) (AdminUser, error) {
	if sourceID == 0 || loginName == "" {
		return AdminUser{}, errors.New("gitea: FindSourceUser requires a source and a login name")
	}
	q := url.Values{"source_id": {strconv.FormatInt(sourceID, 10)}, "login_name": {loginName}}
	var got []AdminUser
	if _, _, err := c.do(ctx, http.MethodGet, "/admin/users?"+q.Encode(), nil, &got); err != nil {
		return AdminUser{}, fmt.Errorf("gitea: find the account of an identity: %w", err)
	}
	for _, u := range got {
		if u.SourceID == sourceID && u.LoginName == loginName {
			return u, nil
		}
	}
	return AdminUser{}, ErrUserNotFound
}

// EnsureSourceUser finds the account bound to the identity, or creates it
// before the person's first sign-in: Gitea looks an identity up by source and
// login name first, so the sign-in arrives in this account. It never takes
// over an account that merely has the same name or address (ErrAccountTaken).
func (c *Client) EnsureSourceUser(ctx context.Context, u SourceUser) (AdminUser, error) {
	got, err := c.FindSourceUser(ctx, u.SourceID, u.LoginName)
	if !errors.Is(err, ErrUserNotFound) {
		return got, err
	}
	status, _, err := c.do(ctx, http.MethodPost, "/admin/users", sourceUserCreate{
		SourceID: u.SourceID, LoginName: u.LoginName, Username: u.Username, Email: u.Email, Visibility: "private",
	}, &got)
	if err == nil {
		return got, nil
	}
	if status != http.StatusUnprocessableEntity && status != http.StatusConflict {
		return AdminUser{}, fmt.Errorf("gitea: create the account %q: %w", u.Username, err)
	}
	// The first sign-in, or another Organization of the same person, was
	// quicker; otherwise the refusal stands.
	found, findErr := c.FindSourceUser(ctx, u.SourceID, u.LoginName)
	if errors.Is(findErr, ErrUserNotFound) {
		return AdminUser{}, fmt.Errorf("gitea: create the account %q: %w: %w", u.Username, ErrAccountTaken, err)
	}
	return found, findErr
}

// listAll walks a paged list to its first empty page: the server caps the
// page size itself, so a short page is not the end.
func listAll[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	var out []T
	for page := 1; page <= memberPages; page++ {
		var got []T
		if _, _, err := c.do(ctx, http.MethodGet, path+"?limit=50&page="+strconv.Itoa(page), nil, &got); err != nil {
			return nil, fmt.Errorf("gitea: list %s: %w", path, err)
		}
		if len(got) == 0 {
			return out, nil
		}
		out = append(out, got...)
	}
	return nil, fmt.Errorf("gitea: list %s: no empty page after %d pages", path, memberPages)
}

// ListTeams returns every team of the organization, Gitea's own team Owners
// included, or ErrOrgNotFound.
func (c *Client) ListTeams(ctx context.Context, org string) ([]Team, error) {
	teams, err := listAll[Team](ctx, c, "/orgs/"+url.PathEscape(org)+"/teams")
	if IsNotFound(err) {
		return nil, ErrOrgNotFound
	}
	return teams, err
}

// ConvergeTeam makes the team of that name equal to want: created when it is
// not among have, changed when its rights differ.
func (c *Client) ConvergeTeam(ctx context.Context, org string, have []Team, want Team) (Team, error) {
	method, path := http.MethodPost, "/orgs/"+url.PathEscape(org)+"/teams"
	for _, t := range have {
		if t.Name != want.Name {
			continue
		}
		if maps.Equal(t.UnitsMap, want.UnitsMap) && t.Description == want.Description &&
			t.IncludesAllRepositories == want.IncludesAllRepositories && t.CanCreateOrgRepo == want.CanCreateOrgRepo {
			return t, nil
		}
		method, path = http.MethodPatch, teamPath(t.ID)
		break
	}
	var got Team
	if _, _, err := c.do(ctx, method, path, want, &got); err != nil {
		return Team{}, fmt.Errorf("gitea: write the team %q: %w", want.Name, err)
	}
	return got, nil
}

func teamPath(id int64) string { return "/teams/" + strconv.FormatInt(id, 10) }

// ConvergeTeamRepos makes repo the only repository of the team.
func (c *Client) ConvergeTeamRepos(ctx context.Context, teamID int64, org, repo string) error {
	have, err := listAll[Repo](ctx, c, teamPath(teamID)+"/repos")
	if err != nil {
		return err
	}
	base := teamPath(teamID) + "/repos/" + url.PathEscape(org) + "/"
	found := false
	for _, r := range have {
		if r.Name == repo {
			found = true
			continue
		}
		if _, _, err := c.do(ctx, http.MethodDelete, base+url.PathEscape(r.Name), nil, nil); err != nil && !IsNotFound(err) {
			return fmt.Errorf("gitea: take the repository %q from a team: %w", r.Name, err)
		}
	}
	if found {
		return nil
	}
	if _, _, err := c.do(ctx, http.MethodPut, base+url.PathEscape(repo), nil, nil); err != nil {
		return fmt.Errorf("gitea: give the repository %q to a team: %w", repo, err)
	}
	return nil
}

// ListTeamMembers returns every account of the team.
func (c *Client) ListTeamMembers(ctx context.Context, teamID int64) ([]AdminUser, error) {
	return listAll[AdminUser](ctx, c, teamPath(teamID)+"/members")
}

// AddTeamMember puts the account into the team; it is then a member of the
// organization.
func (c *Client) AddTeamMember(ctx context.Context, teamID int64, username string) error {
	if _, _, err := c.do(ctx, http.MethodPut, teamPath(teamID)+"/members/"+url.PathEscape(username), nil, nil); err != nil {
		return fmt.Errorf("gitea: add %q to a team: %w", username, err)
	}
	return nil
}

// RemoveTeamMember takes the account out of the team. An absent one is not an
// error.
func (c *Client) RemoveTeamMember(ctx context.Context, teamID int64, username string) error {
	_, _, err := c.do(ctx, http.MethodDelete, teamPath(teamID)+"/members/"+url.PathEscape(username), nil, nil)
	if err != nil && !IsNotFound(err) {
		return fmt.Errorf("gitea: take %q out of a team: %w", username, err)
	}
	return nil
}

// RemoveOrgMember takes the account out of the organization and all its
// teams. An absent one is not an error.
func (c *Client) RemoveOrgMember(ctx context.Context, org, username string) error {
	_, _, err := c.do(ctx, http.MethodDelete, "/orgs/"+url.PathEscape(org)+"/members/"+url.PathEscape(username), nil, nil)
	if err != nil && !IsNotFound(err) {
		return fmt.Errorf("gitea: take %q out of the organization %q: %w", username, org, err)
	}
	return nil
}
