package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The bucket of the fixture and the object the check must read.
const (
	canaryEndpoint = "https://s3.example.test/"
	canaryURL      = "https://s3.example.test/sov-bucket/tofu-state/catalyst-infra-state-canary/terraform.tfstate"
	canaryExec     = "-n crossplane-system exec provider-opentofu-6f9c-abcde -c package-runtime -- sh -c " + stateReadScript + " sh me-east-1 " + canaryURL
	canarySecrets  = "get secrets -A --no-headers -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name" //nolint:gosec // G101: a kubectl argument line, not a credential
	canaryGetCPC   = "get " + stateConfigs + " cloud -o json"
	canaryGetWS    = "-n catalyst-infra get " + stateWorkspaces + " state-canary -o json"
	canaryGetPods  = "-n crossplane-system get pods -l " + stateProviderPods + " --field-selector status.phase=Running -o json"
	canaryListWS   = "get " + stateWorkspaces + " -A -o json"
)

// canaryFake answers the questions of check CLD-G05 in the primary region,
// region-a, by the exact argument line; region-b is never to be asked. An
// answer that starts with "ERROR " is returned as the error of kubectl.
type canaryFake map[string]string

func (f canaryFake) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	if r.ID != "region-a" {
		return nil, errors.New("[" + r.ID + "] the check asked a follower region: " + line)
	}
	out, ok := f[line]
	if !ok {
		return nil, errors.New("[" + r.ID + "] unexpected kubectl " + line)
	}
	if strings.HasPrefix(out, "ERROR ") {
		return nil, errors.New(strings.TrimPrefix(out, "ERROR "))
	}
	return []byte(out), nil
}

// with is a copy of the answers with some replaced: question, answer, ...
func (f canaryFake) with(pairs ...string) canaryFake {
	out := canaryFake{}
	for k, v := range f {
		out[k] = v
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i]] = pairs[i+1]
	}
	return out
}

func canaryJSON(v obj) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// canaryConfig is ClusterProviderConfig cloud with the back end backend and
// the settings of clusters/_template/infrastructure/base/provider-config-cloud.yaml.
func canaryConfig(backend string) string {
	return canaryJSON(obj{"kind": "ClusterProviderConfig", "metadata": obj{"name": "cloud"}, "spec": obj{"configuration": "terraform {\n  backend \"" + backend + "\" {\n" +
		"    bucket                      = \"sov-bucket\"\n    key                         = \"terraform.tfstate\"\n    workspace_key_prefix        = \"tofu-state\"\n" +
		"    region                      = \"me-east-1\"\n    endpoints                   = { s3 = \"" + canaryEndpoint + "\" }\n    use_path_style              = true\n  }\n}\n"}})
}

func canaryWorkspace(name, external, config string, conds ...string) obj {
	return obj{"kind": "Workspace", "metadata": obj{"namespace": "catalyst-infra", "name": name, "annotations": obj{stateExternalName: external}},
		"spec": obj{"providerConfigRef": obj{"kind": "ClusterProviderConfig", "name": config}}, "status": obj{"conditions": kubeConditions(conds...)}}
}

// canaryObject is a state object as OpenTofu writes it encrypted, its data key
// wrapped under the key provider keyProvider.
func canaryObject(keyProvider string) string {
	return canaryJSON(obj{"serial": 2, "lineage": "6e7d", "meta": obj{keyProvider: "eyJjaXBoZXJ0ZXh0IjoidmF1bHQ6djE6YWJjIn0="},
		"encrypted_data": "Zm9vYmFy", "encryption_version": "v0"})
}

func healthyCanary() canaryFake {
	ok := []string{"Synced", "True", "Ready", "True"}
	canary := canaryWorkspace("state-canary", "catalyst-infra-state-canary", "cloud", ok...)
	return canaryFake{
		canaryGetCPC:  canaryConfig("s3"),
		canaryGetWS:   canaryJSON(canary),
		canaryGetPods: kubeList(obj{"metadata": obj{"name": "provider-opentofu-6f9c-abcde"}}),
		canaryExec:    canaryObject(stateKeyMeta),
		canaryListWS: kubeList(canary,
			canaryWorkspace("pool-a", "org-a-pool-a", "cloud", ok...),
			canaryWorkspace("adopt-x", "adopt-x", "default", ok...)),
		// The adoption Workspaces of ProviderConfig default keep their state in
		// the kubernetes back end until SOV-450: that Secret is not judged.
		canarySecrets: "crossplane-system tfstate-adopt-x-adoption\nflux-system object-storage\n",
	}
}

