// Package clusterclass reads the cluster class files (ADR-0037) and serves the
// classes admitted on this Sovereign's cloud, each with the features its
// capability flags allow. A class file is catalogue data, like the cloud
// profile: the reference classes live in platform/cluster-classes/ with
// provider any, the class of one provider in
// infra/providers/<provider>/cluster-classes/. Every feature is listed for
// every class; a feature whose capability is false is marked not available
// with the reason, never left out.
package clusterclass

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

// ReferenceDir is the folder of the reference classes in the image
// (Containerfile: COPY platform/cluster-classes/).
const ReferenceDir = "/platform/cluster-classes"

// Flags are the capability flags every class file declares, in the order of
// platform/cluster-classes/schema.json.
var Flags = []string{
	"policy.k8s", "policy.cilium", "policy.l7", "policy.fqdn", "dataplane.kubeProxyFree",
	"gateway.cilium", "gateway.hostPort", "mesh.cilium", "encryption.wireguard",
	"observability.hubble", "node.daemonSets", "lb.noNodePort", "cilium.platformOwned",
}

var (
	kinds = map[string]bool{"reference": true, "managed-byo-cilium": true, "managed-native-cilium": true,
		"managed-chained": true, "managed-opaque": true}
	namePattern         = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	providerPattern     = regexp.MustCompile(`^(any|[a-z][a-z0-9-]*)$`)
	distributionPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
)

// Feature is one platform feature and whether the class allows it.
type Feature struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Available bool   `json:"available"`
	// Reason says why the feature is not available; empty when it is.
	Reason string `json:"reason,omitempty"`
}

// Class is one class file and the features it allows.
type Class struct {
	Name                string          `json:"name"`
	Kind                string          `json:"kind"`
	Provider            string          `json:"provider"`
	Distribution        string          `json:"distribution"`
	MayHostControlPlane bool            `json:"mayHostControlPlane"`
	Capabilities        map[string]bool `json:"capabilities"`
	Notes               string          `json:"notes,omitempty"`
	Features            []Feature       `json:"features"`
}

// file is the document of a class file as written.
type file struct {
	Name                string           `json:"name"`
	Kind                string           `json:"kind"`
	Provider            string           `json:"provider"`
	Distribution        string           `json:"distribution"`
	MayHostControlPlane *bool            `json:"mayHostControlPlane"`
	Capabilities        map[string]*bool `json:"capabilities"`
	Notes               string           `json:"notes"`
}

// Parse reads one class file the way the schema reads it: every required key,
// no other key, every flag a boolean, lb.noNodePort true.
func Parse(data []byte) (Class, error) {
	var f file
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return Class{}, err
	}
	switch {
	case !namePattern.MatchString(f.Name):
		return Class{}, fmt.Errorf("name %q is not a class name", f.Name)
	case !kinds[f.Kind]:
		return Class{}, fmt.Errorf("kind %q is not a class kind", f.Kind)
	case !providerPattern.MatchString(f.Provider):
		return Class{}, fmt.Errorf("provider %q is neither any nor a provider name", f.Provider)
	case !distributionPattern.MatchString(f.Distribution):
		return Class{}, fmt.Errorf("distribution %q is not a distribution name", f.Distribution)
	case f.MayHostControlPlane == nil:
		return Class{}, errors.New("mayHostControlPlane is not given")
	}
	c := Class{Name: f.Name, Kind: f.Kind, Provider: f.Provider, Distribution: f.Distribution,
		MayHostControlPlane: *f.MayHostControlPlane, Notes: f.Notes, Capabilities: map[string]bool{}}
	for _, k := range Flags {
		v := f.Capabilities[k]
		if v == nil {
			return Class{}, fmt.Errorf("capabilities.%s is not given", k)
		}
		c.Capabilities[k] = *v
	}
	if len(f.Capabilities) != len(Flags) {
		for k := range f.Capabilities {
			if _, ok := c.Capabilities[k]; !ok {
				return Class{}, fmt.Errorf("capabilities.%s is not a capability flag", k)
			}
		}
	}
	if !c.Capabilities["lb.noNodePort"] {
		return Class{}, errors.New("capabilities.lb.noNodePort is false: a class that needs a node port is not admitted (ADR-0026)")
	}
	c.Features = Features(c)
	return c, nil
}

