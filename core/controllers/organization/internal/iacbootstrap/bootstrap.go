// Package iacbootstrap gives every Organization its Gitea Org and its
// robot user, the committer of the Organization's intent, and gives the
// Sovereign its fleet robot.
//
// Bootstrap is a three-step idempotent sequence that the
// organization-controller runs on every Organization CR's reconcile:
//
//  1. Ensure Gitea Org `<slug>` exists (idempotent — 422 means already
//     present).
//  2. Ensure a robot user `<slug>-iac-bot` exists with write access to
//     `<slug>/catalyst-tenant`. It is the committer of the scope
//     org-intent of the commit library (core/controllers/pkg/gitwrite,
//     contract C4).
//  3. Mint the robot's access token and persist it to the TokenStore
//     under the robot's name, unless the store already holds one.
//     Gitea mints the token of a user only for a caller signed in by
//     Basic auth (the route /users/{username}/tokens refuses a token:
//     a token cannot mint a token), so the robot mints its own token,
//     signed in with the password this step gave it: a robot that
//     needs a token is created anew, because Gitea never returns the
//     password of an existing user.
//
// EnsureFleetRobot does steps 2 and 3 once per Sovereign for the robot
// `catalyst-fleet-bot`, the committer of the scopes fleet-intent and
// catalog, with write access to the fleet repository.
//
// Both also give Continuum's robot (gitwrite.ContinuumRobot) write access to
// the repository they name: together these are the repositories Continuum
// writes, and the robot has no other right. The user and its token are not
// made here but by the hook of the platform chart that runs before this
// controller starts (catalyst-gitea-token-secret.yaml): Continuum reads the
// token from a Secret, and the token of a user that is made again is lost.
// The grant comes before the steps that need the token store, so Continuum
// does not wait for that store. For the repositories that are there when the
// hook runs, the hook gives the access itself: Bootstrap is the last step of
// an Organization's reconcile, and an Organization that is held or fails
// before it must not lose its failover.
//
// No repository is created here. The per-Organization `iac` repository
// of ADR-0009, its seeded tree, its pre-check workflow and its branch
// protection are retired by ADR-0021 (work package CTL-250): intent is
// a direct commit to `<slug>/catalyst-tenant`. An `iac` repository that
// an earlier version created is left in place, also when its
// Organization is deleted; nothing reads it.
//
// Teardown runs on Organization tombstone and removes what Bootstrap
// made for the robot, in this order:
//
//   - DeleteAdminUser <slug>-iac-bot (purge=true), which removes the
//     robot's tokens with it
//   - the TokenStore path
//
// (Gitea Org deletion is NOT performed here — Orgs may have legacy
// repos under them and the operator's choice of "purge or keep" is
// out-of-scope for the controller-driven path.)
package iacbootstrap

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// RobotUserSuffix is the suffix appended to the Org slug to derive the
// robot user's login name. Locked by ADR-0009 §Robot-account-scope.
const RobotUserSuffix = "-iac-bot"

// TenantRepoName is the repository of an Organization's intent,
// `<slug>/catalyst-tenant`, on which its robot has write access.
const TenantRepoName = "catalyst-tenant"

// FleetRobot is the robot of the fleet repository's intent and of the
// catalogue (gitwrite scopes fleet-intent and catalog).
const FleetRobot = "catalyst-fleet-bot"

// TokenName is the static name used for the robot's access token.
const TokenName = "iac-bot-token"

// TokenScopes is the access-token permission scope set for the robot
// user. ADR-0009 §Robot-account-scope mandates `write:repository` so
// the bot can author commits but cannot escalate to repo:admin or
// org:admin. The Gitea v1.22 OAuth scope vocabulary uses dotted
// names rather than colons, so the canonical string is "write:repository".
var TokenScopes = []string{"write:repository"}

// GiteaClient is the narrow seam the bootstrap path uses. Production
// wires Gitea (the site administrator's `*gitea.Client`); tests inject
// a stub. Every method must return a typed `gitea.Err*` sentinel on the
// find-or-create idempotency paths so the Bootstrap orchestrator can
// absorb already-exists races.
//
// The interface is deliberately minimal — only the methods the
// bootstrap pipeline directly calls. It has no repository or file
// method: this package creates no repository and writes no file. It has
// no token method either: Gitea refuses the administrator's token on
// the token routes of a user, so a token is minted through AsUser.
type GiteaClient interface {
	EnsureOrg(ctx context.Context, slug, fullName, description, visibility string) (gitea.Org, error)

	CreateAdminUser(ctx context.Context, username, email, password string) (gitea.AdminUser, error)
	DeleteAdminUser(ctx context.Context, username string) error
	AddCollaborator(ctx context.Context, org, repo, user, permission string) error

	// AsUser returns a client of the same Gitea that signs in as
	// username with password by Basic auth.
	AsUser(username, password string) TokenMinter
}

// TokenMinter mints an access token of the user it signs in as.
type TokenMinter interface {
	CreateUserAccessToken(ctx context.Context, username, tokenName string, scopes []string) (gitea.AccessToken, error)
}

