package bootstrapkit

// The cloud API domain the third cloud gives every region. It sat in the
// ConfigMap pack-substitutes of that pack's overlay, which no Kustomization
// substituted from (an audit of 22 December), so the chargeback slot, which
// reads ${CLOUD_API_DOMAIN} with no default, rendered an empty domain there.
// It is now a key of the pack's provider-variables, the ConfigMap the
// Kustomization bootstrap-kit substitutes from.

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/types"
)

// The slot input the third cloud lacked is present where the kit reads it, in
// the form the slot reads it.
func TestProviderPack_AWSWritesTheCloudAPIDomain(t *testing.T) {
	fsys := ppRead(t)
	built, err := ppFluxBuild(ppMem(t, fsys), "./"+ppProviders+"/aws/variables", nil, types.LoadRestrictionsNone)
	var docs []map[string]any
	for _, d := range built {
		if d["kind"] == "ConfigMap" {
			docs = append(docs, d)
		}
	}
	if err != nil || len(docs) != 1 || ppGet(docs[0], "metadata", "name") != "provider-variables" {
		t.Fatalf("aws/variables builds %d objects, not the one ConfigMap provider-variables (%v)", len(docs), err)
	}
	domain, _ := ppGet(docs[0], "data", "CLOUD_API_DOMAIN").(string)
	if !regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`).MatchString(domain) {
		t.Errorf("CLOUD_API_DOMAIN of aws is %q: a slot puts it after the service and the region of a host name, so it is a domain", domain)
	}
	// The reader: a slot of the shared kit that reads the cloud API domain
	// with no default, so a pack that writes nothing fails to render there.
	slots, _ := fs.Glob(fsys, ppKit+"/*.yaml")
	readers := 0
	for _, s := range slots {
		b, err := fs.ReadFile(fsys, s)
		if err == nil && strings.Contains(string(b), "${CLOUD_API_DOMAIN}") {
			readers++
		}
	}
	if readers == 0 {
		t.Errorf("no slot of the shared kit reads ${CLOUD_API_DOMAIN} with no default: the test lost its reader")
	}
}
