package suite

import "github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"

// Check CLD-G20, one region on Huawei: full life cycle. The shape that is
// tested there is a pair of regions, so a Sovereign provisioned in one region
// goes through the life cycle that proves the two other clouds: the seven
// steps are those of CLD-G14, with huawei as the provider of step 2. That the
// application answers is step J1.6 of journey J1, which step 5 judges, and
// that the installation comes from a release is the proof "fresh" of the gate
// row: only a record of an environment created after its candidate was cut
// counts.
//
// The gate row needs the capability single-region. A pair of regions is a
// normal run on this cloud and is not what this check is about: there it is
// skipped. A run that declares the capability and still reaches or asked for
// a second region fails steps 1 or 3.
const cldG20ID = "CLD-G20"

// cldG20Provider is the provider the check proves.
const cldG20Provider = "huawei"

func init() {
	RegisterCheck(cldG14Check{id: cldG20ID, provider: cldG20Provider, get: kube.Region.GetList, vars: sovereignVariables})
}
