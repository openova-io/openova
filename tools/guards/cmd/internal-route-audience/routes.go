package main

// row is one internal route, or a group of routes one service judges alike.
type row struct {
	// paths are prefixes by whole segments; * is any one segment. The longest
	// prefix wins.
	paths []string
	// audience is what a caller's token must be made for; server is the
	// constant the service reads, callers are the files that ask for a token.
	audience string
	server   place
	callers  []place
	// judgedBy says, for a route that takes no ServiceAccount token, what
	// judges its caller instead. With an audience it speaks of the routes
	// under the path that are not called with a token.
	judgedBy string
}

// place is a file and the constant in it. A caller without a constant writes
// the audience itself.
type place struct{ file, constant string }

const api = "products/catalyst/bootstrap/api/internal/"

const suite = "tests/acceptance/sovereign/internal/suite/"

var register = []row{
	{
		paths:    []string{"/tenant/internal", "/internal/users"},
		audience: "organizations-internal",
		server:   place{"core/services/tenant/handlers/internal_caller.go", "InternalAudience"},
		callers:  []place{{file: "products/catalyst/chart/templates/org-services/billing.yaml"}},
	},
	{
		paths:    []string{"/api/v1/internal/organizations"},
		audience: "catalyst-organizations",
		server:   place{api + "orgintake/orgintake.go", "Audience"},
		callers: []place{
			{file: "products/catalyst/chart/templates/org-services/provisioning.yaml"},
			// the organizations service calls .../{id}/members and .../members/remove (ACC-630)
			{file: "products/catalyst/chart/templates/org-services/organization.yaml"},
			{file: "platform/self-sovereign-cutover/chart/templates/08-egress-block-test-job.yaml"},
			{file: suite + "check_ctl_decision_by_commit.go"},
		},
	},
	{
		paths:    []string{"/api/v1/internal/organizations/*/stream"},
		audience: "catalyst-organization-stream",
		server:   place{api + "orgstream/orgstream.go", "Audience"},
		callers:  []place{{file: "products/catalyst/chart/templates/org-services/gateway.yaml"}},
	},
	{
		paths:    []string{"/api/v1/internal/agent-tokens"},
		audience: "catalyst-agent-tokens",
		server:   place{api + "agenttoken/agenttoken.go", "CallerAudience"},
		callers: []place{
			{file: "products/agenity/chart/templates/statefulset.yaml"},
			{file: "products/ops-records/chart/templates/deployment.yaml"},
			{file: suite + "check_aip_g07.go"},
			{file: suite + "check_aip_model.go"},
			{file: suite + "check_prd_cortex_mcp.go"},
		},
	},
	{
		paths:    []string{"/api/v1/internal/cutover/trigger"},
		audience: "catalyst-cutover-trigger",
		server:   place{api + "handler/internal_auth.go", "CutoverTriggerAudience"},
		callers:  []place{{file: "scripts/drive-cutover.sh"}},
	},
	{
		paths:    []string{"/api/v1/internal/organizations/*/products"},
		judgedBy: "a token of the products' door made for one product: internal/productdoor asks the review for the audience of the product in the path and takes no other token",
	},
	{
		paths:    []string{"/api/v1/internal/session-key/renew", "/api/v1/internal/region-logins/renew"},
		audience: "catalyst-parent-release",
		server:   place{api + "released/released.go", "CallerAudience"},
		callers:  []place{{file: "platform/self-sovereign-cutover/chart/templates/07-parent-release-job.yaml"}},
	},
	{
		paths:    []string{"/api/v1/internal/mail-domain/records-status"},
		audience: "catalyst-mail-records-status",
		server:   place{api + "notifydomain/status.go", "StatusAudience"},
		callers:  []place{{file: "platform/stalwart-sovereign/chart/templates/mail-domain.yaml"}},
	},
	{
		paths:    []string{"/api/v1/internal/sign-in-codes"},
		audience: "sign-in-codes",
		server:   place{api + "signinrelay/signinrelay.go", "TokenAudience"},
		callers:  []place{{file: "products/catalyst/chart/templates/org-services/auth.yaml"}},
	},
	{
		paths:    []string{"/internal/v1/sessions"},
		audience: "access-disposition",
		server:   place{"core/controllers/access/internal/broker/internal.go", "DispositionAudience"},
		callers:  []place{{file: "products/catalyst/chart/templates/api-deployment.yaml"}},
		judgedBy: "a session's own reports (ready, closed, recording chunks) carry no token: they are taken only from the address of that session's Pod",
	},
	{
		paths:    []string{"/internal/v1/fetch-results", "/internal/v1/sources"},
		audience: "cortex-internal",
		server:   place{"products/cortex/internal/httpapi/results.go", "FetchAudience"},
		callers: []place{
			{file: "products/cortex/cmd/cortex/fetchjob.go", constant: "httpapi.FetchAudience"},
			{file: "products/cortex/chart/templates/cronjob-sync.yaml"},
		},
	},
	{
		paths:    []string{"/internal/v1/providers"},
		audience: "vm-migration",
		server:   place{"products/vm-migration/cmd/controller/internal.go", "Audience"},
		callers: []place{
			{file: "platform/machine-operations/chart/templates/deployment-inventory.yaml"},
			{file: "products/catalyst/chart/templates/api-deployment.yaml"},
		},
	},
	{
		paths:    []string{"/internal/v1/authorisations"},
		audience: "fingate-authz",
		server:   place{"products/fingate/internal/authz/authz.go", "Audience"},
		callers:  []place{{file: "platform/keycloak/extensions/fapi-consent/src/main/java/io/openova/keycloak/fapi/AuthzClient.java"}},
	},
	{
		paths:    []string{"/api/v1/internal/deployments/import", "/api/v1/internal/jobs/import"},
		judgedBy: "a JWT the parent signs, whose audience is the domain name of this one Sovereign",
	},
	{
		paths:    []string{"/api/v1/internal/deployments/import-released"},
		judgedBy: "the parent's signature over the released bundle itself",
	},
	{
		paths:    []string{"/internal/events"},
		judgedBy: "the administration port of the model meter: one recorded usage event is read there, and nothing is changed",
	},
}
