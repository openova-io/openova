package gitea

// Follower regions (decision record 0027 R2, CTL-801).
//
// Each region's Git server has its own database, so a repository the writer
// region creates exists in the writer's database only. The writer's Git
// server pushes every repository to each follower region's Git server with
// Gitea's push mirror and sync on commit. A push mirror needs its target to
// exist (lab test CTL-055), so for each repository the repository is first
// created on every follower, then the push mirror on the writer. EnsureRepo
// does both on every call that finds or creates a repository; the backfill
// Job of bp-gitea does both once for the repositories that existed before a
// follower could be reached (platform/gitea/chart/templates/mirror-backfill-job.yaml);
// and the follower reconcile of the organization-controller (ReconcileFollowers,
// every GITEA_FOLLOWER_RECONCILE_INTERVAL, ten minutes by default) does both for
// every repository the writer holds, so a repository created while a follower
// could not be reached is copied at the next pass.
//
// The writer reaches a follower's Git server through the selector-less stub
// Service gitea-<region> of the region overlay
// (clusters/_template/sovereign-region/multi-region/gitea-follower-stub.yaml),
// over the mesh, and authenticates with the Git server's admin credential:
// one value in every region, because the parent copies gitea/gitea-admin-secret
// to every follower (crossregion.CopiedSecrets). A token minted on the writer
// lives in the writer's database and is refused by a follower.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Follower is the Git server of one follower region as the writer reaches it.
type Follower struct {
	// Region is the follower's region id (SOVEREIGN_REGION_ID there).
	Region string
	// BaseURL is the Git server root without /api/v1, FollowerURL(Region).
	// The writer's Git server pushes to <BaseURL>/<owner>/<repo>.git.
	BaseURL string
	// Username and Password are the admin credential (gitea-admin-secret).
	Username string
	Password string
}

// followerTimeout bounds the work of one call toward one follower.
const followerTimeout = 20 * time.Second

// followerRetry is how long a follower that failed is not tried again by
// EnsureRepo. A lost follower region must not slow every call of the writer.
const followerRetry = time.Minute

// PushMirrorInterval is the interval of each push mirror: Gitea pushes again
// at this interval what a sync on commit did not carry (a follower that was
// unreachable at the commit). Gitea's default.
const PushMirrorInterval = "8h0m0s"

// FollowerURL is the address of a follower region's Git server in the writer
// region: the stub Service gitea-<region> in namespace gitea.
func FollowerURL(region string) string {
	return "http://gitea-" + region + ".gitea.svc.cluster.local:3000"
}

// FollowersFromEnv reads the follower regions of the writer region:
// SOVEREIGN_REPLICA_REGION holds their region ids (commas or spaces between
// them; empty on a Sovereign of one region), GITEA_ADMIN_USERNAME and
// GITEA_ADMIN_PASSWORD the admin credential. It returns none when no follower
// is named, and an error when one is named and the credential is empty: the
// follower copy must never be off without a word.
func FollowersFromEnv(getenv func(string) string) ([]Follower, error) {
	regions := strings.FieldsFunc(getenv("SOVEREIGN_REPLICA_REGION"), func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(regions) == 0 {
		return nil, nil
	}
	user := strings.TrimSpace(getenv("GITEA_ADMIN_USERNAME"))
	pass := getenv("GITEA_ADMIN_PASSWORD")
	if user == "" || pass == "" {
		return nil, fmt.Errorf("gitea: SOVEREIGN_REPLICA_REGION names the follower regions %s, but GITEA_ADMIN_USERNAME or GITEA_ADMIN_PASSWORD is empty (keys admin-username and admin-password of the Secret catalyst-gitea-token, which bp-catalyst-platform copies from gitea/gitea-admin-secret into this namespace), so no repository could be copied to them", strings.Join(regions, " "))
	}
	out := make([]Follower, 0, len(regions))
	for _, region := range regions {
		out = append(out, Follower{Region: region, BaseURL: FollowerURL(region), Username: user, Password: pass})
	}
	return out, nil
}

// followerMemo remembers, for one Client, which copies are in place and when
// a follower that failed may be tried again.
type followerMemo struct {
	mu      sync.Mutex
	done    map[string]bool
	retryAt map[string]time.Time
	now     func() time.Time
}

func newFollowerMemo() *followerMemo {
	return &followerMemo{done: map[string]bool{}, retryAt: map[string]time.Time{}, now: time.Now}
}

// due reports whether key still needs a copy and its follower may be tried.
// A nil memo (a Client not made by New) remembers nothing.
func (m *followerMemo) due(region, key string) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.done[key] && !m.now().Before(m.retryAt[region])
}

