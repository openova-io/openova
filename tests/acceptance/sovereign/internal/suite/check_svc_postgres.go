package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SVC-G04, the PostgreSQL binding journey (SVC-320): a consumer that
// requires postgres v1 gets a new bp-postgres instance (create), a second
// consumer occupies a Context on that same instance (reuse), and the function
// test of each consumer runs the postgres-v1 probe on the keys mounted at
// /bindings/database: it logs in with them and writes and reads a table.
//
// The consumer is bp-capability-probe, whose function test probes each alias
// it binds. Both Applications are installed through the install route with a
// backing element, as a User would; the check reads the Applications and the
// HelmReleases of the Organization with kubectl and never writes to the
// cluster. The Organization is removed at the end when it was created.
const svcPGID = "SVC-G04"

const (
	svcPGOrg      = "gate-svc-g04"
	svcPGNew      = "svc-g04-new"
	svcPGReuse    = "svc-g04-reuse"
	svcPGConsumer = "bp-capability-probe"
	svcPGAlias    = "database"
	// svcPGProvider is the name the install route gives a created provider:
	// <consumer>-<alias>.
	svcPGProvider = svcPGNew + "-" + svcPGAlias
	svcPGApps     = "applications.apps.openova.io"
)

type svcPGWaits struct{ proof, every time.Duration }

var svcPGDefaultWaits = svcPGWaits{proof: 15 * time.Minute, every: 10 * time.Second}

type svcPGCheck struct {
	kubectl kubectlFunc
	ensure  func(ctx context.Context, cc *CheckContext, slug string) error
	install func(ctx context.Context, cc *CheckContext, org, blueprint, name string, values map[string]any, backing []map[string]any) error
	remove  func(ctx context.Context, cc *CheckContext, slug string) error
	waits   svcPGWaits
}

func init() {
	RegisterCheck(svcPGCheck{kubectl: kube.Region.Run, ensure: EnsureOrganization, install: InstallBlueprintBacked, remove: RemoveOrganization, waits: svcPGDefaultWaits})
}

func (svcPGCheck) ID() string { return svcPGID }

// Check SVC-G05, the PostgreSQL swap (SVC-330): the journey of SVC-G02
// (check_svc_swap.go) on postgres v1. One consumer is installed on the
// in-cluster implementation bp-postgres, moved to the managed implementation
// bp-postgres-managed, a PostgresInstance of the cloud's database service,
// and moved back; its function test runs the postgres-v1 probe on the keys
// mounted at /bindings/database.
//
// A PostgresInstance carries no label of the Context: bp-postgres-managed
// renders one per release, in catalyst-infra, labelled with its Blueprint,
// and names the binding path of each Context in spec.databases[].binding.path.
// The one left after the move back is one whose databases name a binding path
// of the consumer's alias.
//
// The waits are 40 minutes: a create on the cloud takes about 6 minutes, and
// the reconcile of the Composition and the write of the binding come after
// it. The second write is done as the producer identity of SVC-G02 (role
// producer-binding, the service account object-bucket of seaweedfs), whose
// policy covers the binding paths of every Organization.
var svcSwapG05 = svcSwapCase{id: "SVC-G05", org: "gate-svc-g05", app: "svc-g05", consumer: "bp-capability-probe", alias: "database",
	capability: "postgres", inCluster: "bp-postgres", managed: "bp-postgres-managed", contexts: "databases",
	left: svcSwapLeft{resource: "postgresinstances.compose.openova.io", selector: "catalyst.openova.io/blueprint=bp-postgres-managed",
		kind: "PostgresInstance", evidence: "left_instance", of: svcSwapPGOf}}

// svcSwapPGOf says whether the PostgresInstance item holds a database bound
// at a path of the case's consumer alias, at any epoch.
func svcSwapPGOf(cs svcSwapCase, item kube.Object) bool {
	for _, d := range item.Objects("spec", "databases") {
		if cs.path().MatchString(d.Str("binding", "path")) {
			return true
		}
	}
	return false
}

func init() {
	RegisterCheck(svcSwapFor(svcSwapG05, svcSwapWaits{moved: 40 * time.Minute, proof: 40 * time.Minute, every: 10 * time.Second}))
}

// svcPGBacking is the backing element of each consumer: the first creates
// a new instance, the second reuses it.
func svcPGBacking(app string) []map[string]any {
	if app == svcPGNew {
		return []map[string]any{{"capability": "postgres", "alias": svcPGAlias, "mode": "create"}}
	}
	return []map[string]any{{"capability": "postgres", "alias": svcPGAlias, "mode": "reuse", "instance": svcPGProvider}}
}

