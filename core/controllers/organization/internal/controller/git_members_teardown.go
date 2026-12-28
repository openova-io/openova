// git_members_teardown.go closes the Git server behind a deleted Organization
// (ACC-639): its people are members of nothing and its work repository is gone,
// in every region, before the name can be used again. Without it the people
// would keep their access, and the next Organization of the same name would
// receive the files of the first.
//
// The finalizer is written before the first member or the work repository is
// made and goes only after one pass has succeeded in every region: a region
// that does not answer holds the deletion, and the condition says so.
package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

const (
	// GitMembersFinalizer holds a deleted Organization until its people and
	// its work repository are gone at every Git server.
	GitMembersFinalizer = "orgs.openova.io/git-members"

	// GitAccessNotClosedReason is the reason of condition TeardownConditionType
	// while a Git server still holds people or the work repository.
	GitAccessNotClosedReason = "GitAccessNotClosed"

	// gitDeleteTimeout bounds the deletion of the repository in one region.
	gitDeleteTimeout = 20 * time.Second
)

func ensureGitMembersFinalizer(org *orgapi.Organization) bool {
	if containsFinalizer(org.Finalizers, GitMembersFinalizer) {
		return false
	}
	org.Finalizers = append(org.Finalizers, GitMembersFinalizer)
	return true
}

func removeGitMembersFinalizer(org *orgapi.Organization) bool {
	before := len(org.Finalizers)
	org.Finalizers = slices.DeleteFunc(org.Finalizers, func(f string) bool { return f == GitMembersFinalizer })
	return len(org.Finalizers) != before
}

// closeGitOrganization takes every person out of the Organization and deletes
// its work repository, in every region. The writer comes first: its deletion
// ends the copying to the others. One region's fault does not hold the others.
func (r *Reconciler) closeGitOrganization(ctx context.Context, gitOrg string) error {
	defer r.sayGitMembersChanged()
	var errs []error
	for i, region := range r.GiteaClient.OAuthRegions() {
		name := "the region that writes"
		if i > 0 {
			name = "region " + region.Region
		}
		if err := closeMembers(ctx, region.Client, gitOrg); err != nil {
			errs = append(errs, fmt.Errorf("%s: members: %w", name, err))
		}
		// The writer's own client, not a copy of it: it remembers which
		// repositories it has copied and must forget this one.
		if err := deleteWorkRepository(ctx, region.Client, gitOrg); err != nil {
			errs = append(errs, fmt.Errorf("%s: repository %s: %w", name, workRepoName, err))
		}
	}
	return errors.Join(errs...)
}

func deleteWorkRepository(ctx context.Context, c *gitea.Client, gitOrg string) error {
	ctx, cancel := context.WithTimeout(ctx, gitDeleteTimeout)
	defer cancel()
	return c.DeleteRepo(ctx, gitOrg, workRepoName)
}

func gitAccessNotClosedMessage(err error) string {
	return "the people of the Organization or its repository " + workRepoName +
		" are still at a Git server, the name stays taken until they are gone: " +
		strings.ReplaceAll(err.Error(), "\n", "; ")
}
