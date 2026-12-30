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

// ApplicationFiles are the paths of the Application files in the repository of Organization org; none without a
// repository. A robot that is gone is ErrNoRobotToken: nobody can read the repository until an Organization of the
// name exists again.
func ApplicationFiles(ctx context.Context, d Deps, org string) ([]string, error) {
	entries, err := d.Git.List(ctx, gitwrite.OrgIntent(org), TenantRepo(org), ApplicationsDir)
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		return nil, nil
	case noRobot(err):
		return nil, fmt.Errorf("%w: %w", ErrNoRobotToken, err)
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
// Organization of the name. Nothing to delete commits nothing. The removal calls it while the Organization lives: the
// robot that writes the repository goes with the Organization (ErrNoRobotToken).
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
	_, err = d.Git.Commit(ctx, change)
	if noRobot(err) {
		return fmt.Errorf("%w: %w", ErrNoRobotToken, err)
	}
	return err
}
