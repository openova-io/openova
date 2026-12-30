package main

import "regexp"

const (
	source   = "tools/guards/cmd/mutating-routes"
	command  = "cd tools/guards && go run ./cmd/mutating-routes"
	table    = "docs/contracts/C9-mutating-routes.yaml"
	baseline = "scripts/baselines/mutating-routes.json"
	golden   = "products/catalyst/bootstrap/api/cmd/api/testdata/routes.golden"
	done     = "docs/ledger/plan/done"
	schema   = "openova.io/mutating-routes/v1"
	metric   = "open_cluster_writers"
	header   = "# Contract C9: the mutating-route table. One entry per route or tool that changes state.\n" +
		"# The rules, and the meaning of every field, are at the head of " + source + "/main.go.\n" +
		"# Edit an entry, then run: " + command + " (it sorts and formats).\n"
)

var keys = []string{"component", "method", "path", "today", "writeClass", "operation", "disposition", "batch", "package", "done"}

var components = []string{"access-controller", "alert-relay", "application-controller", "auth", "billing", "catalog",
	"catalyst-api", "chargeback", "continuum-controller", "continuum-worker", "cortex", "domain", "fingate",
	"frame-renderer", "k8s-ws-proxy", "marketplace-api", "model-meter", "notification", "openova-mcp", "ops-records",
	"pool-domain-manager", "provisioning", "tenant"}

// folders names where the routes of a component are read. A file belongs to the component with the
// longest folder above it.
var folders = map[string][]string{
	"access-controller":      {"core/controllers/access"},
	"alert-relay":            {"core/services/alert-relay"},
	"application-controller": {"core/controllers/application"},
	"auth":                   {"core/services/auth"},
	"billing":                {"core/services/billing"},
	"catalog":                {"core/services/catalog"},
	"chargeback":             {"products/chargeback"},
	"continuum-controller":   {"core/controllers/continuum"},
	"cortex":                 {"products/cortex"},
	"domain":                 {"core/services/domain"},
	"fingate":                {"products/fingate"},
	"frame-renderer":         {"core/controllers/access/internal/frame", "core/controllers/access/cmd/frame-renderer"},
	"k8s-ws-proxy":           {"core/cmd/k8s-ws-proxy"},
	"model-meter":            {"core/services/model-meter"},
	"notification":           {"core/services/notification"},
	"ops-records":            {"products/ops-records"},
	"pool-domain-manager":    {"core/pool-domain-manager"},
	"provisioning":           {"core/services/provisioning"},
	"tenant":                 {"core/services/tenant"},
}

var methodInHandler = []string{"alert-relay", "model-meter"}

var everyRegistration = []string{"access-controller", "application-controller", "continuum-controller", "cortex",
	"fingate", "frame-renderer", "k8s-ws-proxy", "ops-records", "pool-domain-manager"}

type route struct{ method, path string }

// handling is one line of handled: the file, the first argument of the registration or a text of the
// handler, the routes behind it and the reason.
type handling struct {
	file, text string
	routes     []route
	reason     string
}

var handled = []handling{
	{"core/controllers/access/cmd/main.go", `"/"`, nil, "mounts the broker, whose routes are read in its own folder"},
	{"core/controllers/access/internal/broker/internal.go", `strings.CutPrefix(r.URL.Path, "/internal/v1/sessions/")`, []route{
		{"POST", "/internal/v1/sessions/{uid}/ready"},
		{"POST", "/internal/v1/sessions/{uid}/closed"},
		{"PUT", "/internal/v1/sessions/{uid}/streams/{stream}/chunks/{seq}"},
		{"POST", "/internal/v1/sessions/{namespace}/{name}/findings/{id}/disposition"},
	}, "the handler takes the path apart and checks the method"},
	{"core/controllers/access/internal/broker/mcp.go", `r.URL.Path != "/mcp"`, []route{{"POST", "/mcp"}},
		"the handler answers POST at this one path"},
	{"core/controllers/access/internal/frame/player.go", `"/frame.html"`, nil, "a static page on the loopback address"},
	{"core/controllers/access/internal/frame/player.go", `"/guacamole-common-js/"`, nil, "static files on the loopback address"},
	{"core/controllers/application/cmd/placement_webhook.go", `"/validate-placement"`, []route{{"POST", "/validate-placement"}},
		"an admission webhook is called with POST"},
	{"core/controllers/continuum/cmd/main.go", `"/v1/observations"`, nil, "answers a read"},
	{"core/controllers/continuum/cmd/main.go", `"/v1/clusters"`, nil, "answers a read"},
	{"core/controllers/continuum/cmd/main.go", `"/v1/serving"`, nil, "answers a read"},
	{"core/cmd/k8s-ws-proxy/main.go", `"/proxy/exec/"`, []route{{"POST", "/proxy/exec/"}},
		"opens a shell in a pod over a web socket, whatever the method"},
	{"core/cmd/k8s-ws-proxy/main.go", `"/api/v1/namespaces/"`, []route{{"POST", "/api/v1/namespaces/"}},
		"the same shell under the path of the Kubernetes API"},
	{"core/pool-domain-manager/cmd/pdm/main.go", `root.Mount("/", h.Routes())`, nil,
		"mounts the router, whose routes are read in its own folder"},
	{"products/cortex/cmd/cortex/main.go", `"/mcp"`, []route{{"POST", "/mcp"}}, "the handler answers POST at this one path"},
	{"products/cortex/cmd/cortex/main.go", `"/"`, nil, "mounts the router, whose routes are read in its own folder"},
	{"products/cortex/internal/httpapi/router.go", "pattern", nil, "the pattern is read where route is called"},
	{"products/fingate/internal/api/router.go", "pattern", nil, "the pattern is read in the generated code"},
	{"products/fingate/internal/authz/authz.go", `rt.method+" "+rt.path`, nil, "the list above it is read"},
	{"products/fingate/internal/gen/eventnotifications/eventnotifications.gen.go",
		`http.MethodPost+" "+options.BaseURL+"/event-notifications"`, nil,
		"the third party serves this route; the product only calls it"},
	{"products/fingate/internal/portal/server.go", `"/portal/"`, nil, "answers 404 for an unknown path"},
	{"products/fingate/internal/portal/server.go", `"/"`, nil, "static files, GET and HEAD only"},
	{"products/ops-records/cmd/ops-records/main.go", `"/mcp"`, []route{{"POST", "/mcp"}},
		"the handler answers POST at this one path"},
}

