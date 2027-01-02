package providergroup

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// ConfirmFQDNHeader is the request header that confirms the wipe of an
// installation that was handed over, and the closing of a record whose cloud
// account nothing tells. Its value is the installation's full domain name.
const ConfirmFQDNHeader = "X-Confirm-Sovereign-FQDN"

// CloseByHand is what a person does with the record of deployment id when the
// platform cannot tell that nothing stands: the one step that closes it. It is
// the first sentence of every refusal that leaves no other way.
func CloseByHand(id string) string {
	return "Look in the installation's own account; once nothing of it stands there, close the record alone: \"Delete record only\" in the console, or DELETE /api/v1/deployments/" + id +
		" with the header " + ConfirmFQDNHeader + " set to the installation's domain. It gives the name back and removes nothing at the cloud."
}

// CheckClose reports why the record of an installation that was made must not be
// closed without a wipe, or nil when nothing tells its account any more. Every
// group has to be one that a wipe cannot take away: nothing ever named a
// resource of it (Unrecorded), its destroy has emptied its state, or its state
// names resources and nothing tells their account
// (providers.ErrAccountNotRecorded). An account that is told, that refuses or
// that does not answer keeps the record.
func CheckClose(ctx context.Context, calls []Call) *providers.FieldError {
	ctx, cancel := context.WithTimeout(ctx, accountTimeout)
	defer cancel()
	unknown := false
	for _, c := range calls {
		if Unrecorded([]Call{c}) {
			unknown = true
			continue
		}
		resources, _ := madeResources(c.Dir)
		if err := matchAccount(ctx, c, resources); !errors.Is(err, providers.ErrAccountNotRecorded) {
			if !readState(c.Dir, stateFile).names {
				continue // destroyed: nothing of this group is left to a wipe
			}
			return &providers.FieldError{Field: "installation", Message: "the state of the cloud " + strconv.Quote(c.Provider()) +
				" names resources of the installation, and the platform can still tell their account or could not ask: wipe the installation"}
		}
		unknown = true
	}
	if !unknown {
		return &providers.FieldError{Field: "installation", Message: "the platform can still tell which account the installation was made in: wipe the installation"}
	}
	return nil
}

// recordedRegions are the cloud regions that the record of the group names and
// the one in the variables file of its work folder dir.
func recordedRegions(cp providers.CloudProvider, req provisioner.Request, dir string) []string {
	regions := []string{req.Region, req.Credential("region")}
	for _, r := range req.Regions {
		regions = append(regions, r.CloudRegion, r.Code)
	}
	if cp != nil && dir != "" {
		regions = append(regions, provisioner.WorkdirCredentials(cp, []string{"region"}, dir)["region"])
	}
	var named []string
	for _, r := range regions {
		if r = strings.TrimSpace(r); r != "" && r != provisioner.RedactedMarker {
			named = append(named, r)
		}
	}
	return named
}

// anotherRegion refuses a body that names a region in which the record has
// nothing: the destroy would look where the installation never was. A recorded
// name can be that of a site inside the region ("<region>-<site>"). A record
// that names no region has nothing to compare.
func anotherRegion(cp providers.CloudProvider, body map[string]string, depReq provisioner.Request, dir string) *providers.FieldError {
	given := strings.TrimSpace(body["region"])
	if given == "" {
		return nil
	}
	recorded := recordedRegions(cp, depReq, dir)
	if len(recorded) == 0 || slices.ContainsFunc(recorded, func(r string) bool { return r == given || strings.HasPrefix(r, given+"-") }) {
		return nil
	}
	return &providers.FieldError{Field: "region", Message: "is not the region this deployment was installed in: nothing was done. Leave the field out, the record has it"}
}
