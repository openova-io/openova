package main

import (
	"context"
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

// No write waits for a peer region whose loss would take the release with it,
// unless the commits move by themselves: only automatic promotion does that.
func TestTheControllerKnowsWhetherTheCommitsMove(t *testing.T) {
	for _, auto := range []bool{true, false} {
		c := &controller.Controller{}
		wire(c, &writerlease.Promoter{Auto: auto})
		if c.GitWriterMoves != auto {
			t.Errorf("automatic promotion %t: GitWriterMoves is %t", auto, c.GitWriterMoves)
		}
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
