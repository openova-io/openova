// git_members.go keeps the people of an Organization at the Git server
// (ACC-639): every person of spec.owners is a member of the Organization's
// Gitea organization with the rights of the role, and of the work repository
// alone; a person who leaves the list is a member of nothing.
//
// The rules:
//
//   - A person is the identity of the sign-in (the Keycloak user id), never a
//     name or an address. The account is made before the first sign-in, bound
//     to that identity, so the sign-in arrives in it as a member.
//   - An account that merely has the same name or address is never taken over:
//     it is reported and gets nothing.
//   - An empty list removes nobody, and neither does a list that could not be
//     read: a roster that is wrong as a whole shuts nobody out. A list whose
//     every owner was looked at and refused for an unproven address is read.
//   - The local accounts of the Git server (the administrator, the robots)
//     are never touched.
//   - The repository of the desired state (catalyst-tenant) stays closed: no
//     team of people holds it, people change it through the platform only.
//   - People are members at the writer region's Git server only. A follower's
//     repositories are copies; whoever is still a member there (the region was
//     the writer before) is taken out, so that a removal holds everywhere.
//   - The step walks people and teams in a fixed order: its message is part of
//     the status, and a status that changes starts the next pass.
//   - A deleted Organization takes its people out and its work repository away
//     before its name is free again (git_members_teardown.go).
package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

const (
	// GitMembersReadyCondition says whether the Git server holds the people
	// of the Organization.
	GitMembersReadyCondition = "GitMembersReady"

	// workRepoName is the repository for daily work of every Organization.
	workRepoName = "work"

	// workRepoDescription stands above the repository's files, and Gitea
	// makes the first page (README.md) from it when it creates the
	// repository. Afterwards the page belongs to the people.
	workRepoDescription = "The daily work of the Organization: code, issues and pull requests. " +
		"The settings of its Applications are changed in the console, not here. " +
		"On a platform with a second region the code is copied there; issues and pull requests are not copied " +
		"and are lost with the first region."

	// DefaultGitSignInSource is the id of the single sign-on source at the Git
	// server: the first and only source a fresh server gets.
	DefaultGitSignInSource = 1

	// gitFollowerTimeout bounds the work toward one follower region.
	gitFollowerTimeout = 20 * time.Second
)

// The teams of people. Their units name every right in full; a unit that is
// not named (packages, actions) is closed.
var gitTeams = []gitea.Team{
	gitTeam("administrators", "Owners and admins of the Organization", "write", "write"),
	gitTeam("developers", "Developers of the Organization", "write", "read"),
	gitTeam("viewers", "Viewers of the Organization", "read", "read"),
}

// gitTeamOfRole is the team of each role of spec.owners.
var gitTeamOfRole = map[string]string{
	"owner": "administrators", "admin": "administrators", "developer": "developers", "viewer": "viewers",
}

func gitTeam(name, description, daily, rest string) gitea.Team {
	return gitea.Team{Name: name, Description: description, Permission: rest, UnitsMap: map[string]string{
		"repo.code": daily, "repo.issues": daily, "repo.pulls": daily,
		"repo.releases": rest, "repo.wiki": rest, "repo.projects": rest,
	}}
}

// gitPerson is one person of the roster with a proven identity.
type gitPerson struct {
	subject, email, team string
}

// gitMembersCondition runs the step and says how it ended. waiting is true
// when something is open that no watch announces; err is a failed call, which
// the caller hands to the work queue after the status is written.
func (r *Reconciler) gitMembersCondition(ctx context.Context, org *orgapi.Organization, groupID, gitOrg string) (cond orgapi.Condition, waiting bool, err error) {
	return r.gitPeopleCondition(ctx, org, groupID, gitOrg, nil, r.ensureWorkRepository(ctx, gitOrg))
}

