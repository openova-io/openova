package modelkeys

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

type oneToken struct{}

func (oneToken) Token(context.Context, string) (string, error) { return "tok", nil }

// AIP-623: "not registered" is what the registry itself shows. Every other
// answer to the read of its file, whoever gives it, is an error, so the key
// keeps its note.
func TestRevokeBelievesOnlyTheRegistry(t *testing.T) {
	const missing = `{"message":"object does not exist [id: , rel_path: x]"}`
	own := "clusters/" + testFQDN
	dir := func(path string) string { return `{"path":"` + path + `","type":"dir","sha":"1"}` }
	// repo answers the listing of a folder with the entries given for it, all else with 404.
	repo := func(folders map[string]string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, folder, _ := strings.Cut(r.URL.Path, "/contents/")
			if entries, ok := folders[folder]; ok {
				_, _ = w.Write([]byte("[" + entries + "]"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(missing))
		}
	}
	same := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}
	}
	whole := map[string]string{"": dir("clusters"), "clusters": dir(own), own: dir(own + "/regions")}
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		absent bool
	}{
		"the repository does not list the file's folder": {repo(whole), true},
		"the repository does not list the file": {repo(map[string]string{"": dir("clusters"), "clusters": dir(own), own: dir(own + "/intent"),
			own + "/intent": dir(own + "/intent/model-keys"), own + "/intent/model-keys": `{"path":"` + own + `/intent/model-keys/acme.yaml","type":"file","sha":"2"}`}), true},
		"the folder lists the file that was not read": {repo(map[string]string{"": dir("clusters"), "clusters": dir(own), own: dir(own + "/intent"),
			own + "/intent": dir(own + "/intent/model-keys"), own + "/intent/model-keys": `{"path":"` + RegistryPath(testFQDN, ChildOrganization(childFQDN)) + `","type":"file","sha":"2"}`}), false},
		"a repository of another Sovereign":           {repo(map[string]string{"": dir("clusters"), "clusters": dir("clusters/other.example.org")}), false},
		"a repository without clusters":               {repo(map[string]string{"": dir("docs")}), false},
		"an empty repository":                         {repo(map[string]string{"": ""}), false},
		"a repository that is missing or not visible": {same(404, `{"message":"repository does not exist"}`), false},
		"a path that is not found and nothing else":   {same(404, missing), false},
		"404 of another server":                       {same(404, "404 page not found"), false},
		"200 with an empty body":                      {same(200, ""), false},
		"200 with an empty object":                    {same(200, "{}"), false},
		"200 with an empty list":                      {same(200, "[]"), false},
		"200 with a page":                             {same(200, "<html>"), false},
		"401":                                         {same(401, ""), false},
		"403":                                         {same(403, ""), false},
		"500":                                         {same(500, ""), false},
		"a redirect to a repository without the file": {nil, false},
		"a redirect of the file alone, the folders stay": {func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ".yaml") {
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
				return
			}
			repo(whole)(w, r)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.answer == nil {
				other := httptest.NewServer(repo(whole))
				t.Cleanup(other.Close)
				tc.answer = func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusMovedPermanently)
				}
			}
			srv := httptest.NewServer(tc.answer)
			t.Cleanup(srv.Close)
			git, err := gitwrite.New(gitwrite.Config{BaseURL: srv.URL, Tokens: oneToken{}, RobotDomain: "robots.example.org"})
			if err != nil {
				t.Fatal(err)
			}
			h := newHarness(t)
			d, _ := h.route.Intent()
			d.Git = git
			h.route.Intent = func() (intent.Deps, error) { return d, nil }
			if err := h.route.Revoke(context.Background(), childFQDN, "0123456789abcdef"); (err == nil) != tc.absent {
				t.Errorf("Revoke = %v, want the key not registered: %v", err, tc.absent)
			}
		})
	}
}
