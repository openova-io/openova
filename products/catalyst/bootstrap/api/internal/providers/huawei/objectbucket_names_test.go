package huawei

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

// The names of the ObjectBucket module (infra/providers/huawei/day2/objectbucket)
// for every FQDN length from 1 to 63. A renamed bucket is a new, empty bucket
// and the old one is deleted with its objects, so every name the module made
// before the hashed form must stay as it was: mainModuleBucket is the module's
// expression of that time, copied here as the reference, with the module's
// refusal of a name that did not start with name_prefix.

const (
	obnDep    = "0123abcd45678901"
	obnRegion = "region-a"
	obnBucket = "shop-media"
)

func obnHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// mainModuleBucket is the module's bucket name before the hashed form, and
// whether the module accepted it (its precondition startswith(bucket,
// "${name_prefix}-")).
func mainModuleBucket(namePrefix, region, bucket string) (string, bool) {
	readable := namePrefix + "-" + region + "-" + bucket
	name := strings.TrimRight(readable[:min(len(readable), 54)], "-") + "-" + obnHash(region + "/" + bucket)[:8]
	return name, strings.HasPrefix(name, namePrefix+"-")
}

// headModuleBucket is the module's bucket name now: local.prefix in place of
// name_prefix, the rest as before.
func headModuleBucket(namePrefix, region, bucket string) string {
	readable := objectBucketPrefix(namePrefix) + "-" + region + "-" + bucket
	return strings.TrimRight(readable[:min(len(readable), 54)], "-") + "-" + obnHash(region + "/" + bucket)[:8]
}

// obnFQDN is an FQDN of n characters, a dot every ninth character, so that
// for some lengths the cut of the hashed form ends on a dash.
func obnFQDN(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = letters[i%len(letters)]
		if i%9 == 8 && i < n-1 {
			b[i] = '.'
		}
	}
	return string(b)
}

func obnNamePrefix(fqdn, dep string) string {
	return "catalyst-" + strings.ReplaceAll(fqdn, ".", "-") + "-" + dep[:8]
}

var obnCloudName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// TestObjectBucketNames_EqualMainWhereMainAccepted: for every FQDN length the
// name is main's wherever main accepted the FQDN, and the hashed form, written
// out here, only where main refused it; the cloud accepts every name; the
// deployment's wipe selects the bucket and its IAM user, another deployment's
// never.
func TestObjectBucketNames_EqualMainWhereMainAccepted(t *testing.T) {
	user := "catalyst-" + obnDep[:8] + "-ob-" + obnHash(obnRegion + "/" + obnBucket)[:11]
	var accepted, refused []int
	for n := 1; n <= 63; n++ {
		fqdn := obnFQDN(n)
		np := obnNamePrefix(fqdn, obnDep)
		was, ok := mainModuleBucket(np, obnRegion, obnBucket)
		got := headModuleBucket(np, obnRegion, obnBucket)
		if ok {
			accepted = append(accepted, n)
			if got != was {
				t.Errorf("FQDN of %d characters: the bucket main named %q is now %q: it would be replaced", n, was, got)
			}
		} else {
			refused = append(refused, n)
			hashed := strings.TrimRight(np[:36], "-") + "-" + obnHash(np)[:8] + "-"
			if !strings.HasPrefix(got, hashed) {
				t.Errorf("FQDN of %d characters, refused by main: the bucket %q does not start with the hashed prefix %q", n, got, hashed)
			}
		}
		if len(got) > 63 || !obnCloudName.MatchString(got) {
			t.Errorf("FQDN of %d characters: the cloud refuses the bucket name %q", n, got)
		}
		scope, err := newDeploymentScope(fqdn, obnDep)
		if err != nil {
			t.Fatal(err)
		}
		if !scope.owns(got) || !scope.owns(user) {
			t.Errorf("FQDN of %d characters: the wipe does not select the bucket %q or its user %q", n, got, user)
		}
		other, err := newDeploymentScope(fqdn, "fedcba9876543210")
		if err != nil {
			t.Fatal(err)
		}
		if other.owns(got) || other.owns(user) {
			t.Errorf("FQDN of %d characters: another deployment's wipe selects the bucket %q or its user %q", n, got, user)
		}
	}
	if len(accepted) != 36 || accepted[35] != 36 || len(refused) != 27 || refused[0] != 37 {
		t.Errorf("main accepted FQDNs of %v characters and refused %v: want 1 to 36 and 37 to 63", accepted, refused)
	}
}

// TestObjectBucketNames_ModuleLiterals: the names the module's tests assert
// (tests/objectbucket.tftest.hcl, runs fqdn_36_keeps_its_name and
// fqdn_37_hashed) at the last FQDN length main accepted and the first it
// refused.
func TestObjectBucketNames_ModuleLiterals(t *testing.T) {
	for _, c := range []struct{ fqdn, prefix, bucket string }{
		{"acme-sovereign-regionals.omani.works", "catalyst-acme-sovereign-regionals-omani-works-0123abcd",
			"catalyst-acme-sovereign-regionals-omani-works-0123abcd-54ac6b0b"},
		{"acme-sovereign-region-one.omani.works", "catalyst-acme-sovereign-region-one-o-41a50a7b",
			"catalyst-acme-sovereign-region-one-o-41a50a7b-region-a-54ac6b0b"},
	} {
		np := obnNamePrefix(c.fqdn, obnDep)
		if p := objectBucketPrefix(np); p != c.prefix {
			t.Errorf("FQDN of %d characters: the bucket prefix is %q, the module's %q", len(c.fqdn), p, c.prefix)
		}
		if b := headModuleBucket(np, obnRegion, obnBucket); b != c.bucket {
			t.Errorf("FQDN of %d characters: the bucket is %q, the module's %q", len(c.fqdn), b, c.bucket)
		}
	}
}
