package suite

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// releaseWorld is the world of checks SOV-G05 and SOV-G06: the parent's
// custody report and, per region, what kubectl answers.
type releaseWorld struct {
	custody  *ParentCustody
	status   string            // the cutover status list of region-a, JSON
	inputs   string            // the ConfigMap provisioner-access-inputs of region-a, JSON
	accounts map[string]string // region id -> the parent-bootstrap account found
	secrets  map[string]string // region id -> the Secret list
	fail     error
	asked    []string
}

const releaseDone = `{"items":[{"data":{"release.credential-revoke":"done","release.access-revoke":"done","release.session-key-renew":"done","release.release-call":"done","release.custody-proof":"done","pivot.bootstrapUnits":"[\"provisioner-access\"]"}}]}`

// releaseTwoClouds is releaseDone of a Sovereign on two clouds, whose release
// names clouds.
func releaseTwoClouds(clouds string) string {
	return strings.Replace(releaseDone, `"data":{`, `"data":{"pivot.cloudGroups":"[{\"group\":\"r2\",\"provider\":\"cloud-two\",\"units\":[]}]","release.clouds":"`+clouds+`",`, 1)
}

// unitInputs is the ConfigMap of the plain inputs of the bootstrap unit
// provisioner-access holding vars, a JSON object.
func unitInputs(vars string) string {
	return `{"data":{"inputs.auto.tfvars.json":` + strconv.Quote(vars) + `}}`
}

func releaseDefault() *releaseWorld {
	c := &ParentCustody{DeploymentID: "dep-1", State: "released", CloudAccount: "acct-sovereign",
		AllHolds: map[string]any{"kubeconfigs": float64(0), "standingLoops": float64(0), "bootstrapKey": false, "deploymentRecord": "tombstone"}}
	plain := "catalyst-system/catalyst-api-tls kubernetes.io/tls tls.crt tls.key\nflux-system/flux-system Opaque identity identity.pub known_hosts\n"
	return &releaseWorld{custody: c, status: releaseDone, accounts: map[string]string{},
		inputs:  unitInputs(`{"admin_cidrs":["198.51.100.0/24"],"provisioner_cidrs":[]}`),
		secrets: map[string]string{"region-a": plain, "region-b": plain}}
}

func (w *releaseWorld) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	w.asked = append(w.asked, r.ID+" "+line)
	switch {
	case w.fail != nil:
		return nil, w.fail
	case strings.Contains(line, "-n catalyst-infra get configmap provisioner-access-inputs -o json"):
		return []byte(w.inputs), nil
	case strings.Contains(line, "configmap"):
		return []byte(w.status), nil
	case strings.Contains(line, "serviceaccount"):
		return []byte(w.accounts[r.ID]), nil
	}
	return []byte(w.secrets[r.ID]), nil
}

func (w *releaseWorld) run(t *testing.T, id string, check Check) []string {
	t.Helper()
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}},
		Deploy: &DeploymentInfo{ID: "dep-1", ParentCustody: w.custody}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(id, StateExpectedFail)}}, []Check{check}, cc, true)
	got := failedSteps(r)
	if status := r.run.Checks[0].Status; (len(got) == 0) != (status == Pass) {
		t.Errorf("check status %s with %d failed steps", status, len(got))
	}
	return got
}

func releaseExpect(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("failed steps %q, want %d starting %q", got, len(want), want)
	}
	for i := range got {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("failed step %d: %q, want it to start with %q", i, got[i], want[i])
		}
	}
}

