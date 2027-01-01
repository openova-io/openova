package changeproposal

import (
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agentproject"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// TestAgentProposesNoProject: the mark of a project (agentproject.Label) is a
// person's to give. A proposal of an agent that puts an Application into a
// project, or into another one, is refused before anything is written; one
// that keeps the mark main holds goes through, and so does a person's that
// sets it.
func TestAgentProposesNoProject(t *testing.T) {
	marked := func(project string, replicas int) File {
		return File{Path: "intent/applications/site.yaml", Content: withLabel(appDoc("site", "acme", replicas), agentproject.Label, project)}
	}
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		main   string // the project of the file in main; "-" for no file
		file   File
		status int
	}{
		{"an agent marks a new Application", agent("developer"), "-", marked("shop", 2), http.StatusUnprocessableEntity},
		{"an agent marks one without a project", agent("developer"), "", marked("shop", 2), http.StatusUnprocessableEntity},
		{"an agent moves one to another project", agent("developer"), "wiki", marked("shop", 2), http.StatusUnprocessableEntity},
		{"an agent sets an empty mark on a marked one", agent("developer"), "wiki", marked("", 2), http.StatusUnprocessableEntity},
		{"an agent keeps the mark", agent("developer"), "wiki", marked("wiki", 2), http.StatusAccepted},
		{"an agent, no mark on either side", agent("developer"), "", site(2), http.StatusAccepted},
		{"a person marks one", person("developer"), "", marked("shop", 2), http.StatusAccepted},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			switch c.main {
			case "-":
			case "":
				r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", []byte(site(1).Content))
			default:
				r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", []byte(marked(c.main, 1).Content))
			}
			rec := call(r.route, c.claims, reqBody("Raise the replicas of site", "", c.file))
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d; body %s", rec.Code, c.status, rec.Body.String())
			}
			if c.status == http.StatusUnprocessableEntity {
				if m := decodeMap(t, rec); m["error"] != "invalid-application" || !strings.Contains(rec.Body.String(), agentproject.Label) || len(r.git.Commits()) != 0 {
					t.Fatalf("%v, %d commits; want invalid-application naming the label, and none", m, len(r.git.Commits()))
				}
			}
		})
	}
}
