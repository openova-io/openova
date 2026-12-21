package bootstrapkit

// The kit keys a provider pack gives every region of its cloud: the optional
// ConfigMap flux-system/pack-substitutes, an entry of the pack's overlay
// (clusters/_template/providers/<pack>/pack-substitutes.yaml). The third
// cloud's pack wrote no cloud API domain and no upstream resolvers, so a slot
// that every region runs had nothing to read there.

import (
	"fmt"
	"io/fs"
	"net"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const ppPackSubstitutesFile = "pack-substitutes.yaml"

// ppPackSubstitutes checks one pack's kit keys: one ConfigMap named
// pack-substitutes in flux-system whose every value is set.
func ppPackSubstitutes(fsys fs.FS, pack, file string) []string {
	docs, err := ppReadDocs(fsys, file)
	if err != nil || len(docs) != 1 {
		return []string{fmt.Sprintf("the overlay %s lists %s, which is not one document (%v)", pack, ppPackSubstitutesFile, err)}
	}
	d := docs[0]
	if d["kind"] != "ConfigMap" || ppGet(d, "metadata", "name") != "pack-substitutes" || ppGet(d, "metadata", "namespace") != "flux-system" {
		return []string{fmt.Sprintf("the overlay %s lists %s, which is not the ConfigMap flux-system/pack-substitutes", pack, ppPackSubstitutesFile)}
	}
	data, ok := ppGet(d, "data").(map[string]any)
	if !ok || len(data) == 0 {
		return []string{fmt.Sprintf("the kit keys of %s carry no data", pack)}
	}
	var problems []string
	for k, v := range data {
		if s, ok := v.(string); !ok || strings.TrimSpace(s) == "" {
			problems = append(problems, fmt.Sprintf("the kit key %s of %s is empty: a slot that reads it with no default would render nothing", k, pack))
		}
	}
	return problems
}

// The slot inputs the third cloud lacked are present in what its pack writes,
// in the form the slots read them.
func TestProviderPack_AWSWritesTheCloudAPIDomainAndTheResolvers(t *testing.T) {
	fsys := ppRead(t)
	file := ppProviders + "/aws/" + ppPackSubstitutesFile
	if p := ppPackSubstitutes(fsys, "aws", file); len(p) > 0 {
		t.Fatal(strings.Join(p, "\n"))
	}
	docs, _ := ppReadDocs(fsys, file)
	domain, _ := ppGet(docs[0], "data", "CLOUD_API_DOMAIN").(string)
	if !regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`).MatchString(domain) {
		t.Errorf("CLOUD_API_DOMAIN of aws is %q: a slot puts it after the service and the region of a host name, so it is a domain", domain)
	}
	resolvers, _ := ppGet(docs[0], "data", "UPSTREAM_RESOLVERS_YAML").(string)
	var list []string
	if err := yaml.Unmarshal([]byte(resolvers), &list); err != nil || len(list) == 0 {
		t.Errorf("UPSTREAM_RESOLVERS_YAML of aws is %q: it is a YAML list of address ranges (%v)", resolvers, err)
	}
	for _, c := range list {
		if _, _, err := net.ParseCIDR(c); err != nil {
			t.Errorf("UPSTREAM_RESOLVERS_YAML of aws names %q, which is not an address range: %v", c, err)
		}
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
