package pivot

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"
)

// standIns are whole keys of the repository's packs, in plain words.
var standIns = map[string]map[string]string{
	"aws":    {"aws_access_key": "stand-in-id", "aws_secret_key": "stand-in-secret"},
	"huawei": {"access_key": "stand-in-id", "secret_key": "stand-in-secret", "project_id": "stand-in-project"},
	"hetzner": {"hcloud_token": "stand-in-token", "hcloud_project_id": "stand-in-project", "object_storage_access_key": "stand-in-store-id",
		"object_storage_secret_key": "stand-in-store-secret", "object_storage_region": "stand-in-region"},
}

// without is the variables file with the values of set in it; nil takes one out.
func without(t *testing.T, raw []byte, set map[string]interface{}) []byte {
	t.Helper()
	var doc map[string]interface{}
	must(t, json.Unmarshal(raw, &doc))
	for k, v := range set {
		if doc[k] == nil {
			t.Fatalf("the fixture holds no %s, so the test proves nothing", k)
		}
		if doc[k] = v; v == nil {
			delete(doc, k)
		}
	}
	b, err := json.Marshal(doc)
	must(t, err)
	return b
}

// An archive with one part of a cloud key and not the other stops the cutover
// before the first sub-step, whatever cloud and whatever run the file is of:
// nothing is stored, no cloud is asked, no state is moved and nothing is planned.
func TestAnArchiveWithHalfAKeyStopsTheCutoverFirst(t *testing.T) {
	aws := func(part string, v interface{}) []byte {
		return without(t, awsTfvars(), map[string]interface{}{part: v})
	}
	unit := func(part string) []byte { return without(t, unitTfvars(), map[string]interface{}{part: nil}) }
	for name, c := range map[string]struct {
		world func(*testing.T) *world
		file  string
		body  []byte
		part  string
	}{
		"a further cloud without the id":           {twoClouds, awsFolder + varsName, aws("aws_access_key", nil), "aws_access_key (Access key ID)"},
		"a further cloud with an empty id":         {twoClouds, awsFolder + varsName, aws("aws_access_key", ""), "aws_access_key (Access key ID)"},
		"a further cloud with an id of spaces":     {twoClouds, awsFolder + varsName, aws("aws_access_key", "  \n"), "aws_access_key (Access key ID)"},
		"a further cloud without the secret":       {twoClouds, awsFolder + varsName, aws("aws_secret_key", nil), "aws_secret_key (Secret access key)"},
		"a unit of a further cloud without the id": {twoClouds, awsFolder + "tofu-state/edge/" + varsName, aws("aws_access_key", nil), "aws_access_key (Access key ID)"},
		"a unit of the first cloud, no id":         {unitWorld, "tofu-state/" + unitFix + "/" + varsName, unit("huawei_access_key"), "access_key (Access key ID)"},
		"a unit of the first cloud, no project":    {unitWorld, "tofu-state/" + unitFix + "/" + varsName, unit("huawei_project_id"), "project_id (Project ID)"},
		"the base of the first cloud, no secret":   {unitWorld, varsName, without(t, custodyTfvars(), map[string]interface{}{"huawei_secret_key": nil}), "secret_key (Secret access key)"},
	} {
		t.Run(name, func(t *testing.T) {
			w := c.world(t)
			awsRegion(w) // the region holds a whole key, and it does not count
			w.addCustody(map[string][]byte{c.file: c.body})
			before := maps.Clone(w.kv)
			ev, err := w.run()
			if err == nil || !strings.HasPrefix(err.Error(), "read the cloud keys of the custody bundle: "+c.file+" of the custody bundle: ") || !strings.Contains(err.Error(), "and not "+c.part+":") {
				t.Fatalf("want a refusal that names %s and the file, got %v", c.part, err)
			}
			w.noSecret(err.Error(), "the error")
			if len(ev) != 0 || len(w.probes) != 0 || len(w.plans) != 0 || len(w.pushes) != 0 || len(w.buckets) != 0 || len(w.repo.Commits()) != 0 || !reflect.DeepEqual(w.kv, before) {
				t.Errorf("a refused run asked, stored, moved, planned or committed: %q, %d probes, %d plans", ev, len(w.probes), len(w.plans))
			}
		})
	}
}

// A run that is past its plan gate has used the archive, so a later run of it
// is not stopped by what the archive holds.
func TestARunPastItsPlanGateDoesNotAskTheArchiveAgain(t *testing.T) {
	w := unitWorld(t)
	_, err := w.run()
	must(t, err)
	w.addCustody(map[string][]byte{varsName: without(t, custodyTfvars(), map[string]interface{}{"huawei_secret_key": nil})})
	_, err = w.run()
	must(t, err)
}

