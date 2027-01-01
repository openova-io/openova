package gitea

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// answer is what the stub says to one request ("METHOD path?query"); the
// answers of a repeated request are given in order, the last one stays.
type answer struct {
	status int
	body   string
}

func stubServer(t *testing.T, answers map[string][]answer) (c *Client, requests *[]string) {
	t.Helper()
	requests = &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + strings.TrimPrefix(r.URL.RequestURI(), "/api/v1")
		body, _ := io.ReadAll(r.Body)
		*requests = append(*requests, strings.TrimSpace(key+" "+string(body)))
		a := answers[key]
		if len(a) == 0 {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		if len(a) > 1 {
			answers[key] = a[1:]
		}
		w.WriteHeader(a[0].status)
		_, _ = w.Write([]byte(a[0].body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "t"), requests
}

const (
	findAna   = "GET /admin/users?login_name=sub-ana&source_id=1"
	accountOf = `{"id":7,"username":"ana.sub","source_id":1,"login_name":"sub-ana"}`
)

var ana = SourceUser{SourceID: 1, LoginName: "sub-ana", Username: "ana.sub", Email: "ana@acme.example"}

func TestEnsureSourceUser(t *testing.T) {
	const create = "POST /admin/users"
	refused := answer{422, `{"message":"e-mail already in use"}`}
	for _, tc := range []struct {
		name    string
		answers map[string][]answer
		want    string
		err     error
		creates int
	}{
		{"an account of the identity is used", map[string][]answer{findAna: {{200, "[" + accountOf + "]"}}}, "ana.sub", nil, 0},
		{"a new person gets an account", map[string][]answer{findAna: {{200, "[]"}}, create: {{201, accountOf}}}, "ana.sub", nil, 1},
		{"an account of the same address is not taken over", map[string][]answer{findAna: {{200, "[]"}}, create: {refused}}, "", ErrAccountTaken, 1},
		{"a sign-in that was quicker is used", map[string][]answer{findAna: {{200, "[]"}, {200, "[" + accountOf + "]"}}, create: {refused}}, "ana.sub", nil, 1},
		{"an answer about somebody else is not believed", map[string][]answer{findAna: {{200, `[{"username":"root"},{"username":"bo","source_id":1,"login_name":"sub-bo"}]`}}, create: {refused}}, "", ErrAccountTaken, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, requests := stubServer(t, tc.answers)
			got, err := c.EnsureSourceUser(context.Background(), ana)
			if got.Username != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("got %+v, %v; want %q, %v", got, err, tc.want, tc.err)
			}
			creates := 0
			for _, r := range *requests {
				if strings.HasPrefix(r, create) {
					creates++
					if !strings.Contains(r, `"source_id":1,"login_name":"sub-ana"`) {
						t.Errorf("the new account is not bound to the identity: %s", r)
					}
				}
			}
			if creates != tc.creates {
				t.Errorf("%d creates, want %d", creates, tc.creates)
			}
		})
	}
}

func TestEnsureSourceUser_AFaultIsNotATakenAccount(t *testing.T) {
	c, _ := stubServer(t, map[string][]answer{findAna: {{200, "[]"}}, "POST /admin/users": {{500, "down"}}})
	if _, err := c.EnsureSourceUser(context.Background(), ana); err == nil || errors.Is(err, ErrAccountTaken) {
		t.Fatalf("err = %v, want a fault that is not ErrAccountTaken", err)
	}
}

func TestIsPerson_LocalAccountsAreNot(t *testing.T) {
	if (AdminUser{Username: "gitea_admin"}).IsPerson() || !(AdminUser{SourceID: 1, LoginName: "sub"}).IsPerson() {
		t.Error("only an account of a sign-in source is a person")
	}
}