func (m *followerMemo) record(region, key string, err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.retryAt[region] = m.now().Add(followerRetry)
		return
	}
	m.done[key] = true
}

// forget drops the memory of a copy, so that a repository made again under the
// same name is copied again.
func (m *followerMemo) forget(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.done, key)
}

// follower returns the client of one follower's Git server: Basic auth with
// the admin credential, the HTTP client of c.
func (c *Client) follower(f Follower) *Client {
	fc := NewWithHTTP(f.BaseURL, "", c.HTTP)
	fc.Username, fc.Password = f.Username, f.Password
	fc.UserAgent = c.UserAgent
	return fc
}

// notMirrored are the repositories no push mirror carries: the bootstrap kit
// seeds openova/openova in each region itself and the cutover commits there
// (upstream-flip, ownership-pivot), so a push mirror would overwrite each region's
// own commits. The same list as mirror.skipRepos of bp-gitea.
var notMirrored = map[string]bool{"openova/openova": true}

// copyToFollowers makes owner/repo exist on every follower and the push
// mirror toward it on this (the writer's) Git server. A follower that fails
// is logged and tried again by a later call, not before followerRetry has
// passed, and by the next pass of the follower reconcile: the writer's own
// work never waits for a follower, so a lost follower region does not stop
// the writer.
func (c *Client) copyToFollowers(ctx context.Context, owner, repo string, private bool) {
	if notMirrored[owner+"/"+repo] {
		return
	}
	for _, f := range c.Followers {
		key := f.Region + "/" + owner + "/" + repo
		if !c.memo.due(f.Region, key) {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, followerTimeout)
		_, err := c.mirrorTo(fctx, f, owner, repo, private, true)
		cancel()
		if errors.Is(err, ErrFollowerAhead) {
			// The repository and its push mirror are in place and the follower
			// answers: no back-off of the region, which would delay every other
			// repository. The follower reconcile names the fault at each pass.
			c.memo.record(f.Region, key, nil)
			slog.Warn("gitea: a repository is not pushed to a follower region that holds commits the writer lacks",
				"region", f.Region, "repository", owner+"/"+repo, "err", err)
			continue
		}
		if errors.Is(err, errHeldByAnother) {
			// Not this region's fault, so no back-off of it; not recorded as
			// done either: a later EnsureRepo asks for the push again.
			slog.Warn("gitea: the push of a repository to a follower region was not confirmed, because the push to another follower region is held",
				"region", f.Region, "repository", owner+"/"+repo, "err", err)
			continue
		}
		c.memo.record(f.Region, key, err)
		if err != nil {
			slog.Warn("gitea: the repository is not copied to a follower region yet; a later EnsureRepo and the next pass of the follower reconcile of the organization-controller try again",
				"region", f.Region, "repository", owner+"/"+repo, "err", err)
		}
	}
}

// mirrorTo creates the organisation and the repository on the follower when
// they are missing (an empty repository: the push fills it), then ensures the
// push mirror on the writer and starts a push: always when push is true, else
// only when it made something, the follower's repository is empty, or the last
// push was refused because the follower is ahead. It reports whether it made
// something.
func (c *Client) mirrorTo(ctx context.Context, f Follower, owner, repo string, private, push bool) (bool, error) {
	fc := c.follower(f)
	made := false
	if _, err := fc.GetOrg(ctx, owner); errors.Is(err, ErrOrgNotFound) {
		o, werr := c.GetOrg(ctx, owner)
		if werr != nil {
			return made, fmt.Errorf("read the writer's organisation %s: %w", owner, werr)
		}
		visibility := "private"
		if o.Visibility != "" {
			visibility = o.Visibility
		}
		if _, err := fc.EnsureOrg(ctx, owner, "", "", visibility); err != nil {
			return made, fmt.Errorf("create the organisation %s: %w", owner, err)
		}
		made = true
	} else if err != nil {
		return made, fmt.Errorf("read the organisation %s: %w", owner, err)
	}
	if fr, err := fc.GetRepo(ctx, owner, repo); errors.Is(err, ErrRepoNotFound) {
		if _, err := fc.CreateRepo(ctx, owner, repo, "", private, false, "main"); err != nil && !errors.Is(err, errAlreadyExists) {
			return made, fmt.Errorf("create the repository: %w", err)
		}
		made = true
	} else if err != nil {
		return made, fmt.Errorf("read the repository: %w", err)
	} else if fr.Empty {
		push = true
	}
	mirrorMade, err := c.ensurePushMirror(ctx, f, owner, repo, push || made)
	return made || mirrorMade, err
}