// When the region's Secret or the Sovereign's own path is the place a key is
// taken from, it is taken only whole there too, and the missing part is named.
func TestAKeyIsTakenOnlyWholeFromEveryPlace(t *testing.T) {
	for part, key := range map[string]string{"aws_access_key (Access key ID)": "aws-access-key-id", "aws_secret_key (Secret access key)": "aws-secret-access-key"} {
		w := twoClouds(t)
		keylessArchive(w)
		w.up[peerID].data[bringUpSecret][key] = "  "
		_, err := w.run()
		if err == nil || !strings.HasSuffix(err.Error(), "the key the cloud was created with lacks "+part) || w.kv[OwnKeyPath("aws")] != nil || w.plans[awsKeyName].n != 0 {
			t.Errorf("the region's Secret without %s: %v", key, err)
		}
	}
	for part, creds := range map[string]map[string]string{
		"aws_access_key (Access key ID)":                                     {"aws_secret_key": "stand-in-secret"},
		"aws_secret_key (Secret access key)":                                 {"aws_access_key": "stand-in-id", "aws_secret_key": " "},
		"aws_access_key (Access key ID), aws_secret_key (Secret access key)": standIns["huawei"],
	} {
		w := twoClouds(t)
		keylessArchive(w)
		setAwsKey(w, creds)
		before := maps.Clone(w.kv[OwnKeyPath("aws")])
		_, err := w.run()
		if err == nil || !strings.HasSuffix(err.Error(), "holds a value that is no whole cloud key: it lacks "+part) || strings.Contains(err.Error(), "stand-in") {
			t.Errorf("the own path without %s: %v", part, err)
		}
		if !reflect.DeepEqual(w.kv[OwnKeyPath("aws")], before) || w.plans[awsKeyName].n != 0 {
			t.Errorf("the own path without %s: the run wrote or planned", part)
		}
	}
}

// A unit that ran in another project gets the installation's own, and the
// evidence says so in one place, by the name of the unit and the variable. A
// unit that ran in the installation's own project is not spoken of.
func TestAUnitMovedToTheOwnProjectIsSaid(t *testing.T) {
	const said = "the bootstrap unit " + unitFix + " gets the installation's own huawei_project_id in place of another one its variables held"
	for project, times := range map[string]int{"stand-in-project": 1, ownKeyFix["project_id"]: 0} {
		w := unitWorld(t)
		w.addCustody(map[string][]byte{"tofu-state/" + unitFix + "/" + varsName: without(t, unitTfvars(), map[string]interface{}{"huawei_project_id": project})})
		ev, err := w.run()
		must(t, err)
		if got := strings.Count(strings.Join(ev, "\n"), said); got != times || strings.Contains(strings.Join(ev, "\n"), "stand-in-project") {
			t.Errorf("the evidence says %d times that the unit was moved, want %d: %q", got, times, ev)
		}
		if got := w.unitVars()["huawei_project_id"]; got != ownKeyFix["project_id"] {
			t.Error("the unit does not have the installation's own project")
		}
	}
}

// The same for a unit of a further cloud, whose pack here requires a project.
func TestAUnitOfAFurtherCloudMovedToTheOwnProjectIsSaid(t *testing.T) {
	const first = "      - {key: aws_access_key,"
	w := twoClouds(t)
	profile := strings.Replace(awsProfile(t), first, "      - {key: aws_project_id, label: Project, required: true}\n"+first, 1)
	if profile == awsProfile(t) {
		t.Fatal("the profile has no such line, so the test proves nothing")
	}
	w.packs["aws"]["profile.yaml"] = profile
	in := func(project string) []byte {
		doc, _ := asJSON(t, string(awsTfvars())).(map[string]interface{})
		doc["aws_project_id"] = project
		b, err := json.Marshal(doc)
		must(t, err)
		return b
	}
	w.addCustody(map[string][]byte{awsFolder + varsName: in("own-project"), awsFolder + "tofu-state/edge/" + varsName: in("stand-in-project")})
	ev, err := w.run()
	must(t, err)
	if len(ev) < 3 || strings.Count(ev[2], "the bootstrap unit edge gets the installation's own aws_project_id in place of another one its variables held") != 1 {
		t.Errorf("the evidence does not say that the unit was moved: %q", ev)
	}
	raw, _ := w.kv[GroupInputsPath("sovereign-base-r1-edge")]["variables"].(string)
	kept, _ := asJSON(t, raw).(map[string]interface{})
	if kept["aws_project_id"] != "own-project" || kept["aws_access_key"] != awsKeyFix["aws_access_key"] || kept["aws_secret_key"] != awsKeyFix["aws_secret_key"] {
		t.Error("the unit was not given the cloud's own key and project")
	}
}

// beyondFetch are the calls of tofu but the one that gets the pack's tree,
// which reads the Sovereign's own Git and holds no key: the check of the
// archive's keys needs the pack's profile before the first sub-step.
func (w *world) beyondFetch() [][]string {
	var out [][]string
	for _, a := range w.tofuArgs {
		if !strings.HasPrefix(a[len(a)-1], "-from-module=") {
			out = append(out, a)
		}
	}
	return out
}