// Gitea is the GiteaClient of production: the client of the site
// administrator's token, which creates and deletes the robot users and
// gives them write access.
type Gitea struct{ *gitea.Client }

// AsUser returns a client of the same Gitea, through the same HTTP
// client, that signs in as username with password: a gitea.Client
// without a token sends Basic auth.
func (g Gitea) AsUser(username, password string) TokenMinter {
	c := gitea.NewWithHTTP(g.BaseURL, "", g.HTTP)
	c.Username, c.Password = username, password
	return c
}

// TokenStore is the narrow seam to the credential backend that persists
// a robot's token plaintext, keyed by the robot's login name. Production
// wires OpenBaoStore (OpenBao, read back by catalyst-api at run time);
// tests inject an in-memory map. The plaintext is held in memory only
// long enough to hand off to the store.
//
// HasToken returns true when the store already holds a token for the
// robot — the orchestrator then skips the mint-and-store step (a prior
// reconcile minted it; minting again would revoke the token catalyst-api
// uses).
type TokenStore interface {
	HasToken(ctx context.Context, robot string) (bool, error)
	PutToken(ctx context.Context, robot, plaintext string) error
	DeleteToken(ctx context.Context, robot string) error
}

// Input is the per-Org bootstrap argument bundle.
type Input struct {
	// Slug is the Organization's canonical lowercase identifier
	// (e.g. "acme"). Used as the Gitea Org name + the robot user
	// prefix.
	Slug string

	// DisplayName is the human-readable Org name (e.g. "ACME Corp")
	// stamped on the Gitea Org's full_name field.
	DisplayName string

	// SovereignFQDN is the Sovereign's primary FQDN (e.g.
	// "t01.omani.works"). Used to construct the robot user's email
	// address and the Gitea Org's description.
	SovereignFQDN string
}

// Result is the per-Org bootstrap output.
type Result struct {
	// RobotUsername is the per-Org robot user's login name —
	// `<slug>-iac-bot`. Surfaced on the status field so the operator
	// console can grep audit logs by author.
	RobotUsername string

	// AlreadyBootstrapped is true when every step was a no-op (the
	// Org + robot + OpenBao token were all already in place). Lets
	// callers emit a "BootstrapNoop" reason on the Ready condition
	// rather than "BootstrapDone".
	AlreadyBootstrapped bool
}

// Bootstrap runs the three idempotent steps described in the package
// doc. Returns Result with the robot's login name on success.
//
// Idempotency: every step is a find-or-create. The token-mint path is
// the only step that mutates state on the second-and-onward run — and
// only because Gitea doesn't expose a "GetToken-with-plaintext"
// operation; the store-side `HasToken` check short-circuits that path
// (and the re-creation of the robot it needs) when a token is already
// cached. The Result's AlreadyBootstrapped field reflects whether the
// call minted a token (false) or was a pure verify (true).
//
// Failure semantics: Bootstrap surfaces the FIRST step's error. The
// caller is responsible for emitting a controller-runtime requeue —
// every step is safe to retry because subsequent runs idempotently
// resume from the first failed step.
func Bootstrap(ctx context.Context, c GiteaClient, store TokenStore, in Input) (Result, error) {
	if err := validateInput(in); err != nil {
		return Result{}, err
	}

	// Step 1: Gitea Org.
	if _, err := c.EnsureOrg(ctx, in.Slug, in.DisplayName,
		fmt.Sprintf("Catalyst Organization %s on Sovereign %s — managed by organization-controller", in.Slug, in.SovereignFQDN),
		"private"); err != nil {
		return Result{}, fmt.Errorf("iacbootstrap: ensure org %q: %w", in.Slug, err)
	}

	if err := grantContinuum(ctx, c, in.Slug, TenantRepoName); err != nil {
		return Result{}, err
	}

	// Steps 2 and 3: the robot, its write access and its token.
	robotUser := in.Slug + RobotUserSuffix
	wrote, err := ensureRobot(ctx, c, store, robotUser, in.SovereignFQDN, in.Slug, TenantRepoName)
	if err != nil {
		return Result{}, err
	}
	return Result{
		RobotUsername:       robotUser,
		AlreadyBootstrapped: !wrote,
	}, nil
}

// EnsureFleetRobot ensures the robot FleetRobot, its write access to the
// fleet repository owner/repo and its token in the store. Idempotent, as
// Bootstrap is.
func EnsureFleetRobot(ctx context.Context, c GiteaClient, store TokenStore, sovereignFQDN, owner, repo string) error {
	if sovereignFQDN == "" || owner == "" || repo == "" {
		return errors.New("iacbootstrap: EnsureFleetRobot needs the Sovereign FQDN and the fleet repository")
	}
	if err := grantContinuum(ctx, c, owner, repo); err != nil {
		return err
	}
	_, err := ensureRobot(ctx, c, store, FleetRobot, sovereignFQDN, owner, repo)
	return err
}