// gitMembersOfAFailedPass keeps the people at the Git server in a pass that ends
// early because the group step refused an owner or the Organization's own realm
// failed: neither may leave a membership to somebody who was taken off the list.
// refusal is the error of the group step, or nil. It does nothing while the
// Organization has no place at the Git server yet, and nothing when an owner
// was refused for anything but an unproven address, or the group was not looked
// at: that owner stays as he is (rosterAfter), and the next pass decides.
func (r *Reconciler) gitMembersOfAFailedPass(ctx context.Context, org *orgapi.Organization, groupID string, refusal error) []orgapi.Condition {
	unproven := map[string]bool{}
	for _, m := range rosterAfter(realmMembers(org), refusal) {
		if m.Held {
			return nil
		}
		if m.Unproven {
			unproven[m.Email] = true
		}
	}
	if _, err := r.GiteaClient.GetOrg(ctx, org.Spec.Slug); errors.Is(err, gitea.ErrOrgNotFound) {
		return nil
	}
	cond, _, _ := r.gitPeopleCondition(ctx, org, groupID, org.Spec.Slug, unproven, nil)
	return []orgapi.Condition{cond}
}

// gitPeopleCondition is gitMembersCondition after the work repository, whose
// error repoErr it reports beside its own. unproven are the addresses the group
// step refused because nobody has proven them.
func (r *Reconciler) gitPeopleCondition(ctx context.Context, org *orgapi.Organization, groupID, gitOrg string, unproven map[string]bool, repoErr error) (cond orgapi.Condition, waiting bool, err error) {
	cond = orgapi.Condition{
		Type: GitMembersReadyCondition, Status: "False", LastTransitionTime: metav1.NewTime(time.Now()),
	}
	err = repoErr
	if len(ownerEmails(org)) == 0 {
		cond.Reason = "NoMembersNamed"
		cond.Message = "the Organization names nobody (spec.owners is empty): nobody was added or removed at the Git server, name at least one owner"
		if err != nil {
			cond.Message += "; " + err.Error()
		}
		return cond, false, err
	}
	open, memberErr := r.syncGitMembers(ctx, org, groupID, gitOrg, unproven)
	err = errors.Join(err, memberErr)
	open = append(open, r.closeFollowerMembers(ctx, gitOrg)...)

	switch {
	case err != nil:
		cond.Reason = "GitMembersFailed"
		cond.Message = strings.Join(append([]string{strings.ReplaceAll(err.Error(), "\n", "; ")}, open...), "; ")
	case len(open) > 0:
		cond.Reason = gitMembersIncomplete
		cond.Message = strings.Join(open, "; ")
	default:
		cond.Status = "True"
		cond.Reason = gitMembersSynced
		cond.Message = "every person of the Organization is a member at the Git server, and nobody else"
	}
	return cond, len(open) > 0, err
}

// The two reasons of a pass that went through: whoever is not a member at the
// Git server is none.
const (
	gitMembersSynced     = "GitMembersSynced"
	gitMembersIncomplete = "GitMembersIncomplete"
)

// gitMembersBrought says whether the last pass over the people went through.
func gitMembersBrought(org *orgapi.Organization) bool {
	return slices.ContainsFunc(org.Status.Conditions, func(c orgapi.Condition) bool {
		return c.Type == GitMembersReadyCondition && (c.Reason == gitMembersSynced || c.Reason == gitMembersIncomplete)
	})
}

// ensureWorkRepository creates the work repository. Nothing is written into
// one that exists.
func (r *Reconciler) ensureWorkRepository(ctx context.Context, gitOrg string) error {
	if _, err := r.GiteaClient.EnsureRepo(ctx, gitOrg, workRepoName, workRepoDescription, true); err != nil {
		return fmt.Errorf("work repository: %w", err)
	}
	return nil
}

