package suite

import "github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"

// Check CLD-G16, the module gate on a new cloud. AWS is the first cloud that
// was added after the provider contract was fixed, so a Sovereign provisioned
// in one region there goes through the same life cycle as on the second
// provider: the seven steps are those of CLD-G14, with aws as the provider of
// step 2. A pass of this check on a fresh provision is the record that moves
// the AWS pack to lifecycle: proven (ADR-0024).
const cldG16ID = "CLD-G16"

// cldG16Provider is the provider the check proves.
const cldG16Provider = "aws"

func init() {
	RegisterCheck(cldG14Check{id: cldG16ID, provider: cldG16Provider, get: kube.Region.GetList, vars: sovereignVariables})
}
