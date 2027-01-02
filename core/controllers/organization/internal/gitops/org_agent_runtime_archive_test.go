package gitops

// The archive of the database of an Organization's agent runtime.

import (
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
)

func archivedRuntime(id string) *AgentRuntimeInputs {
	in := sampleAgentRuntime()
	in.Archive, in.ArchiveRegion, in.OrganizationID = true, "region-a", id
	return in
}

// The release takes the bucket and the endpoint from the Secret the secret store
// writes for this Organization alone, and the region of the installation.
func TestAgentRuntime_DatabaseHasAnArchive(t *testing.T) {
	t.Parallel()
	out := runtimeRender(t, "acme", archivedRuntime("id-1"), nil)
	cnpg, _ := releaseOf(t, out).Spec.Values["cnpg"].(map[string]any)
	if want := map[string]any{"backup": map[string]any{"region": "region-a", "objectStore": map[string]any{"secretName": "bp-kagent-backup-store"}}}; !reflect.DeepEqual(cnpg, want) {
		t.Errorf("values.cnpg %v, want %v", cnpg, want)
	}
	var hr struct {
		Spec struct {
			ValuesFrom []map[string]any `json:"valuesFrom"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out[SharedHostAppsDir+"/"+AgentRuntimeDoc], &hr); err != nil {
		t.Fatal(err)
	}
	from := func(key string) map[string]any {
		return map[string]any{"kind": "Secret", "name": "bp-kagent-backup-store", "valuesKey": key,
			"targetPath": "cnpg.backup.objectStore." + key, "optional": true}
	}
	if want := []map[string]any{from("bucket"), from("endpoint")}; !reflect.DeepEqual(hr.Spec.ValuesFrom, want) {
		t.Errorf("valuesFrom %v, want %v", hr.Spec.ValuesFrom, want)
	}

	var es struct {
		Kind     string `json:"kind"`
		Metadata struct{ Name, Namespace string }
		Spec     struct {
			SecretStoreRef map[string]string `json:"secretStoreRef"`
			Target         struct{ Name string }
			Data           []struct {
				SecretKey string            `json:"secretKey"`
				RemoteRef map[string]string `json:"remoteRef"`
			} `json:"data"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out[SharedHostAppsDir+"/"+AgentRuntimeBackupDoc], &es); err != nil {
		t.Fatal(err)
	}
	if es.Kind != "ExternalSecret" || es.Metadata.Name != orgruntime.BackupSecret || es.Metadata.Namespace != "acme" ||
		es.Spec.Target.Name != orgruntime.BackupSecret || es.Spec.SecretStoreRef["name"] != "openbao-backup" {
		t.Errorf("the login is delivered by %+v", es)
	}
	got := map[string]string{}
	for _, d := range es.Spec.Data {
		got[d.SecretKey] = d.RemoteRef["property"]
		if d.RemoteRef["key"] != orgruntime.BackupKey("acme", "id-1") {
			t.Errorf("%s is read from %q", d.SecretKey, d.RemoteRef["key"])
		}
	}
	if want := map[string]string{"s3-access-key": "access-key-id", "s3-secret-key": "secret-access-key", "s3-region": "region",
		"bucket": "bucket", "endpoint": "endpoint"}; !reflect.DeepEqual(got, want) {
		t.Errorf("keys %v, want %v", got, want)
	}
	if !strings.Contains(string(out[SharedHostAppsDir+"/kustomization.yaml"]), AgentRuntimeBackupDoc) {
		t.Error("the home region's index does not list the login")
	}
	for path := range out {
		if strings.HasSuffix(path, "/"+AgentRuntimeBackupDoc) && path != SharedHostAppsDir+"/"+AgentRuntimeBackupDoc {
			t.Errorf("%s holds the login outside the home region", path)
		}
	}
}

// Without buckets of the installation's own nothing of an archive is rendered;
// with them a release without a region is refused, as the chart would.
func TestAgentRuntime_ArchiveNeedsBucketsAndARegion(t *testing.T) {
	t.Parallel()
	out := runtimeRender(t, "acme", sampleAgentRuntime(), nil)
	if _, there := out[SharedHostAppsDir+"/"+AgentRuntimeBackupDoc]; there || strings.Contains(string(out[SharedHostAppsDir+"/"+AgentRuntimeDoc]), "backup") {
		t.Error("an archive is rendered without buckets")
	}
	in := archivedRuntime("id-1")
	in.ArchiveRegion = " "
	if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "region") {
		t.Errorf("an archive without a region: %v", err)
	}
}

// An Organization made again under an old name reads another login.
func TestAgentRuntime_ArchiveIsOfOneLife(t *testing.T) {
	t.Parallel()
	doc := SharedHostAppsDir + "/" + AgentRuntimeBackupDoc
	first, second := runtimeRender(t, "acme", archivedRuntime("id-1"), nil)[doc], runtimeRender(t, "acme", archivedRuntime("id-2"), nil)[doc]
	if string(first) == string(second) {
		t.Error("two Organizations of one name read one login")
	}
}