// syncGitMembers makes the members of the Gitea organization the people of
// the roster. One person's fault does not hold the others; open names what
// waits for a person.
func (r *Reconciler) syncGitMembers(ctx context.Context, org *orgapi.Organization, groupID, gitOrg string, unproven map[string]bool) (open []string, err error) {
	people, open, err := r.gitPeople(ctx, org, groupID, unproven)
	if err != nil {
		return open, err
	}
	teams, err := r.GiteaClient.ListTeams(ctx, gitOrg)
	if err != nil {
		return open, err
	}

	var errs []error
	teamIDs := map[string]int64{}
	for _, want := range gitTeams {
		got, err := r.GiteaClient.ConvergeTeam(ctx, gitOrg, teams, want)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		teamIDs[want.Name] = got.ID
		if err := r.GiteaClient.ConvergeTeamRepos(ctx, got.ID, gitOrg, workRepoName); err != nil {
			errs = append(errs, err)
		}
	}

	// Who is where now, in every team: Gitea's own team Owners and a team
	// made by hand give access too.
	in := map[string]map[int64]bool{}
	accounts := map[string]gitea.AdminUser{}
	for _, t := range teams {
		members, err := r.GiteaClient.ListTeamMembers(ctx, t.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, m := range members {
			if !m.IsPerson() {
				continue
			}
			if in[m.Username] == nil {
				in[m.Username] = map[int64]bool{}
			}
			in[m.Username][t.ID] = true
			accounts[m.Username] = m
		}
	}

	// Who came or left gets or loses the Git clients of the products
	// (git_client.go), also when this step ends with an error.
	changed := false
	defer func() {
		if changed {
			r.sayGitMembersChanged()
		}
	}()

	// Leavers first: their removal waits for nobody's account.
	source := r.gitSignInSource()
	for _, name := range slices.Sorted(maps.Keys(accounts)) {
		m := accounts[name]
		if _, stays := people[m.LoginName]; stays && m.SourceID == source {
			continue
		}
		if err := r.GiteaClient.RemoveOrgMember(ctx, gitOrg, name); err != nil {
			errs = append(errs, err)
			continue
		}
		changed = true
	}

	for _, subject := range slices.Sorted(maps.Keys(people)) {
		p := people[subject]
		teamID, ok := teamIDs[p.team]
		if !ok {
			continue // the team's own error is reported above
		}
		account, err := r.GiteaClient.EnsureSourceUser(ctx, gitea.SourceUser{
			SourceID: source, LoginName: p.subject, Username: gitUsername(p.email, p.subject), Email: p.email,
		})
		if errors.Is(err, gitea.ErrAccountTaken) {
			open = append(open, fmt.Sprintf("%s: another account of the Git server holds this address, or the sign-in source is not there yet; the person is not a member", p.email))
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// Into the new team before out of the old one: a changed role never
		// leaves the person with nothing.
		if !in[account.Username][teamID] {
			if err := r.GiteaClient.AddTeamMember(ctx, teamID, account.Username); err != nil {
				errs = append(errs, err)
				continue
			}
			changed = true
		}
		for _, old := range slices.Sorted(maps.Keys(in[account.Username])) {
			if old == teamID {
				continue
			}
			if err := r.GiteaClient.RemoveTeamMember(ctx, old, account.Username); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return open, errors.Join(errs...)
}

// sayGitMembersChanged starts a pass over the Git clients of the products.
func (r *Reconciler) sayGitMembersChanged() {
	if r.gitMembersChanged != nil {
		r.gitMembersChanged.notify()
	}
}

const gitAddressNotVerified = ": the address is not verified, the person is not a member"

// gitPeople joins the roster with the identities of the Organization's group
// (EnsureGroupMembers has just made it equal to the roster), keyed by subject.
// Only a proven address counts.
//
// The group step keeps the addresses of unproven out of the group, so their
// absence says nothing about the group. When anybody else is listed and the
// group holds none of them, the group is not the list's: an error, and nobody
// is removed.
func (r *Reconciler) gitPeople(ctx context.Context, org *orgapi.Organization, groupID string, unproven map[string]bool) (map[string]gitPerson, []string, error) {
	identities, err := r.Keycloak.GroupMembers(ctx, groupID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the identities of the Organization: %w", err)
	}
	byEmail := map[string]GroupMember{}
	for _, m := range identities {
		byEmail[strings.ToLower(strings.TrimSpace(m.Email))] = m
	}
	people := map[string]gitPerson{}
	var open []string
	seen := map[string]bool{}
	refused, expected, found := 0, 0, 0
	for _, o := range org.Spec.People() {
		email := strings.ToLower(strings.TrimSpace(o.Email))
		if email == "" || seen[email] {
			continue
		}
		seen[email] = true
		if unproven[email] {
			refused++
			open = append(open, email+gitAddressNotVerified)
			continue
		}
		expected++
		id, ok := byEmail[email]
		if !ok || id.ID == "" {
			open = append(open, email+": no account of this address in the Organization's group yet")
			continue
		}
		found++
		team, ok := gitTeamOfRole[o.Role]
		switch {
		case !id.EmailVerified:
			open = append(open, email+gitAddressNotVerified)
		case !ok:
			open = append(open, fmt.Sprintf("%s: the role %q has no rights at the Git server", email, o.Role))
		default:
			people[id.ID] = gitPerson{subject: id.ID, email: email, team: team}
		}
	}
	if found == 0 && (expected > 0 || refused == 0) {
		return nil, open, errors.New("the Organization's group holds nobody of the member list: nobody was removed at the Git server")
	}
	return people, open, nil
}

// closeFollowerMembers takes every person out of the Organization at each
// follower region. A follower that does not answer is named, never an error:
// the writer's work does not wait for it.
func (r *Reconciler) closeFollowerMembers(ctx context.Context, gitOrg string) (open []string) {
	for _, region := range r.GiteaClient.OAuthRegions()[1:] {
		if err := closeMembers(ctx, region.Client, gitOrg); err != nil {
			open = append(open, fmt.Sprintf("region %s: %v", region.Region, err))
		}
	}
	return open
}

func closeMembers(ctx context.Context, c *gitea.Client, gitOrg string) error {
	ctx, cancel := context.WithTimeout(ctx, gitFollowerTimeout)
	defer cancel()
	teams, err := c.ListTeams(ctx, gitOrg)
	if errors.Is(err, gitea.ErrOrgNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	gone := map[string]bool{}
	for _, t := range teams {
		members, err := c.ListTeamMembers(ctx, t.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, m := range members {
			if !m.IsPerson() || gone[m.Username] {
				continue
			}
			gone[m.Username] = true
			if err := c.RemoveOrgMember(ctx, gitOrg, m.Username); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// GitSignInSourceFromEnv reads CATALYST_GITEA_SIGNIN_SOURCE_ID; empty is
// DefaultGitSignInSource.
func GitSignInSourceFromEnv(getenv func(string) string) (int64, error) {
	v := strings.TrimSpace(getenv("CATALYST_GITEA_SIGNIN_SOURCE_ID"))
	if v == "" {
		return DefaultGitSignInSource, nil
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id < 1 {
		return 0, fmt.Errorf("CATALYST_GITEA_SIGNIN_SOURCE_ID %q is not the id of a source", v)
	}
	return id, nil
}

func (r *Reconciler) gitSignInSource() int64 {
	if r.GitSignInSource > 0 {
		return r.GitSignInSource
	}
	return DefaultGitSignInSource
}

var (
	gitNameOther = regexp.MustCompile(`[^a-z0-9]+`)
	gitNameID    = regexp.MustCompile(`[^a-z0-9]`)
)

// gitUsername is the name of a new account: the local part of the address and
// the first eight characters of the identity. The dot and the identity keep it
// apart from every Organization, robot and reserved name (one name space at
// the Git server) and from a person of the same local part elsewhere.
func gitUsername(email, subject string) string {
	local, _, _ := strings.Cut(strings.ToLower(email), "@")
	local = strings.Trim(gitNameOther.ReplaceAllString(local, "-"), "-")
	if len(local) > 31 {
		local = strings.TrimRight(local[:31], "-")
	}
	if local == "" {
		local = "person"
	}
	id := gitNameID.ReplaceAllString(strings.ToLower(subject), "")
	if len(id) > 8 {
		id = id[:8]
	}
	return local + "." + id
}