// grantContinuum gives Continuum's robot write access to owner/repo.
func grantContinuum(ctx context.Context, c GiteaClient, owner, repo string) error {
	if err := c.AddCollaborator(ctx, owner, repo, gitwrite.ContinuumRobot, "write"); err != nil {
		return fmt.Errorf("iacbootstrap: give %s write access to %s/%s: %w", gitwrite.ContinuumRobot, owner, repo, err)
	}
	return nil
}

// ensureRobot creates the robot user, gives it write access to
// owner/repo, and mints and stores its token unless the store holds one.
// It reports whether it wrote a token.
//
// The robot mints its own token, signed in by Basic auth with the
// password given here (see the package doc). Gitea never returns the
// password of an existing user, so a robot that needs a token is first
// deleted, with any token of it whose plaintext the store lacks, and
// created again.
func ensureRobot(ctx context.Context, c GiteaClient, store TokenStore, robotUser, sovereignFQDN, owner, repo string) (bool, error) {
	// A token is minted only when the store holds none: a second mint
	// would leave catalyst-api with a token of a deleted user.
	hasToken, err := store.HasToken(ctx, robotUser)
	if err != nil {
		return false, fmt.Errorf("iacbootstrap: check token store: %w", err)
	}
	password, err := randomRobotPassword()
	if err != nil {
		return false, fmt.Errorf("iacbootstrap: password of robot user %s: %w", robotUser, err)
	}
	if !hasToken {
		if err := c.DeleteAdminUser(ctx, robotUser); err != nil {
			return false, fmt.Errorf("iacbootstrap: delete robot user %s to create it with a known password: %w", robotUser, err)
		}
	}
	robotEmail := fmt.Sprintf("%s@gitea.%s", robotUser, sovereignFQDN)
	if _, err := c.CreateAdminUser(ctx, robotUser, robotEmail, password); err != nil {
		return false, fmt.Errorf("iacbootstrap: create robot user %s: %w", robotUser, err)
	}
	if err := c.AddCollaborator(ctx, owner, repo, robotUser, "write"); err != nil {
		return false, fmt.Errorf("iacbootstrap: give %s write access to %s/%s: %w", robotUser, owner, repo, err)
	}
	if hasToken {
		return false, nil
	}
	tok, err := c.AsUser(robotUser, password).CreateUserAccessToken(ctx, robotUser, TokenName, TokenScopes)
	if err != nil {
		return false, fmt.Errorf("iacbootstrap: mint token for %s, signed in as %s: %w", robotUser, robotUser, err)
	}
	if err := store.PutToken(ctx, robotUser, tok.Sha1); err != nil {
		return false, fmt.Errorf("iacbootstrap: persist token to store: %w", err)
	}
	return true, nil
}

// Teardown reverses Bootstrap for the robot: the user, whose deletion
// removes its tokens (Gitea refuses the administrator's token on the
// token routes of a user), then the OpenBao path. It deletes no
// repository (see the package doc).
//
// Idempotent: missing artifacts are absorbed as no-ops. Returns the
// FIRST error encountered; the caller should requeue on non-nil since
// the remaining steps are safe to re-attempt.
func Teardown(ctx context.Context, c GiteaClient, store TokenStore, slug string) error {
	if slug == "" {
		return errors.New("iacbootstrap.Teardown: slug must be non-empty")
	}
	robotUser := slug + RobotUserSuffix

	if err := c.DeleteAdminUser(ctx, robotUser); err != nil {
		return fmt.Errorf("iacbootstrap.Teardown: delete user: %w", err)
	}
	if err := store.DeleteToken(ctx, robotUser); err != nil {
		return fmt.Errorf("iacbootstrap.Teardown: delete store path: %w", err)
	}
	return nil
}

// randomRobotPassword returns a 32-character base64url string. The
// robot signs in with it once, to mint its token; it is kept nowhere,
// and the robot commits with the token only (ADR-0009
// §Robot-account-scope). A failed read of crypto/rand is an error, never
// a fixed password.
func randomRobotPassword() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(buf), nil
}

// validateInput rejects obviously-bad input shapes before any API call.
func validateInput(in Input) error {
	if in.Slug == "" {
		return errors.New("iacbootstrap: Input.Slug is required")
	}
	if in.DisplayName == "" {
		return errors.New("iacbootstrap: Input.DisplayName is required")
	}
	if in.SovereignFQDN == "" {
		return errors.New("iacbootstrap: Input.SovereignFQDN is required")
	}
	// Defensive: reject obviously-invalid slugs (the CRD already
	// enforces RFC-1123-ish but a manual `kubectl apply` could bypass
	// schema validation).
	if !validSlug(in.Slug) {
		return fmt.Errorf("iacbootstrap: invalid slug %q (must match ^[a-z0-9][a-z0-9-]{1,40}[a-z0-9]$)", in.Slug)
	}
	return nil
}

// validSlug enforces the same RFC-1123 lowercase-with-hyphens rule as
// tools/bootstrap-org-iac-repo.sh.
func validSlug(s string) bool {
	if len(s) < 3 || len(s) > 42 {
		return false
	}
	if s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return false
		}
	}
	// No double hyphens, no leading digit-only allowed but RFC-1123
	// permits it; keep parity with the bash version.
	return !strings.Contains(s, "--")
}
