package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
	"github.com/openova-io/openova/core/controllers/continuum/internal/drill"
	"github.com/openova-io/openova/core/controllers/continuum/internal/writerlease"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// The controller asks the lease itself which region is the writer, at the
// moment it wants to know: a lease that moves is another answer.
func TestTheControllerAsksTheLeaseWhoTheWriterIs(t *testing.T) {
	slot := `{"holder":"fsn","expiresAt":"2999-01-01T00:00:00Z","generation":1}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(slot)) }))
	t.Cleanup(srv.Close)
	h := &writerlease.Holder{Region: "hel", Slot: "s/writer", TTL: time.Minute,
		Client: writerlease.Client{BaseURL: srv.URL, Auth: func() (string, error) { return "", nil }, HTTP: srv.Client()}}
	c := &controller.Controller{GitRegion: "fsn"}
	wire(c, &writerlease.Promoter{Holder: h})
	if c.Rights == nil {
		t.Error("the controller has no register of which region may confirm alone")
	}
	if got := c.GitWriter(); got.Region != "" {
		t.Errorf("before the lease was read the writer is %+v", got)
	}
	if _, _, err := h.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.GitWriter(); got.Region != "fsn" {
		t.Errorf("the writer is %+v, want fsn", got)
	}
	slot = `{"holder":"nbg","expiresAt":"2999-01-01T00:00:00Z","generation":2}`
	if _, _, err := h.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.GitWriter(); got.Region != "nbg" {
		t.Errorf("after the lease moved the writer is %+v, want nbg", got)
	}
}

// The controller of a region with a writer lease runs the loss drill: a
// declared drill gets its first numbered write on the writer's Git server.
func TestTheControllerRunsTheLossDrill(t *testing.T) {
	const fqdn = "sovereign.example"
	repo := gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}
	now := time.Now().UTC()
	git := map[string]*fake.Writer{}
	for _, r := range []string{"fsn", "hel"} {
		git[r] = fake.New()
		t.Cleanup(git[r].Close)
		git[r].Put(repo, drill.DeclarationPath(fqdn), []byte("name: d1\nlostRegion: fsn\nfrom: "+
			now.Add(-time.Minute).Format(time.RFC3339)+"\nuntil: "+now.Add(30*time.Minute).Format(time.RFC3339)+"\n"))
	}
	c := &controller.Controller{}
	wire(c, &writerlease.Promoter{
		Self: "hel", Default: "fsn", Regions: []string{"fsn", "hel"}, FQDN: fqdn, Repo: repo,
		Git:       func(r string) gitwrite.Writer { return git[r] },
		Holder:    &writerlease.Holder{Region: "hel"},
		Reachable: func(context.Context, string) bool { return true },
	})
	if c.PromotedFrom == nil {
		t.Error("the controller does not learn of a promotion")
	}
	if c.Drill == nil {
		t.Fatal("the controller runs no loss drill")
	}
	if err := c.Drill(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := git["fsn"].Read(context.Background(), gitwrite.ContinuumFleet(fqdn), repo, drill.RecordPath(fqdn, "d1", "hel")); err != nil {
		t.Errorf("the declared drill has no numbered write on the writer: %v", err)
	}
}

// In a follower region the Secret of the Git token is written after the
// controller has started, and nothing restarts it for that: the token must be
// read when it is used.
func TestTheGitTokenIsReadWhenItIsUsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	t.Setenv("GITEA_TOKEN_FILE", path)
	tokens := gitToken()
	if err := os.WriteFile(path, []byte("written-later\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := tokens.Token(context.Background(), gitwrite.ContinuumRobot); err != nil || got != "written-later" {
		t.Errorf("token = %q, %v; want the one written after the start", got, err)
	}
	if _, err := tokens.Token(context.Background(), gitwrite.SharedRobot); err == nil {
		t.Error("the shared robot gets Continuum's token, want an error")
	}
}
