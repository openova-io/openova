package intent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// An Organization's name is given again after the Organization is removed; its identity never is. CreateOrganization
// mints the identity once and keeps it in the Organization's file, and every Application file this package writes for
// the Organization carries it, so a reader of the Organization's repository tells its own files from those of an
// earlier Organization of the same name. The Kubernetes uid is not the identity: the objects are applied from Git, so
// a cluster made again gives every Organization another uid. An Organization created before the identity existed has
// none, and none is ever given to it: its files have none either, and "none" equals "none".

// OrganizationIDAnnotation holds the identity of an Organization, on its own file and on its Application files.
const OrganizationIDAnnotation = "catalyst.openova.io/organization-id"

// OrganizationID is the identity obj carries; "" for none.
func OrganizationID(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	return obj.GetAnnotations()[OrganizationIDAnnotation]
}

// withOrganizationID sets obj's identity to id; "" removes it, so a caller never sets one of its own.
func withOrganizationID(obj *unstructured.Unstructured, id string) *unstructured.Unstructured {
	ann := obj.GetAnnotations()
	if ann[OrganizationIDAnnotation] == id {
		return obj
	}
	if ann == nil {
		ann = map[string]string{}
	}
	if ann[OrganizationIDAnnotation] = id; id == "" {
		delete(ann, OrganizationIDAnnotation)
	}
	obj.SetAnnotations(ann)
	return obj
}

// organizationIDOf reads the identity of Organization org from its file; "" when the file is absent or names none.
func organizationIDOf(ctx context.Context, d Deps, org string) (string, error) {
	if d.FQDN == "" || org == PlatformOrg {
		return "", nil
	}
	b, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, OrganizationPath(d.FQDN, org))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: the file of Organization %s cannot be read: %w", gitwrite.ErrUnavailable, org, err)
	}
	o, ok := parseFile(b)
	if !ok {
		return "", fmt.Errorf("the file of Organization %s holds no object", org)
	}
	return OrganizationID(o), nil
}

// OrganizationID is the identity of the Organization the mark was read for; "" for none.
func (m *Mark) OrganizationID() string { return m.orgID }

// StampOrganization puts the identity of Organization org on objs, Application files about to be proposed.
func StampOrganization(ctx context.Context, d Deps, org string, objs []*unstructured.Unstructured) error {
	id, err := organizationIDOf(ctx, d, org)
	if err != nil {
		return err
	}
	for _, o := range objs {
		withOrganizationID(o, id)
	}
	return nil
}

// ErrNoRobotToken: the robot of a repository has no token, or Git refuses the one it had. The organization-controller
// removes both with the Organization.
var ErrNoRobotToken = errors.New("intent: the robot of the repository has no valid token")

// noRobot reports whether err says that the robot of a repository is gone.
func noRobot(err error) bool {
	var h *gitea.HTTPError
	return errors.Is(err, ErrNoRobotToken) || (errors.As(err, &h) && h.Status == http.StatusUnauthorized)
}

// RepoLister lists a folder of a repository, as gitwrite.Writer.List does: a missing folder is empty, a missing
// repository is gitwrite.ErrNotFound. It has no commit.
type RepoLister interface {
	List(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error)
}

// OwnGitFromEnv is Deps.OwnGit of production: the Git server (CATALYST_GITEA_URL) with catalyst-api's own token of
// it (CATALYST_GITEA_TOKEN, the one its catalogue routes use, handler.NewGiteaClientFromEnv), read through getenv;
// nil when either is empty. Every commit of this package stays the robot's its scope names (RobotTokens): the token
// of the API is used for a list only, of a repository whose robot is gone.
func OwnGitFromEnv(getenv func(string) string) (RepoLister, error) {
	base, token := strings.TrimSpace(getenv("CATALYST_GITEA_URL")), strings.TrimSpace(getenv("CATALYST_GITEA_TOKEN"))
	if base == "" || token == "" {
		return nil, nil
	}
	// The robot domain is one gitwrite.New asks for; the lister commits nothing, so no identity of it is ever used.
	w, err := gitwrite.New(gitwrite.Config{BaseURL: base, Tokens: gitwrite.SharedTokenSource(token), RobotDomain: "robots.invalid"})
	if err != nil {
		return nil, err
	}
	return listOnly{w}, nil
}

// listOnly hides every method of the client but List, so no caller reaches a commit with the API's own token.
type listOnly struct{ c *gitwrite.Client }

func (l listOnly) List(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	return l.c.List(ctx, s, r, dir)
}

// ApplicationFiles are the paths of the Application files in the repository of Organization org; none without a
// repository. The repository outlives its robot: where the robot is gone, the repository is read with the API's own
// access (Deps.OwnGit). Without that access the answer is ErrNoRobotToken, never "none": the files of a removed
// Organization that stand would otherwise free its name, and the next Organization of the name would run them.
func ApplicationFiles(ctx context.Context, d Deps, org string) ([]string, error) {
	entries, err := d.Git.List(ctx, gitwrite.OrgIntent(org), TenantRepo(org), ApplicationsDir)
	if noRobot(err) {
		if d.OwnGit == nil {
			return nil, fmt.Errorf("%w: %w", ErrNoRobotToken, err)
		}
		entries, err = d.OwnGit.List(ctx, gitwrite.OrgIntent(org), TenantRepo(org), ApplicationsDir)
	}
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	var out []string
	for _, en := range entries {
		if !en.IsDir && (strings.HasSuffix(en.Path, ".yaml") || strings.HasSuffix(en.Path, ".yml")) {
			out = append(out, en.Path)
		}
	}
	return out, nil
}

// DeleteApplications deletes every Application file of Organization org in one commit: the removal of the Organization
// takes its Applications with it. EpochsPath stays, so a binding path is never handed out twice, also not to a later
// Organization of the name. Nothing to delete commits nothing, also without the robot. Files to delete without the
// robot that writes the repository are ErrNoRobotToken: the robot goes with the Organization, so the removal calls
// it while the Organization's record stands.
func DeleteApplications(ctx context.Context, d Deps, org string, author gitwrite.Identity, via gitwrite.Via) error {
	paths, err := ApplicationFiles(ctx, d, org)
	if err != nil || len(paths) == 0 {
		return err
	}
	change := gitwrite.Change{Scope: gitwrite.OrgIntent(org), Repo: TenantRepo(org), Author: author, Via: via,
		ChangeID: gitwrite.NewChangeID(), Summary: "Delete the Applications of a removed Organization"}
	for _, p := range paths {
		change.Files = append(change.Files, gitwrite.FileChange{Path: p, Op: gitwrite.OpDelete})
	}
	_, err = commitApplications(ctx, d.Git, org, change)
	if noRobot(err) {
		return fmt.Errorf("%w: %w", ErrNoRobotToken, err)
	}
	return err
}
