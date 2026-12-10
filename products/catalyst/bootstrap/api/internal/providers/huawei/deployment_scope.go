// deployment_scope.go — the one selector of every destructive call of the
// wipe and of the project-wide reclaim of this adapter.
//
// A deployment's resources carry its identity in their names: the module
// infra/providers/huawei names each one with local.name_prefix,
// catalyst-<fqdn, dots as dashes>-<first 8 characters of the deployment id>,
// alone (the bucket) or followed by a dash. A destructive call deletes a
// resource only when its name, read back from the cloud, carries that
// identity. The Sovereign's name alone (catalyst-<fqdn>-) never selects: two
// deployments of one FQDN share it, and a wipe of one tore down the other
// (the claims of 22 November 2026). A resource that carries another
// deployment's identity or none never matches; the bastion (its address and
// any name that holds "bastion") never matches.
//
// The ObjectBucket module (infra/providers/huawei/day2/objectbucket) names its
// bucket with name_prefix while name_prefix is at most objectBucketPlainMax
// characters, and with objectBucketPrefix(name_prefix) beyond, and its IAM user
// catalyst-<first 8 characters of the deployment id>-ob-<hash>: the scope
// selects all three forms.
package huawei

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	// objectBucketPlainMax is the longest name_prefix whose ObjectBucket names
	// start with name_prefix itself: the longest the module accepted before
	// the hashed form, so a bucket made then keeps its name.
	objectBucketPlainMax = 54
	// objectBucketCut is the length name_prefix is cut to in the hashed form,
	// before its dashes are trimmed and the first 8 hex of its sha256 close it.
	objectBucketCut = 36
)

// objectBucketPrefix is the prefix of the ObjectBucket module's bucket names
// for a deployment of name_prefix namePrefix: the module computes the same
// (local.prefix in infra/providers/huawei/day2/objectbucket/main.tf).
func objectBucketPrefix(namePrefix string) string {
	if len(namePrefix) <= objectBucketPlainMax {
		return namePrefix
	}
	sum := sha256.Sum256([]byte(namePrefix))
	return strings.TrimRight(namePrefix[:objectBucketCut], "-") + "-" + hex.EncodeToString(sum[:4])
}

// deploymentScope selects the resources of one deployment. The zero value
// selects nothing: a caller that acts for no deployment (the project-wide
// reclaim) owns no resource.
type deploymentScope struct {
	prefix string // local.name_prefix of the deployment
	// rotated is the name prefix of the NAT addresses the pre-flight
	// allocated outside the state before #8611
	// (catalyst-<first 8 characters of the deployment id>-nat-preflight-<n>);
	// the addresses it chooses since then are named with prefix.
	rotated string
	// bucket is the hashed prefix of the ObjectBucket names, set only when
	// it differs from prefix (a name_prefix longer than objectBucketPlainMax).
	bucket string
	// user is the name prefix of the ObjectBucket IAM users
	// (catalyst-<first 8 characters of the deployment id>-ob-).
	user string
}

// errNoDeploymentIdentity is the refusal of a destructive call that was not
// given the identity of the deployment it acts for.
var errNoDeploymentIdentity = errors.New("the Sovereign FQDN and a deployment id of at least 8 characters are required")

// newDeploymentScope is the selector of the deployment (fqdn, deploymentID).
// It refuses without an FQDN or a deployment id of at least 8 characters,
// because without them it could only select by a name that other
// deployments share.
func newDeploymentScope(fqdn, deploymentID string) (deploymentScope, error) {
	fqdn, dep := strings.TrimSpace(fqdn), strings.TrimSpace(deploymentID)
	if fqdn == "" || len(dep) < 8 {
		return deploymentScope{}, errNoDeploymentIdentity
	}
	s := deploymentScope{prefix: "catalyst-" + strings.ReplaceAll(fqdn, ".", "-") + "-" + dep[:8],
		rotated: "catalyst-" + dep[:8] + "-nat-preflight-", user: "catalyst-" + dep[:8] + "-ob-"}
	if b := objectBucketPrefix(s.prefix); b != s.prefix {
		s.bucket = b
	}
	return s, nil
}

// owns reports whether a resource name carries the deployment's identity.
func (s deploymentScope) owns(name string) bool {
	if s.prefix == "" || strings.Contains(strings.ToLower(name), "bastion") {
		return false
	}
	return name == s.prefix || strings.HasPrefix(name, s.prefix+"-") || strings.HasPrefix(name, s.rotated) ||
		s.ownsObjectBucket(name)
}

// ownsObjectBucket reports whether a bucket or an IAM user name is one the
// ObjectBucket module made for the deployment in the form the plain prefix
// does not select: a bucket of the hashed prefix, or the bucket's IAM user.
func (s deploymentScope) ownsObjectBucket(name string) bool {
	if s.prefix == "" || strings.Contains(strings.ToLower(name), "bastion") {
		return false
	}
	return strings.HasPrefix(name, s.user) ||
		(s.bucket != "" && (name == s.bucket || strings.HasPrefix(name, s.bucket+"-")))
}

// ownsAddress reports whether an EIP carries the deployment's identity in its
// bandwidth name. An address without a name, with another deployment's name,
// or the bastion's, is never the deployment's.
func (s deploymentScope) ownsAddress(e rawPublicIP) bool {
	return !isProtectedBastionEIP(e) && s.owns(e.BandwidthName)
}