// pushMirror is a push mirror as GET /repos/{owner}/{repo}/push_mirrors answers it.
type pushMirror struct {
	RemoteAddress string `json:"remote_address"`
	LastError     string `json:"last_error"`
}

// followerAheadPhrase is how the hook pre-push of the writer's Git server
// (platform/gitea/chart/templates/mirror-hooks.yaml, CTL-615) begins the reason
// of a push it refused because the follower holds a commit the writer lacks.
// Git's own words reach the controllers as the last error of the push mirror.
const followerAheadPhrase = "the follower region is ahead of the writer"

// ErrFollowerAhead: the last push to a follower region was refused because the
// follower holds commits the writer lacks. The follower stays as it is until
// those commits are on the writer or are removed on the follower; which of the
// two is the sovereign-admin's to decide (decision record 0059).
var ErrFollowerAhead = errors.New("gitea: " + followerAheadPhrase)

// errHeldByAnother: the push asked for did not end well, and the push mirror
// that is held belongs to another follower region of the same repository.
var errHeldByAnother = errors.New("gitea: the push mirror of this repository toward another follower region is held")

// aheadError returns ErrFollowerAhead with the ref and the commit the hook
// named, or nil when the last push did not end that way. Nothing else is
// concluded from the last error: it is not a health signal (decision record
// 0027).
func (m pushMirror) aheadError() error {
	_, detail, ok := strings.Cut(m.LastError, followerAheadPhrase)
	if !ok {
		return nil
	}
	detail, _, _ = strings.Cut(detail, "\n")
	return fmt.Errorf("%w%s", ErrFollowerAhead, detail)
}

// pushMirrorCreate is the body of POST /repos/{owner}/{repo}/push_mirrors.
type pushMirrorCreate struct {
	RemoteAddress  string `json:"remote_address"`
	RemoteUsername string `json:"remote_username"`
	RemotePassword string `json:"remote_password"`
	Interval       string `json:"interval"`
	SyncOnCommit   bool   `json:"sync_on_commit"`
}

// ensurePushMirror creates the push mirror of owner/repo toward f when none
// has its address, then asks for a push of every mirror of the repository
// (the first push, or one the follower missed) when push is true, the mirror
// is new, or the last push to f was refused because f is ahead of the writer:
// a push that finds the commits on the writer by then goes through, so the
// mirror resumes by itself. It reports whether it created the mirror. The
// error is ErrFollowerAhead when the push asked for was refused again.
func (c *Client) ensurePushMirror(ctx context.Context, f Follower, owner, repo string, push bool) (bool, error) {
	base := fmt.Sprintf("/repos/%s/%s/push_mirrors", url.PathEscape(owner), url.PathEscape(repo))
	want := strings.TrimRight(f.BaseURL, "/") + "/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + ".git"
	var list []pushMirror
	if _, _, err := c.do(ctx, http.MethodGet, base, nil, &list); err != nil {
		return false, fmt.Errorf("list the push mirrors: %w", err)
	}
	found := false
	for _, m := range list {
		if m.RemoteAddress == want {
			found = true
			push = push || m.aheadError() != nil
			break
		}
	}
	if !found {
		body := pushMirrorCreate{RemoteAddress: want, RemoteUsername: f.Username, RemotePassword: f.Password, Interval: PushMirrorInterval, SyncOnCommit: true}
		if _, _, err := c.do(ctx, http.MethodPost, base, body, nil); err != nil {
			return false, fmt.Errorf("create the push mirror to %s: %w", want, err)
		}
	}
	if !push && found {
		return false, nil
	}
	if _, _, err := c.do(ctx, http.MethodPost, base+"-sync", nil, nil); err != nil {
		return !found, c.pushFault(ctx, base, want, err)
	}
	return !found, nil
}