// Load reads every class file: those of referenceDir, whose provider is any,
// and those of <providersDir>/<provider>/cluster-classes/, whose provider is
// the folder's. A file whose name is not its class name, and a class name
// with two files, are errors.
func Load(referenceDir, providersDir string) ([]Class, error) {
	ref, err := filepath.Glob(filepath.Join(referenceDir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	if len(ref) == 0 {
		return nil, fmt.Errorf("%s holds no class file", referenceDir)
	}
	packs, err := filepath.Glob(filepath.Join(providersDir, "*", "cluster-classes", "*.yaml"))
	if err != nil {
		return nil, err
	}
	seen := map[string]string{}
	var out []Class
	for _, path := range append(ref, packs...) {
		want := "any"
		if !strings.HasPrefix(path, filepath.Clean(referenceDir)+string(filepath.Separator)) {
			want = filepath.Base(filepath.Dir(filepath.Dir(path)))
		}
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return nil, err
		}
		c, err := Parse(data)
		switch {
		case err != nil:
			return nil, fmt.Errorf("%s: %w", path, err)
		case c.Name != strings.TrimSuffix(filepath.Base(path), ".yaml"):
			return nil, fmt.Errorf("%s: its name is %q, not the file name", path, c.Name)
		case c.Provider != want:
			return nil, fmt.Errorf("%s: its provider is %q, want %q, the provider of its folder", path, c.Provider, want)
		case seen[c.Name] != "":
			return nil, fmt.Errorf("the class %s has two files, %s and %s", c.Name, seen[c.Name], path)
		}
		seen[c.Name] = path
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Admitted returns the classes a region on provider may choose: those of
// provider any and those of provider.
func Admitted(classes []Class, provider string) []Class {
	out := []Class{}
	for _, c := range classes {
		if c.Provider == "any" || c.Provider == provider {
			out = append(out, c)
		}
	}
	return out
}

// binding is a feature and the capability flag it needs.
type binding struct {
	id, title, flag, without string
}

// bindings are the features that follow one capability flag (ADR-0037).
var bindings = []binding{
	{"organization-workloads", "Organization workloads behind default deny and the Organization fence", "policy.cilium",
		"the class is refused for Organizations"},
	{"dns-egress", "Egress rules by DNS name", "policy.fqdn",
		"egress to a DNS name is shown as internet on port 443, a weaker guarantee"},
	{"l7-rules", "Layer-7 (HTTP) rules", "policy.l7", "HTTP rules are left out"},
	{"multi-region", "Placement across regions, database pairs and global Services", "mesh.cilium",
		"one region only: no placement across regions, no database pair, no global Service"},
	{"gateway", "Public endpoints through the cilium Gateway", "gateway.cilium", "the class is refused for public endpoints"},
	{"edge-listeners", "Edge pool listeners on port 443 of the chosen nodes", "gateway.hostPort",
		"a provider load balancer that targets pods is needed, else the class is refused for public endpoints"},
	{"encryption-in-transit", "Encryption in transit between nodes", "encryption.wireguard",
		"no claim of encryption in transit is made"},
	{"flows", "Flow panels", "observability.hubble", "flows are not recorded on this class"},
}

// Features returns every feature, the Sovereign control plane first, each
// marked available or not with the reason.
func Features(c Class) []Feature {
	var off []string
	for _, k := range Flags {
		if !c.Capabilities[k] {
			off = append(off, k)
		}
	}
	cp := Feature{ID: "control-plane", Title: "Sovereign control plane", Available: c.MayHostControlPlane && len(off) == 0}
	// The reason names each cause that holds, and claims nothing of the other
	// features: those say for themselves whether the class may have them.
	var why []string
	if !c.MayHostControlPlane {
		why = append(why, "the class file sets mayHostControlPlane to false")
	}
	if len(off) > 0 {
		why = append(why, "false on this class: "+strings.Join(off, ", ")+"; the control plane needs every capability")
	}
	cp.Reason = strings.Join(why, "; ")
	out := []Feature{cp}
	for _, b := range bindings {
		f := Feature{ID: b.id, Title: b.title, Available: c.Capabilities[b.flag]}
		if !f.Available {
			f.Reason = b.flag + " is false on this class: " + b.without
		}
		out = append(out, f)
	}
	return out
}

// Routes serves the class route over the two class folders.
type Routes struct{ referenceDir, providersDir string }

// New returns the route over referenceDir and providersDir.
func New(referenceDir, providersDir string) *Routes {
	return &Routes{referenceDir: referenceDir, providersDir: providersDir}
}

// Sovereign serves GET /api/v1/sovereign/cluster-classes: the classes admitted
// on this Sovereign's cloud (cloudprofile.ProviderEnv), with their features.
func (rt *Routes) Sovereign(w http.ResponseWriter, _ *http.Request) {
	provider := strings.TrimSpace(os.Getenv(cloudprofile.ProviderEnv))
	if provider == "" {
		write(w, http.StatusServiceUnavailable, map[string]string{"error": "cloud-provider-missing",
			"detail": cloudprofile.ProviderEnv + " is not set: the cloud of this Sovereign is not known"})
		return
	}
	classes, err := Load(rt.referenceDir, rt.providersDir)
	if err != nil {
		write(w, http.StatusInternalServerError, map[string]string{"error": "cluster-class-invalid", "detail": err.Error()})
		return
	}
	write(w, http.StatusOK, map[string]any{"provider": provider, "classes": Admitted(classes, provider)})
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
