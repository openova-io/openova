package provisioner

import (
	"errors"
	"fmt"
	"strings"
)

// checkObjectStorage judges the object store of the request at the deployment
// POST, so a missing key is a 400 and not a failed apply. Every pack needs a
// store outside the Sovereign, with its region and its two keys, unless each
// pack of the request brings the store inside (profile field
// objectStorage.inside); then the three are given together or not at all. The
// bucket's name is the handler's own and is always there.
func (r *Request) checkObjectStorage() error {
	region, id, secret := strings.TrimSpace(r.ObjectStorageRegion), strings.TrimSpace(r.ObjectStorageAccessKey), strings.TrimSpace(r.ObjectStorageSecretKey)
	if region+id+secret != "" || !r.objectStorageInside() {
		switch "" {
		case region:
			return errors.New("object storage region is required (a region of the cloud's Object Storage, as its cloud profile lists it)")
		case id:
			return errors.New("object storage access key is required (issued by the cloud's Object Storage)")
		case secret:
			return errors.New("object storage secret key is required (paired with the access key)")
		}
	}
	if strings.TrimSpace(r.ObjectStorageBucket) == "" {
		return errors.New("object storage bucket name is required (catalyst-api derives this deterministically from the Sovereign FQDN; an empty value here is a wizard or handler bug)")
	}
	if !s3BucketNamePattern.MatchString(r.ObjectStorageBucket) {
		return fmt.Errorf("object storage bucket name %q does not match S3 naming rules (3-63 chars, lowercase alphanumeric + hyphens, start/end alphanumeric)", r.ObjectStorageBucket)
	}
	return nil
}

// objectStorageInside is true when every pack of the request says that its
// object store is inside the Sovereign. A pack whose profile cannot be read
// says nothing, so it needs the outside one.
func (r *Request) objectStorageInside() bool {
	groups := ProviderGroups(r)
	for _, g := range groups {
		profile, err := EffectiveProfile(g.Provider, r.Installation)
		if err != nil || !profile.Spec.ObjectStorage.Inside {
			return false
		}
	}
	return len(groups) > 0
}
