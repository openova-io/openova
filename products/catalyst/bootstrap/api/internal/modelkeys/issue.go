package modelkeys

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// issueAttempts bounds the commits Issue and Revoke try when the registry
// moved between their read and their commit.
const issueAttempts = 3

// ChildPrefix starts the Organization of every child Sovereign's key. It
// starts with a digit and the name it starts is 51 characters long: the
// Organization rule of the CRD (^[a-z][a-z0-9-]{2,31}$) and the slug rule of
// the tenant and marketplace services (^[a-z][a-z0-9-]{2,30}$) can produce
// neither, so no tenant Organization can ever hold a child's name.
const ChildPrefix = "0sovereign-"

// childFQDNRE is a host name: dot-separated DNS labels, at least two.
var childFQDNRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+$`)

// ErrNotTheChilds is a registry under a child's Organization that another
// child, or no child, holds: Issue, Revoke and Check refuse it.
var ErrNotTheChilds = errors.New("the registry is not this child Sovereign's")

// ErrNoRegistry is the error of the dependencies of a control plane that is no
// Sovereign: a registry lies under clusters/<the Sovereign's own FQDN> of the
// fleet repository, so this control plane has none, Issue never gave a key and
// Revoke has none to end. Dependencies that are only not ready, or that cannot
// be reached, are never this error.
var ErrNoRegistry = errors.New("this control plane is no Sovereign and holds no registry of virtual keys")

// ChildFQDN is a child Sovereign's FQDN as its key records it: lower case,
// without surrounding spaces or a trailing dot.
func ChildFQDN(childFQDN string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(childFQDN)), ".")
}

// ValidChildFQDN reports whether ChildFQDN(childFQDN) is a host name of at most 253 characters.
func ValidChildFQDN(childFQDN string) bool {
	fqdn := ChildFQDN(childFQDN)
	return len(fqdn) <= 253 && childFQDNRE.MatchString(fqdn)
}

// ChildOrganization is the Organization a child Sovereign's key and usage are
// held under: ChildPrefix and the first 40 hex digits (160 bits) of the
// SHA-256 of ChildFQDN. Two FQDNs that differ in any character give different
// digits (x-y.omani.works and x.y.omani.works differ), and the registry's
// owner annotation names the FQDN, so a registry that is not this child's is
// refused, never shared.
func ChildOrganization(childFQDN string) string {
	sum := sha256.Sum256([]byte(ChildFQDN(childFQDN)))
	return ChildPrefix + hex.EncodeToString(sum[:])[:40]
}

// IsChildOrganization reports whether org is the form ChildOrganization makes.
func IsChildOrganization(org string) bool { return strings.HasPrefix(org, ChildPrefix) }

// ChildKeyName is the key name of a child Sovereign's key: sovereign- and
// the deployment id, in lower case.
func ChildKeyName(deploymentID string) string {
	return "sovereign-" + strings.ToLower(strings.TrimSpace(deploymentID))
}

// child is the request of a child Sovereign's key, committed as the controller.
func (r *Route) child(childFQDN, deploymentID string) (request, error) {
	q := request{org: ChildOrganization(childFQDN), name: ChildKeyName(deploymentID), owner: ChildFQDN(childFQDN), via: gitwrite.ViaController}
	if !ValidChildFQDN(childFQDN) {
		return q, fmt.Errorf("the child Sovereign %q is not a host name of lower-case letters, digits, inner dashes and dots, at most 253", childFQDN)
	}
	if !ValidName(q.name) {
		return q, fmt.Errorf("the deployment %q gives the key name %q, which is not lower-case letters, digits and inner dashes, 1 to 40", deploymentID, q.name)
	}
	deps, err := r.deps()
	if err != nil {
		return q, fmt.Errorf("no registry of virtual keys can be written: %w", err)
	}
	q.deps, q.scope, q.path = deps, gitwrite.FleetIntent(deps.FQDN), RegistryPath(deps.FQDN, q.org)
	return q, nil
}

// readChild reads the registry of q and refuses one that exists and is not
// the child's: its owner annotation is another FQDN, or none.
func (r *Route) readChild(ctx context.Context, q *request) error {
	if err := r.read(ctx, q); err != nil {
		return fmt.Errorf("read the registry %s: %w", q.path, err)
	}
	if q.sha != gitwrite.AbsentSHA && q.holder != q.owner {
		return fmt.Errorf("%w: %s holds the keys of %q, not of the child Sovereign %s", ErrNotTheChilds, q.path, q.holder, q.owner)
	}
	return nil
}

// Issue makes the virtual key a child Sovereign's model meter sends to this
// Sovereign's model gateway, registers its hash under ChildOrganization and
// ChildKeyName in a registry labelled ChildLabel and annotated with the
// child's FQDN (OwnerAnnotation), and returns the plaintext. The gateway's
// published listener admits the keys of such registries and nothing else
// (model-auth-children). The provisioner calls Issue while it provisions the
// child (provisioner.SetModelKeyIssuer) and hands the plaintext down with the
// child's other credentials; the child stores it in its own OpenBao, where its
// meter reads it.
//
// The plaintext is not written to this Sovereign's OpenBao: no Application of
// this Sovereign uses it, and it lives only in the variables file of the
// deployment, as the registry robot token does. The registry entry is
// committed as the controller, by the committing robot with no person as its
// author; a name that already has an entry gets a new key and a new hash. A
// registry under the child's Organization that another child or no child
// holds is refused (ErrNotTheChilds) and left as it is. When the registry
// moved between its read and its commit, Issue reads it again, at most
// issueAttempts times.
func (r *Route) Issue(ctx context.Context, childFQDN, deploymentID string) (string, error) {
	q, err := r.child(childFQDN, deploymentID)
	if err != nil {
		return "", err
	}
	key, err := r.NewKey()
	if err != nil {
		return "", err
	}
	entry := EntryValue(Entry{KeyHash: Hash(key), Metadata: Metadata{Organization: q.org, Name: q.name, ID: gitwrite.NewChangeID()}})
	for attempt := 1; ; attempt++ {
		if err := r.readChild(ctx, &q); err != nil {
			return "", err
		}
		q.entries[q.name] = entry
		out, err := r.submit(ctx, q, "Add child model key "+q.name)
		if gitwrite.IsConflict(err) && attempt < issueAttempts {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("commit the registry %s: %w", q.path, err)
		}
		r.Log.Info("model key issued for a child Sovereign", "child", q.owner, "organization", q.org, "name", q.name, "changeId", out.ChangeID, "commit", out.Commit, "applied", out.Applied)
		return key, nil
	}
}

// Revoke removes the key of the child Sovereign's deployment from the
// registry, and the registry file with its last entry; the gateway then
// refuses the key. The provisioner calls it when the child's deployment is
// wiped (provisioner.SetModelKeyRevoker). A key that is not registered is
// already revoked: nil, and nothing is committed. Not registered is what the
// registry itself shows: its file was read and lacks the name, or the fleet
// repository was listed and lacks the file (proveAbsent). An answer that shows
// neither is an error. A registry that is not the child's is refused as by
// Issue.
func (r *Route) Revoke(ctx context.Context, childFQDN, deploymentID string) error {
	q, err := r.child(childFQDN, deploymentID)
	if errors.Is(err, ErrNoRegistry) {
		return nil
	}
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		if err := r.readChild(ctx, &q); err != nil {
			return err
		}
		if _, ok := q.entries[q.name]; !ok {
			if q.sha == gitwrite.AbsentSHA {
				return r.proveAbsent(ctx, q)
			}
			return nil
		}
		delete(q.entries, q.name)
		out, err := r.submit(ctx, q, "Remove child model key "+q.name)
		if gitwrite.IsConflict(err) && attempt < issueAttempts {
			continue
		}
		if err != nil {
			return fmt.Errorf("commit the registry %s: %w", q.path, err)
		}
		r.Log.Info("model key revoked for a child Sovereign", "child", q.owner, "organization", q.org, "name", q.name, "changeId", out.ChangeID, "commit", out.Commit, "applied", out.Applied)
		return nil
	}
}

// proveAbsent returns nil when the fleet repository shows that it holds no file
// q.path: the listings of the folders above it, from the root of the
// repository down, name every folder down to the Sovereign's own
// (clusters/<FQDN>, which every Sovereign's repository has) and then not the
// next one. A "not found" for the file alone says less: Gitea gives it also for
// a repository or a branch that is missing or that the robot may not see, and
// any server gives it for a path it does not know.
func (r *Route) proveAbsent(ctx context.Context, q request) error {
	own := "clusters/" + q.deps.FQDN
	dir := ""
	for _, part := range strings.Split(q.path, "/") {
		entries, err := q.deps.Git.List(ctx, q.scope, r.Repo, dir)
		if err != nil {
			return fmt.Errorf("the registry %s was not found, and the folder %q above it cannot be listed: %w", q.path, dir, err)
		}
		if len(entries) == 0 {
			return fmt.Errorf("the registry %s was not found, and neither was the folder %q above it: the repository did not answer for it", q.path, dir)
		}
		next, listed := strings.TrimPrefix(dir+"/"+part, "/"), false
		for _, e := range entries {
			listed = listed || e.Path == next
		}
		if !listed {
			if !strings.HasPrefix(next, own+"/") {
				return fmt.Errorf("the registry %s was not found, and the repository does not hold %s, the folder of this Sovereign", q.path, own)
			}
			return nil
		}
		dir = next
	}
	return fmt.Errorf("the registry %s was not found, and its folder lists it: read it again", q.path)
}

// Check reports whether key is the key registered for the child Sovereign's
// deployment: false for a key that was revoked, replaced or never issued. The
// provisioner checks a key kept from an earlier run with it before it reuses
// the key (provisioner.SetModelKeyChecker).
func (r *Route) Check(ctx context.Context, childFQDN, deploymentID, key string) (bool, error) {
	q, err := r.child(childFQDN, deploymentID)
	if err != nil {
		return false, err
	}
	if err := r.readChild(ctx, &q); err != nil {
		return false, err
	}
	raw, ok := q.entries[q.name]
	if !ok {
		return false, nil
	}
	var e Entry
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return false, fmt.Errorf("the registry %s holds an entry %s that is not a key record: %w", q.path, q.name, err)
	}
	return e.KeyHash == Hash(key), nil
}