func TestStateCanaryCheck(t *testing.T) {
	h := healthyCanary()
	notReady := canaryJSON(canaryWorkspace("state-canary", "catalyst-infra-state-canary", "cloud", "Synced", "True", "Ready", "False"))
	ofDefault := canaryJSON(canaryWorkspace("state-canary", "catalyst-infra-state-canary", "default", "Synced", "True", "Ready", "True"))
	plain := `{"version":4,"serial":1,"lineage":"6e7d","resources":[{"type":"terraform_data","instances":[{"attributes":{"input":{"value":"` + stateCanaryMarker + `"}}}]}]}`
	for _, tc := range []struct {
		name string
		fake canaryFake
		want map[string]string // step => a part of its error, or SKIP; a step not named must PASS
	}{
		{"the canary's state in the bucket is ciphertext and no state Secret exists", h, nil},
		{"a back end kubernetes fails step 1 and step 3 is not run", h.with(canaryGetCPC, canaryConfig("kubernetes")),
			map[string]string{"CLD-G05.1": `declares no single back end backend "s3"`, "CLD-G05.3": "SKIP"}},
		{"a bucket left unsubstituted fails step 1", h.with(canaryGetCPC, strings.Replace(canaryConfig("s3"), "sov-bucket", "${OBJECT_STORAGE_BUCKET}", 1)),
			map[string]string{"CLD-G05.1": "is empty or not substituted", "CLD-G05.3": "SKIP"}},
		{"another state key prefix fails step 1", h.with(canaryGetCPC, strings.Replace(canaryConfig("s3"), `\"tofu-state\"`, `\"state\"`, 1)),
			map[string]string{"CLD-G05.1": `under workspace_key_prefix "state"`, "CLD-G05.3": "SKIP"}},
		{"no ClusterProviderConfig cloud fails step 1", h.with(canaryGetCPC, `ERROR clusterproviderconfigs "cloud" not found`),
			map[string]string{"CLD-G05.1": "not found", "CLD-G05.3": "SKIP"}},
		{"a canary that is not Ready fails step 2", h.with(canaryGetWS, notReady),
			map[string]string{"CLD-G05.2": "is Ready=False", "CLD-G05.3": "SKIP"}},
		{"a canary of ProviderConfig default fails step 2", h.with(canaryGetWS, ofDefault),
			map[string]string{"CLD-G05.2": "names ClusterProviderConfig/default", "CLD-G05.3": "SKIP"}},
		{"a plain state object fails step 3", h.with(canaryExec, plain),
			map[string]string{"CLD-G05.3": "it has no encrypted_data; its meta wraps no data key under key_provider.openbao.sovereign; it lists resources in the clear; it holds the canary's marker"}},
		{"a data key wrapped by another key provider fails step 3", h.with(canaryExec, canaryObject("key_provider.pbkdf2.sovereign")),
			map[string]string{"CLD-G05.3": "its meta wraps no data key under key_provider.openbao.sovereign"}},
		{"an object that cannot be read fails step 3", h.with(canaryExec, "ERROR curl: (22) The requested URL returned error: 404"),
			map[string]string{"CLD-G05.3": "could not be read from pod provider-opentofu-6f9c-abcde"}},
		{"no Running provider pod fails step 3", h.with(canaryGetPods, kubeList()),
			map[string]string{"CLD-G05.3": "has no Running pod"}},
		{"a state Secret of the canary fails step 4", h.with(canarySecrets, "crossplane-system tfstate-catalyst-infra-state-canary-adoption\n"),
			map[string]string{"CLD-G05.4": "crossplane-system/tfstate-catalyst-infra-state-canary-adoption"}},
		{"a state Secret of a unit Workspace fails step 4", h.with(canarySecrets, "org-a tfstate-org-a-pool-a\n"),
			map[string]string{"CLD-G05.4": "org-a/tfstate-org-a-pool-a"}},
		{"no Workspace of ClusterProviderConfig cloud fails step 4 as not measured", h.with(canaryListWS,
			kubeList(canaryWorkspace("adopt-x", "adopt-x", "default", "Synced", "True", "Ready", "True"))),
			map[string]string{"CLD-G05.4": "nothing was measured"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCheck(t, "state-canary", stateCanaryCheck{kubectl: tc.fake.kubectl}, &CheckContext{})
			got := map[string]Step{}
			for _, s := range r.run.Steps {
				got[s.ID] = *s
			}
			if len(got) != 4 {
				t.Fatalf("%d steps, want 4: %+v", len(got), r.run.Steps)
			}
			for _, id := range []string{"CLD-G05.1", "CLD-G05.2", "CLD-G05.3", "CLD-G05.4"} {
				s := got[id]
				want, judged := tc.want[id]
				switch {
				case !judged:
					if s.Status != Pass {
						t.Errorf("%s: %s (%s), want PASS", id, s.Status, s.Error)
					}
				case want == "SKIP":
					if s.Status != Skip {
						t.Errorf("%s: %s (%s), want SKIP", id, s.Status, s.Error)
					}
				default:
					if s.Status != Fail || !strings.Contains(s.Error, want) {
						t.Errorf("%s: %s %q, want FAIL with %q", id, s.Status, s.Error, want)
					}
				}
			}
			if pass := tc.want == nil; (r.run.Checks[0].Status == Pass) != pass {
				t.Errorf("check %s, want PASS %t", r.run.Checks[0].Status, pass)
			}
			if tc.want == nil {
				if ev := got["CLD-G05.3"].Evidence; ev["object"] != "tofu-state/catalyst-infra-state-canary/terraform.tfstate" || ev["pod"] != "provider-opentofu-6f9c-abcde" {
					t.Errorf("step 3 evidence %v does not name the object and the pod", ev)
				}
				if ws, _ := got["CLD-G05.4"].Evidence["workspaces"].([]string); strings.Join(ws, " ") != "catalyst-infra-state-canary org-a-pool-a" {
					t.Errorf("step 4 judged the Workspaces %v, want the two of ClusterProviderConfig cloud", got["CLD-G05.4"].Evidence["workspaces"])
				}
			}
		})
	}
}
