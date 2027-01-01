package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// Repo addresses one Git repository branch and the layout of the region
// files inside it (regionfile.Layout: the Org repo's root layout, or the
// Sovereign region repo's clusters/<fqdn>/…/platform layout).
type Repo struct {
	Owner  string
	Name   string
	Branch string
	// Path / Folder — regionfile.Layout{Root, Folder}.
	Path   string
	Folder string
}

// Layout is the region-file layout of the repo.
func (r Repo) Layout() regionfile.Layout {
	return regionfile.Layout{Root: r.Path, Folder: r.Folder}
}

// Leases is the same repository on the branch that holds the leases
// (regionfile.LeaseBranch).
func (r Repo) Leases() Repo {
	r.Branch = regionfile.LeaseBranch
	return r
}

// ErrConflict — a compare-and-swap write lost: the file moved since it was
// read. Not a failure; the next tick re-reads.
var ErrConflict = errors.New("continuum: git compare-and-swap lost")

// ErrNoAccess: the writer's Git server shows Continuum's robot nothing of a
// repository.
var ErrNoAccess = errors.New("continuum: " + gitwrite.ContinuumRobot + " sees nothing in the repository: it is missing or empty, or the robot has no access to it")

// Store is the Git surface Continuum uses: read a file with its blob SHA, and
// write it only if the SHA still matches. It is the ONLY write path the
// controller has to the platform (plus status on its own CRs).
type Store interface {
	Read(ctx context.Context, repo Repo, path string) (data []byte, sha string, found bool, err error)
	Write(ctx context.Context, repo Repo, path string, data []byte, sha, message string) error
}

// GiteaStore is Store over the writer region's Gitea, through the commit
// library gitwrite, as Continuum's own robot: an Organization repository (no
// Path) with the scope continuum-org, the Sovereign region repo (Path
// "clusters/<fqdn>") with continuum-fleet.
type GiteaStore struct {
	Writer gitwrite.Writer
}

// scope is the gitwrite scope of the files of repo. A Path that is not
// "clusters/<fqdn>" gives a scope that refuses every write.
func (r Repo) scope() gitwrite.Scope {
	root := strings.TrimSuffix(r.Path, "/")
	if root == "" {
		return gitwrite.ContinuumOrg()
	}
	fqdn, ok := strings.CutPrefix(root, "clusters/")
	if !ok {
		fqdn = ""
	}
	return gitwrite.ContinuumFleet(fqdn)
}

func (r Repo) gitRepo() gitwrite.Repo {
	return gitwrite.Repo{Owner: r.Owner, Name: r.Name, Branch: r.Branch}
}

// Read implements Store. A missing file is not found; a repository that is
// missing, or that Continuum's robot has no access to, is an error. Gitea
// answers both with the 404 of a missing file, so a file that is not found
// counts as missing only where the robot sees something in the repository: its
// default branch is never empty, the Organization's and the fleet's repository
// are both made with a first commit.
func (g GiteaStore) Read(ctx context.Context, repo Repo, path string) ([]byte, string, bool, error) {
	data, sha, err := g.Writer.Read(ctx, repo.scope(), repo.gitRepo(), path)
	if errors.Is(err, gitwrite.ErrNotFound) && !errors.Is(err, gitea.ErrRepoNotFound) {
		root, err := g.Writer.List(ctx, repo.scope(), gitwrite.Repo{Owner: repo.Owner, Name: repo.Name}, "")
		if err != nil {
			return nil, "", false, err
		}
		if len(root) == 0 {
			return nil, "", false, fmt.Errorf("%w: %s/%s", ErrNoAccess, repo.Owner, repo.Name)
		}
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	return data, sha, true, nil
}

// Write implements Store: one commit of the one file, with compare-and-swap
// on sha ("" means the file must not exist). The lease branch is created by
// the first write to it. The commit summary is the
// message cut to 72 characters; a message that was cut is kept in the
// trailer Detail, on one line.
func (g GiteaStore) Write(ctx context.Context, repo Repo, path string, data []byte, sha, message string) error {
	ifMatch := sha
	if ifMatch == "" {
		ifMatch = gitwrite.AbsentSHA
	}
	ch := gitwrite.Change{
		Scope:    repo.scope(),
		Repo:     repo.gitRepo(),
		Files:    []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: data, IfMatch: ifMatch}},
		Summary:  gitwrite.Summary(message),
		ChangeID: gitwrite.NewChangeID(),
		Via:      gitwrite.ViaController,
	}
	if repo.Branch == regionfile.LeaseBranch {
		ch.Mode = gitwrite.ModeOwnBranch
	}
	if ch.Summary != message {
		ch.Trailers = map[string]string{"Detail": strings.Join(strings.Fields(message), " ")}
	}
	_, err := g.Writer.Commit(ctx, ch)
	if gitwrite.IsConflict(err) {
		return ErrConflict
	}
	return err
}