func TestListTeams_EveryPageAndAnAbsentOrganization(t *testing.T) {
	const p = "GET /orgs/acme/teams?limit=50&page="
	c, _ := stubServer(t, map[string][]answer{
		p + "1": {{200, `[{"id":1,"name":"Owners"},{"id":2,"name":"viewers"}]`}},
		p + "2": {{200, `[{"id":3,"name":"developers"}]`}},
		p + "3": {{200, `[]`}},
	})
	teams, err := c.ListTeams(context.Background(), "acme")
	if err != nil || len(teams) != 3 || teams[2].ID != 3 {
		t.Fatalf("teams = %+v, %v", teams, err)
	}
	if _, err := c.ListTeams(context.Background(), "absent"); !errors.Is(err, ErrOrgNotFound) {
		t.Errorf("absent organization: %v, want ErrOrgNotFound", err)
	}
}

func TestConvergeTeam_WritesOnlyADifference(t *testing.T) {
	want := Team{Name: "viewers", Description: "d", Permission: "read", UnitsMap: map[string]string{"repo.code": "read"}}
	same := want
	same.ID = 2
	wider := same
	wider.UnitsMap = map[string]string{"repo.code": "write"}
	all := same
	all.IncludesAllRepositories = true
	for name, tc := range map[string]struct {
		have  []Team
		write string
	}{
		"equal":                 {[]Team{same}, ""},
		"absent":                {nil, "POST /orgs/acme/teams"},
		"more rights":           {[]Team{wider}, "PATCH /teams/2"},
		"holds each repository": {[]Team{all}, "PATCH /teams/2"},
	} {
		t.Run(name, func(t *testing.T) {
			ok := []answer{{200, `{"id":2,"name":"viewers"}`}}
			c, requests := stubServer(t, map[string][]answer{"POST /orgs/acme/teams": ok, "PATCH /teams/2": ok})
			got, err := c.ConvergeTeam(context.Background(), "acme", tc.have, want)
			if err != nil || got.ID != 2 {
				t.Fatalf("got %+v, %v", got, err)
			}
			if tc.write == "" {
				if len(*requests) != 0 {
					t.Errorf("an equal team was written: %v", *requests)
				}
				return
			}
			if len(*requests) != 1 || !strings.HasPrefix((*requests)[0], tc.write+" ") ||
				!strings.Contains((*requests)[0], `"units_map":{"repo.code":"read"},"includes_all_repositories":false`) {
				t.Errorf("requests = %v, want one %s with the full rights", *requests, tc.write)
			}
		})
	}
}

func TestConvergeTeamRepos_OnlyTheOneRepository(t *testing.T) {
	c, requests := stubServer(t, map[string][]answer{
		"GET /teams/2/repos?limit=50&page=1":         {{200, `[{"name":"catalyst-tenant"}]`}},
		"GET /teams/2/repos?limit=50&page=2":         {{200, `[]`}},
		"DELETE /teams/2/repos/acme/catalyst-tenant": {{204, ""}},
		"PUT /teams/2/repos/acme/work":               {{204, ""}},
	})
	if err := c.ConvergeTeamRepos(context.Background(), 2, "acme", "work"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"DELETE /teams/2/repos/acme/catalyst-tenant", "PUT /teams/2/repos/acme/work"}; !slices.Equal((*requests)[2:], want) {
		t.Errorf("writes = %v, want %v", (*requests)[2:], want)
	}
}

func TestRemove_AnAbsentMemberIsDoneAndAFaultIsNot(t *testing.T) {
	c, _ := stubServer(t, map[string][]answer{
		"DELETE /orgs/acme/members/bo": {{500, "down"}},
		"DELETE /teams/2/members/bo":   {{500, "down"}},
	})
	ctx := context.Background()
	if err := errors.Join(c.RemoveOrgMember(ctx, "acme", "gone"), c.RemoveTeamMember(ctx, 2, "gone")); err != nil {
		t.Errorf("an absent member: %v", err)
	}
	if c.RemoveOrgMember(ctx, "acme", "bo") == nil || c.RemoveTeamMember(ctx, 2, "bo") == nil {
		t.Error("a failed removal was taken for done")
	}
}
