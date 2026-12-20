package controller

// SEC-330 — the controller hands the store's listener stage it is given (env
// OPENBAO_LISTENER_STAGE, the catalyst chart's openova.openbao.listenerStage)
// to every Application's release as global.openbaoListenerStage.

import (
	"testing"

	"sigs.k8s.io/yaml"
)

func TestReconcile_ReleaseCarriesTheListenerStage(t *testing.T) {
	for _, stage := range []string{"both-clients-plain", "both-clients-tls", "tls"} {
		bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"})
		env := makeEnv("acme-prod", "acme", "prod")
		org := makeOrg("acme")
		app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region",
			[]string{"hetzner-fsn-rtz-prod"},
			map[string]interface{}{"replicas": int64(1)})
		fg := newFakeGitea()
		fg.orgsExist["acme"] = true
		r := newReconciler(t, fg, app, env, org, bp)
		r.Cfg.OpenBaoListenerStage = stage

		reconcileFromCluster(t, r, "acme", "site")
		raw, _ := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-fsn-rtz-prod/apps/site.yaml")
		var hr struct {
			Spec struct {
				Values struct {
					Global map[string]interface{} `json:"global"`
				} `json:"values"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &hr); err != nil {
			t.Fatalf("stage %s: decode the release: %v", stage, err)
		}
		if got := hr.Spec.Values.Global["openbaoListenerStage"]; got != stage {
			t.Errorf("stage %s: the release carries global.openbaoListenerStage %v", stage, got)
		}
	}
}