// pushFault says why the push asked for ended with err. The Git server pushes
// before it answers and answers 500 when one mirror of the repository fails,
// whichever it is, so the status alone would read as a lost follower region;
// the last errors of the mirrors name the one that is held. Any fault that is
// not a held push stays err.
func (c *Client) pushFault(ctx context.Context, base, want string, err error) error {
	err = fmt.Errorf("start the push: %w", err)
	var he *HTTPError
	if !errors.As(err, &he) {
		return err
	}
	var list []pushMirror
	if _, _, lerr := c.do(ctx, http.MethodGet, base, nil, &list); lerr != nil {
		return err
	}
	var another error
	for _, m := range list {
		switch ahead := m.aheadError(); {
		case m.RemoteAddress == want && ahead != nil:
			return ahead
		case m.RemoteAddress == want && m.LastError != "":
			return err // this follower's own push failed for another reason
		case ahead != nil:
			another = errHeldByAnother
		}
	}
	if another != nil {
		return another
	}
	return err
}

// DefaultFollowerReconcileInterval is the interval of the follower reconcile
// when GITEA_FOLLOWER_RECONCILE_INTERVAL is empty: the safety net, like the
// safety interval of the Git sources, not the way a copy normally happens.
const DefaultFollowerReconcileInterval = 10 * time.Minute

// FollowerReconcileIntervalFromEnv reads GITEA_FOLLOWER_RECONCILE_INTERVAL, a
// Go duration (the chart sets it); DefaultFollowerReconcileInterval when it is
// empty, an error when it is not a positive duration.
func FollowerReconcileIntervalFromEnv(getenv func(string) string) (time.Duration, error) {
	v := strings.TrimSpace(getenv("GITEA_FOLLOWER_RECONCILE_INTERVAL"))
	if v == "" {
		return DefaultFollowerReconcileInterval, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("gitea: GITEA_FOLLOWER_RECONCILE_INTERVAL %q is not a positive duration", v)
	}
	return d, nil
}

// searchedRepo is one repository of GET /repos/search.
type searchedRepo struct {
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// writerRepos lists every repository of this (the writer's) Git server.
func (c *Client) writerRepos(ctx context.Context) ([]searchedRepo, error) {
	const pageSize = 50
	var out []searchedRepo
	for page := 1; ; page++ {
		var batch struct {
			Data []searchedRepo `json:"data"`
		}
		if _, _, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/search?limit=%d&page=%d", pageSize, page), nil, &batch); err != nil {
			return nil, fmt.Errorf("gitea: list the repositories of the writer: %w", err)
		}
		out = append(out, batch.Data...)
		if len(batch.Data) < pageSize {
			return out, nil
		}
	}
}

