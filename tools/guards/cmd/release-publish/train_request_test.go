package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// trainPairs pairs each kit key the release train may switch on with the capability its gate run
// declares: a check that needs the capability holds only where the key ("true") installs what the
// check reads, so the train declares the capability exactly when it sets the key to "true".
var trainPairs = map[string]string{"MODEL_PLANE_TRANSCRIPTION": "model-transcription"}

// trainOn holds the kit keys the release train switches on.
var trainOn = []string{"MODEL_PLANE_TRANSCRIPTION"}

// trainFaults judges TRAIN_CAPABILITIES (caps) and TRAIN_PROVISION_REQUEST (request) of
// release-train.yaml: one line per broken rule, headed by its name. closed is the closed list of
// needs of scripts/acceptance-gate.py (a record that declares another value is refused); settable
// is the list of kit keys a create request may set (the API refuses another key, after the wipe).
func trainFaults(caps, request string, closed, settable []string) []string {
	var out []string
	declared := strings.Split(caps, ",")
	for _, c := range declared {
		if !slices.Contains(closed, c) {
			out = append(out, "closed: the train declares "+c+", which is not on the closed list of needs")
		}
	}
	var req struct {
		KitKeys map[string]string `json:"kitKeys"`
	}
	if err := json.Unmarshal([]byte(request), &req); err != nil {
		return append(out, "request: TRAIN_PROVISION_REQUEST is no request with kit keys of string values: "+err.Error())
	}
	var keys []string
	for k := range req.KitKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !slices.Contains(settable, k) {
			out = append(out, "settable: the kit key "+k+" is not settable by a create request")
		}
	}
	for k, c := range trainPairs {
		if (req.KitKeys[k] == "true") != slices.Contains(declared, c) {
			out = append(out, "pair: the kit key "+k+" is "+req.KitKeys[k]+" but the declared capabilities are "+caps+" (its pair is "+c+")")
		}
	}
	for _, k := range trainOn {
		if req.KitKeys[k] != "true" {
			out = append(out, "on: the train does not set the kit key "+k+" to true")
		}
	}
	return out
}

func ruleNames(faults []string) []string {
	names := []string{}
	for _, f := range faults {
		names = append(names, strings.SplitN(f, ":", 2)[0])
	}
	return names
}

// TestTrainFaults: every rule of trainFaults can fail, alone or with others, and a good train passes.
func TestTrainFaults(t *testing.T) {
	closed, settable := []string{"multi-region", "model-transcription"}, []string{"MODEL_PLANE_TRANSCRIPTION"}
	caps, on := "multi-region,model-transcription", `{"kitKeys": {"MODEL_PLANE_TRANSCRIPTION": "true"}}`
	for _, c := range []struct {
		what, caps, request string
		settable            []string
		want                []string
	}{
		{"the key on, its capability declared", caps, on, settable, []string{}},
		{"the capability not declared", "multi-region", on, settable, []string{"pair"}},
		{"a capability off the closed list", "multi-region,model-transcriptions", on, settable, []string{"closed", "pair"}},
		{"no kit key", caps, `{"qaTestEnabled": false}`, settable, []string{"pair", "on"}},
		{"neither the key nor the capability", "multi-region", `{}`, settable, []string{"on"}},
		{"the key false", caps, `{"kitKeys": {"MODEL_PLANE_TRANSCRIPTION": "false"}}`, settable, []string{"pair", "on"}},
		{"the key True", caps, `{"kitKeys": {"MODEL_PLANE_TRANSCRIPTION": "True"}}`, settable, []string{"pair", "on"}},
		{"a boolean, not a string", caps, `{"kitKeys": {"MODEL_PLANE_TRANSCRIPTION": true}}`, settable, []string{"request"}},
		{"the key inside a region", caps, `{"regions": [{"kitKeys": {"MODEL_PLANE_TRANSCRIPTION": "true"}}]}`, settable, []string{"pair", "on"}},
		{"a misspelt key", caps, `{"kitKeys": {"MODEL_PLANE_TRANSCRIPTON": "true"}}`, settable, []string{"settable", "pair", "on"}},
		{"a key the API does not let a request set", caps, on, []string{"MODEL_PLANE_EMBEDDINGS"}, []string{"settable"}},
		{"no request", caps, ``, settable, []string{"request"}},
		{"empty capabilities and no request", "", ``, settable, []string{"closed", "request"}},
	} {
		if got := ruleNames(trainFaults(c.caps, c.request, closed, c.settable)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: the rules that fail are %v, want %v", c.what, got, c.want)
		}
	}
}

// TestTheTrainSwitchesTranscriptionOn holds the env of release-train.yaml to trainFaults, against
// the closed list of scripts/acceptance-gate.py and docs/contracts/c5-kit-keys-settable.txt.
func TestTheTrainSwitchesTranscriptionOn(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", path)) // #nosec G304 -- a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	list := regexp.MustCompile(`(?m)^CAPABILITIES = \(([^)]*)\)`).FindStringSubmatch(read("scripts/acceptance-gate.py"))
	if list == nil {
		t.Fatal("scripts/acceptance-gate.py holds no closed list CAPABILITIES = (...)")
	}
	var closed, settable []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(list[1], -1) {
		closed = append(closed, m[1])
	}
	for _, l := range strings.Split(read("docs/contracts/c5-kit-keys-settable.txt"), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			settable = append(settable, l)
		}
	}
	env, _ := workflow(t, "release-train.yaml")["env"].(yamlMap)
	caps, _ := env["TRAIN_CAPABILITIES"].(string)
	request, _ := env["TRAIN_PROVISION_REQUEST"].(string)
	for _, f := range trainFaults(caps, request, closed, settable) {
		t.Errorf("release-train.yaml: %s", f)
	}
}