func (c svcPGCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, svcPGID, n, name, fn)
	}
	tried := false
	install := func(ev Evidence, app string) error {
		ev["organization"], ev["application"], ev["blueprint"], ev["backing"] = svcPGOrg, app, svcPGConsumer, svcPGBacking(app)
		return c.install(ctx, cc, svcPGOrg, svcPGConsumer, app, nil, svcPGBacking(app))
	}
	created := step("an Application "+svcPGNew+" of "+svcPGConsumer+" that creates a new bp-postgres for its alias "+svcPGAlias+" is Ready in Organization "+svcPGOrg, func(ev Evidence) error {
		tried = true
		if err := c.ensure(ctx, cc, svcPGOrg); err != nil {
			return err
		}
		return install(ev, svcPGNew)
	})
	paths := map[string]string{}
	firstWorks := created && step("the function test of "+svcPGNew+" passes, and its binding of postgres v1 is a Context of "+svcPGProvider, func(ev Evidence) error {
		if err := c.bound(ctx, region, ev, paths, svcPGNew); err != nil {
			return err
		}
		return c.proof(ctx, region, ev, svcPGNew)
	})
	// shared names the defect when both consumers are bound to one path: each
	// bind writes its own role there, so one reads the other's credentials.
	shared := func() error {
		if paths[svcPGNew] != paths[svcPGReuse] {
			return nil
		}
		return fmt.Errorf("%s and %s are bound to one path %s: each bind writes its own role there, so one consumer reads the other's credentials", svcPGNew, svcPGReuse, paths[svcPGNew])
	}
	reused := firstWorks && step("an Application "+svcPGReuse+" of "+svcPGConsumer+" that reuses "+svcPGProvider+" is Ready", func(ev Evidence) error {
		err := install(ev, svcPGReuse)
		if err != nil && c.bound(ctx, region, Evidence{}, paths, svcPGReuse) == nil {
			if why := shared(); why != nil {
				return fmt.Errorf("%w; %w", err, why)
			}
		}
		return err
	})
	if reused {
		step("the function test of "+svcPGReuse+" passes on its own binding path, a second Context of the one bp-postgres instance", func(ev Evidence) error {
			if err := c.bound(ctx, region, ev, paths, svcPGReuse); err != nil {
				return err
			}
			if err := shared(); err != nil {
				return err
			}
			return c.proof(ctx, region, ev, svcPGReuse)
		})
	}
	if tried {
		step("the Organization "+svcPGOrg+" is removed", func(ev Evidence) error {
			ev["organization"] = svcPGOrg
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
			defer cancel()
			return c.remove(cleanup, cc, svcPGOrg)
		})
	}
	return nil
}

// bound reads the Applications of the Organization and checks that app binds
// postgres v1 under its alias, that the only bp-postgres instance is
// svcPGProvider, and that the instance holds a Context of app at the same
// binding path. The path is kept in paths.
func (c svcPGCheck) bound(ctx context.Context, region kube.Region, ev Evidence, paths map[string]string, app string) error {
	out, err := c.kubectl(region, ctx, nil, "-n", svcPGOrg, "get", svcPGApps, "-o", "json")
	if err != nil {
		return err
	}
	var list struct {
		Items []kube.Object `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("the Applications of %s are not JSON: %v", svcPGOrg, err)
	}
	var consumer, provider kube.Object
	instances := []string{}
	for _, a := range list.Items {
		if a.Name() == app {
			consumer = a
		}
		if strings.TrimPrefix(a.Str("spec", "blueprintRef", "name"), "bp-") == "postgres" {
			instances = append(instances, a.Name())
			provider = a
		}
	}
	ev["postgres_instances"] = instances
	if consumer == nil {
		return fmt.Errorf("no Application %s in namespace %s", app, svcPGOrg)
	}
	if len(instances) != 1 || instances[0] != svcPGProvider {
		return fmt.Errorf("the bp-postgres instances of %s are %v; want only %s", svcPGOrg, instances, svcPGProvider)
	}
	b, _ := consumer.Get("spec", "parameters", "bindings", svcPGAlias).(map[string]any)
	bind := kube.Object(b)
	path := bind.Str("path")
	ev["binding"] = b
	if bind.Str("capability") != "postgres" || bind.Str("contract") != "v1" || bind.Str("mountPath") != "/bindings/"+svcPGAlias || path == "" {
		return fmt.Errorf("the binding %s of %s is %v; want capability postgres, contract v1, mountPath /bindings/%s and a path", svcPGAlias, app, b, svcPGAlias)
	}
	paths[app] = path
	for _, ctxEntry := range provider.Objects("spec", "parameters", "databases") {
		if ctxEntry.Str("name") != app {
			continue
		}
		ev["context"] = map[string]any(ctxEntry)
		if ctxEntry.Str("capability") != "postgres" || ctxEntry.Str("contract") != "v1" || ctxEntry.Str("binding", "path") != path {
			return fmt.Errorf("the Context %s of %s names capability %q contract %q path %q; want postgres, v1 and %s", app, svcPGProvider, ctxEntry.Str("capability"), ctxEntry.Str("contract"), ctxEntry.Str("binding", "path"), path)
		}
		return nil
	}
	return fmt.Errorf("%s holds no Context named %s in spec.parameters.databases", svcPGProvider, app)
}

// proof waits until the function test of every HelmRelease of app has a
// result, and wants each to pass. A release without a function test fails.
func (c svcPGCheck) proof(ctx context.Context, region kube.Region, ev Evidence, app string) error {
	results := map[string]string{}
	ev["function_tests"] = results
	_, err := poll(ctx, c.waits.proof, c.waits.every, func() (bool, string, error) {
		out, err := c.kubectl(region, ctx, nil, "-n", svcPGOrg, "get", "helmreleases.helm.toolkit.fluxcd.io", "-l", secAppAppLabel+"="+app, "-o", "json")
		if err != nil {
			return false, err.Error(), nil
		}
		var list struct {
			Items []kube.Object `json:"items"`
		}
		if err := json.Unmarshal(out, &list); err != nil {
			return false, "", fmt.Errorf("the HelmReleases of %s are not JSON: %v", app, err)
		}
		if len(list.Items) == 0 {
			return false, fmt.Sprintf("no HelmRelease labelled %s=%s in namespace %s", secAppAppLabel, app, svcPGOrg), nil
		}
		pending := ""
		for _, hr := range list.Items {
			result, why := proofOf(hr)
			results[hr.Name()] = nonEmpty(why, result)
			switch result {
			case proofPass:
			case proofPending:
				pending = hr.Name() + ": " + why
			default:
				return false, "", fmt.Errorf("the function test of %s is %s: %s", hr.Name(), result, why)
			}
		}
		return pending == "", pending, nil
	})
	return err
}