// ReconcileFollowers is one pass of the follower reconcile, the safety net of
// the copy: it lists every repository of this (the writer's) Git server and,
// for each one an organisation owns (never openova/openova), makes it exist on
// every follower with its push mirror, and starts a push where it made
// something, the follower's copy is empty, or the last push was refused
// because the follower is ahead of the writer. Unlike EnsureRepo it does not
// trust a copy it remembers and does not wait out the back-off of a follower
// that failed before. A follower that cannot be reached (followerLost) is
// skipped for the rest of the pass; a repository a follower refuses is logged
// and the pass goes on with the next repository. It returns an error when the
// writer cannot be read; whatever failed is tried again at the next pass.
func (c *Client) ReconcileFollowers(ctx context.Context) error {
	if len(c.Followers) == 0 {
		return nil
	}
	repos, err := c.writerRepos(ctx)
	if err != nil {
		return err
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].FullName < repos[j].FullName })
	isOrg := map[string]bool{}
	lost := map[string]error{}
	made, inPlace, refused := 0, 0, 0
	for _, r := range repos {
		owner := r.Owner.Login
		if notMirrored[r.FullName] || owner == "" || r.Name == "" {
			continue
		}
		org, seen := isOrg[owner]
		if !seen {
			if _, err := c.GetOrg(ctx, owner); err == nil {
				org = true
			} else if !errors.Is(err, ErrOrgNotFound) {
				return fmt.Errorf("gitea: read the owner %s: %w", owner, err)
			}
			isOrg[owner] = org
		}
		if !org {
			continue // owned by a user: not mirrored, as in the backfill
		}
		for _, f := range c.Followers {
			if lost[f.Region] != nil {
				continue
			}
			fctx, cancel := context.WithTimeout(ctx, followerTimeout)
			did, err := c.mirrorTo(fctx, f, owner, r.Name, r.Private, false)
			cancel()
			switch {
			case err != nil && followerLost(err):
				c.memo.record(f.Region, f.Region+"/"+r.FullName, err)
				lost[f.Region] = fmt.Errorf("%s: %w", r.FullName, err)
			case err != nil:
				refused++
				slog.Warn("gitea: the follower reconcile could not copy one repository to a follower region; the pass goes on with the next, the next pass tries it again",
					"region", f.Region, "repository", r.FullName, "err", err)
			default:
				c.memo.record(f.Region, f.Region+"/"+r.FullName, nil)
				if did {
					made++
				} else {
					inPlace++
				}
			}
		}
	}
	for region, err := range lost {
		slog.Warn("gitea: the follower reconcile could not reach a follower region; the next pass tries again", "region", region, "err", err)
	}
	slog.Info("gitea: follower reconcile pass", "repositories", len(repos), "copiesMade", made, "copiesInPlace", inPlace, "copiesRefused", refused, "followersLost", len(lost))
	return nil
}

// followerLost reports whether err means the follower cannot be worked with
// for the rest of a pass: no answer at all (a transport error or a time-out),
// a server error (5xx), or the admin credential refused (401, 403). Any other
// answer (a 4xx, or a typed one such as an organisation that cannot be made
// because a user holds its name) concerns one repository only.
func followerLost(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status >= http.StatusInternalServerError || he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden
	}
	var ue *url.Error
	return errors.As(err, &ue) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// RunFollowerReconcile runs ReconcileFollowers at once and then every interval
// until ctx ends. Without followers it returns at once.
func (c *Client) RunFollowerReconcile(ctx context.Context, interval time.Duration) {
	if len(c.Followers) == 0 {
		return
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if err := c.ReconcileFollowers(ctx); err != nil && ctx.Err() == nil {
			slog.Error("gitea: a pass of the follower reconcile failed; the next pass is one interval later", "interval", interval.String(), "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// systemHookOnFollowers keeps the system webhook on every follower: the
// webhook is a row of a region's own database, and each region's Git server
// posts to the Flux Receiver of its own cluster (the same path, because the
// parent copies the Receiver's token to every follower). It returns one
// error per follower that failed, so the caller retries.
func (c *Client) systemHookOnFollowers(ctx context.Context, hookURL, secret string) error {
	var errs []error
	for _, f := range c.Followers {
		fctx, cancel := context.WithTimeout(ctx, followerTimeout)
		_, err := c.follower(f).ensureSystemHook(fctx, hookURL, secret)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("gitea: the system webhook on follower region %s: %w", f.Region, err))
		}
	}
	return errors.Join(errs...)
}

// NewWithFollowers returns New(baseURL, token) with the follower regions of
// FollowersFromEnv(getenv), or its error.
func NewWithFollowers(baseURL, token string, getenv func(string) string) (*Client, error) {
	followers, err := FollowersFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	c := New(baseURL, token)
	c.Followers = followers
	return c, nil
}

// exit ends the process; a test replaces it.
var exit = os.Exit

// MustNewWithFollowers is NewWithFollowers for the start of a program: the
// client every creator of repositories in the writer region uses. On the error
// (a follower named, the admin credential empty) it logs at error level and
// exits with status 2, the way a program of the controllers treats a required
// value that is missing: the Pod restarts until the copied Secret is there
// and is never Ready without it, instead of running its whole life without the
// follower copy.
func MustNewWithFollowers(baseURL, token string, getenv func(string) string) *Client {
	c, err := NewWithFollowers(baseURL, token, getenv)
	if err != nil {
		slog.Error("gitea: the follower copy cannot start; exiting so that the Pod restarts until the credential is there", "err", err)
		exit(2)
		return nil
	}
	return c
}