func TestParentHoldsNothingCheck(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(w *releaseWorld)
		want   []string
	}{
		{"the parent holds nothing", func(*releaseWorld) {}, nil},
		{"the run was not given the report", func(w *releaseWorld) { w.custody = nil },
			[]string{"the run was not given the parent's custody report (--parent-custody)"}},
		{"the report is of another deployment", func(w *releaseWorld) { w.custody.DeploymentID = "dep-2" },
			[]string{`the custody report is of deployment "dep-2", not of "dep-1"`}},
		{"the Sovereign is not released", func(w *releaseWorld) { w.custody.State = "handed-over" },
			[]string{`the custody report names the state "handed-over", not released`}},
		{"no cloud account of its own", func(w *releaseWorld) { w.custody.CloudAccount = " " },
			[]string{"the custody report names no cloud account of the Sovereign (cloudAccount)"}},
		{"no hold counted", func(w *releaseWorld) { w.custody.AllHolds = nil },
			[]string{"the custody report lists no hold (holds)"}},
		{"the parent still holds", func(w *releaseWorld) {
			w.custody.AllHolds["bootstrapKey"], w.custody.AllHolds["kubeconfigs"], w.custody.AllHolds["dnsZone"] = true, float64(2), nil
		}, []string{"the parent still holds bootstrapKey=true, dnsZone=<nil>, kubeconfigs=2"}},
		{"the parent keeps the deployment record", func(w *releaseWorld) { w.custody.AllHolds["deploymentRecord"] = "live" },
			[]string{"the parent still holds deploymentRecord=live"}},
		{"the release did not pass credential-revoke", func(w *releaseWorld) {
			w.status = strings.Replace(releaseDone, `"release.credential-revoke":"done",`, "", 1)
		}, []string{"the parent release did not pass credential-revoke"}},
		{"the release did not renew the session key", func(w *releaseWorld) {
			w.status = strings.Replace(releaseDone, `"release.session-key-renew":"done",`, "", 1)
		}, []string{"the parent release did not pass session-key-renew"}},
		{"the release names both clouds", func(w *releaseWorld) { w.status = releaseTwoClouds("cloud-one,r2=cloud-two") }, nil},
		{"the release names no second cloud", func(w *releaseWorld) { w.status = releaseTwoClouds("cloud-one") },
			[]string{`the parent release does not name cloud group r2 (cloud-two) (release.clouds is "cloud-one")`}},
		{"the release names another group", func(w *releaseWorld) { w.status = releaseTwoClouds("cloud-one,r1=cloud-two") },
			[]string{"the parent release does not name cloud group r2 (cloud-two)"}},
		{"no cutover status", func(w *releaseWorld) { w.status = `{"items":[]}` }, []string{
			"region region-a holds 0 ConfigMaps self-sovereign-cutover-status, not one",
			"region region-a holds 0 ConfigMaps self-sovereign-cutover-status, not one"}},
		{"the parent's account is left in a region", func(w *releaseWorld) { w.accounts["region-b"] = "serviceaccount/parent-bootstrap\n" },
			[]string{"region region-b still holds serviceaccount/parent-bootstrap in kube-system"}},
		{"both accounts are left in a further region", func(w *releaseWorld) {
			w.accounts["region-b"] = "serviceaccount/parent-bootstrap\nserviceaccount/handover-peer\n"
		}, []string{"region region-b still holds serviceaccount/parent-bootstrap, serviceaccount/handover-peer in kube-system"}},
		{"the parent's address is still listed", func(w *releaseWorld) {
			w.inputs = unitInputs(`{"admin_cidrs":[],"provisioner_cidrs":["192.0.2.10/32"]}`)
		}, []string{`the parent's address is still listed: provisioner_cidrs of catalyst-infra/provisioner-access-inputs is ["192.0.2.10/32"], not []`}},
		{"the address list is unset", func(w *releaseWorld) { w.inputs = unitInputs(`{"admin_cidrs":[]}`) },
			[]string{"the parent's address is still listed: provisioner_cidrs of catalyst-infra/provisioner-access-inputs is unset, not []"}},
		{"the address list is null", func(w *releaseWorld) { w.inputs = unitInputs(`{"provisioner_cidrs":null}`) },
			[]string{"the parent's address is still listed: provisioner_cidrs of catalyst-infra/provisioner-access-inputs is null, not []"}},
		{"the unit has no inputs", func(w *releaseWorld) { w.inputs = `{"data":{}}` },
			[]string{"catalyst-infra/provisioner-access-inputs holds no JSON object inputs.auto.tfvars.json"}},
		{"the status records no units", func(w *releaseWorld) {
			w.status = strings.Replace(releaseDone, `,"pivot.bootstrapUnits":"[\"provisioner-access\"]"`, "", 1)
		}, []string{`the cutover status records no list of bootstrap units (pivot.bootstrapUnits): ""`}},
		{"the status records a null list of units", func(w *releaseWorld) {
			w.status = strings.Replace(releaseDone, `[\"provisioner-access\"]`, `null`, 1)
		}, []string{`the cutover status records no list of bootstrap units (pivot.bootstrapUnits): "null"`}},
		{"the check knows no such unit", func(w *releaseWorld) {
			w.status = strings.Replace(releaseDone, `provisioner-access`, `dns-delegation`, 1)
		}, []string{"the check knows no address list of the bootstrap unit dns-delegation"}},
		{"no bootstrap unit was moved", func(w *releaseWorld) {
			w.status, w.inputs = strings.Replace(releaseDone, `[\"provisioner-access\"]`, `[]`, 1), "not read"
		}, nil},
		{"nothing can be read", func(w *releaseWorld) { w.fail = errors.New("connection refused") }, []string{
			"the cutover status cannot be read: connection refused",
			"the service accounts cannot be read: connection refused", "the service accounts cannot be read: connection refused",
			"the cutover status cannot be read: connection refused"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := releaseDefault()
			c.change(w)
			releaseExpect(t, w.run(t, parentHoldsNothingID, parentHoldsNothingCheck{kubectl: w.kubectl}), c.want)
		})
	}
}