var serverTrees = []string{"core", "infra", "platform", "products", "scripts", "tools"}

// otherServers names the folders with an HTTP server whose routes are not read here.
var otherServers = map[string]string{
	"core/cmd/access-session-agent":   "answers reads only",
	"core/cmd/projector":              "probes only",
	"core/cmd/sovereign-ops":          "probes, and a throw-away registry on the loopback address inside one command",
	"core/services/catalyst-catalog":  "answers reads only",
	"core/services/gateway":           "passes requests on to services that are listed by themselves",
	"core/services/rule-loader":       "probes only",
	"products/catalyst/bootstrap/api": "its routes are read from routes.golden",
	"products/openova-mcp":            "its tools are written by hand",
	"products/vm-migration":           "answers reads only",
	"tools/guards":                    "stand-ins of the guards' own tests",
}

var (
	probes       = []string{"/healthz", "/readyz", "/metrics"}
	httpMethods  = []string{"DELETE", "PATCH", "POST", "PUT"}
	todayClasses = []string{"G", "G-no-reader", "C", "C-dead", "K", "X", "D", "N"}
	writeClasses = []string{"git", "database", "external", "none"}
	dispositions = []string{"keep", "migrate", "refuse", "delete"}
)

var (
	operationName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	toolName      = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	batchName     = regexp.MustCompile(`^[A-Z]$`)
	areaName      = regexp.MustCompile(`^[A-Z]{3}$`)
	packageName   = regexp.MustCompile(`^[A-Z]{3}-([0-9]{3}|S[0-9])$`)
	plainScalar   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	registration  = regexp.MustCompile(`\b(?:HandleFunc|Handle)\(\s*"(POST|PUT|PATCH|DELETE) ([^"\s]+)"`)

	// These four are for the components of methodInHandler only.
	registrationCall = regexp.MustCompile(`\.(?:HandleFunc|Handle)\(`)
	registrationPath = regexp.MustCompile(`\.(?:HandleFunc|Handle)\(\s*(?:"([^"]*)"|([A-Za-z_][\w.]*))\s*,`)
	servedPrefix     = regexp.MustCompile(`\bstrings\.HasPrefix\(\s*\w+\.URL\.Path\s*,\s*"(/[^"]*)"\s*\)`)
	stringConstant   = regexp.MustCompile(`^\s*(?:const\s+)?([A-Za-z_]\w*)\s*(?:string\s*)?=\s*"([^"]*)"`)

	// These seven are for the components of everyRegistration, the last for rule 6.
	wholeString       = regexp.MustCompile(`"(POST|PUT|PATCH|DELETE) (/[^"\s]*)"`)
	methodAndConstant = regexp.MustCompile(`"(POST|PUT|PATCH|DELETE) "\s*\+\s*(?:\w+\.)?([A-Za-z_]\w*)`)
	methodConstant    = regexp.MustCompile(`(?:\{http\.Method(\w+),\s*|\bhttp\.Method(\w+)\+" "\+options\.BaseURL\+)"(/[^"\s]*)"`)
	readsOnly         = regexp.MustCompile(`^(?:"(?:GET|HEAD|OPTIONS) |http\.Method(?:Get|Head|Options)\b)`)
	chiRoute          = regexp.MustCompile(`^(\s*)\w+\.Route\("(/[^"\s]*)",`)
	chiMethod         = regexp.MustCompile(`\b\w+\.(Post|Put|Patch|Delete)\("(/[^"\s]*)",`)
	chiCall           = regexp.MustCompile(`\b\w+\.(?:Post|Put|Patch|Delete|Route|Mount|Method|MethodFunc|With|Group)\(`)
	serverText        = regexp.MustCompile(`\bhttp\.(?:NewServeMux\(|Server\{|ListenAndServe|Serve(?:TLS)?\()|\bchi\.NewRouter\(`)
)