func TestChildHoldsNoParentSecretCheck(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(w *releaseWorld)
		want   []string
	}{
		{"no secret of the parent", func(*releaseWorld) {}, nil},
		{"the central DNS key by name", func(w *releaseWorld) { w.secrets["region-b"] += "external-dns/dynadot-credentials Opaque api-key\n" },
			[]string{"region region-b holds 1 Secret(s) of the parent's, the first: external-dns/dynadot-credentials (the central DNS key)"}},
		{"a pool-manager credential by key", func(w *releaseWorld) { w.secrets["region-a"] += "catalyst-system/api-env Opaque PDM_BASIC_AUTH_PASS\n" },
			[]string{"region region-a holds 1 Secret(s) of the parent's, the first: catalyst-system/api-env (a pool-manager credential)"}},
		{"the Sovereign's own pull, PowerDNS, mail and Harbor credentials", func(w *releaseWorld) {
			w.secrets["region-a"] += "flux-system/ghcr-pull kubernetes.io/dockerconfigjson .dockerconfigjson\n" +
				"powerdns/powerdns-api-credentials Opaque api-key\ncatalyst-system/sovereign-smtp-credentials Opaque password\n" +
				"flux-system/bootstrap-seed Opaque GHCR_PULL_DOCKERCONFIGJSON HARBOR_ROBOT_TOKEN\n"
		}, nil},
		{"the parent's registry token by key", func(w *releaseWorld) { w.secrets["region-b"] += "flux-system/copied Opaque GHCR_PULL_TOKEN\n" },
			[]string{"region region-b holds 1 Secret(s) of the parent's, the first: flux-system/copied (the parent's registry token)"}},
		{"a region lists nothing", func(w *releaseWorld) { w.secrets["region-a"] = "" },
			[]string{"region region-a lists no Secret, so nothing was observed"}},
		{"the list cannot be made", func(w *releaseWorld) { w.fail = errors.New("forbidden") },
			[]string{"the Secrets cannot be listed: forbidden", "the Secrets cannot be listed: forbidden"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := releaseDefault()
			c.change(w)
			releaseExpect(t, w.run(t, childNoParentSecretID, childNoParentSecretCheck{kubectl: w.kubectl}), c.want)
		})
	}
}

// TestChildSecretListPrintsNoValue: the Secrets are listed with a template
// that prints names, types and keys, never a value.
func TestChildSecretListPrintsNoValue(t *testing.T) {
	w := releaseDefault()
	w.run(t, childNoParentSecretID, childNoParentSecretCheck{kubectl: w.kubectl})
	if len(w.asked) != 2 || strings.Contains(childListTemplate, "$v}}") || !strings.Contains(w.asked[0], "go-template=") {
		t.Fatalf("kubectl calls %q with template %q", w.asked, childListTemplate)
	}
}
