package launchapp

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ErrAmbiguous: more than one Organization goes by this name, so none of them
// is taken: an address must never be the one of another Organization.
var ErrAmbiguous = errors.New("more than one Organization has this name")

// OrgRecord returns the one Organization object of items that slug names: by
// spec.slug, the object's name, its subdomain (the first label of its console
// host, which is what a session carries) or its tenant id. The whole list is
// read before an object is taken, so the order of the list decides nothing.
//
// A legacy Application names its Organization by the namespace, org-<slug> or
// org-<tenant id>. With namespaceForm that shorter name is tried too, but only
// when no object has the name as it stands: org-foo may be an Organization of
// its own beside foo. No object at all is (nil, nil).
func OrgRecord(items []unstructured.Unstructured, slug string, namespaceForm bool) (*unstructured.Unstructured, error) {
	want := plain(slug)
	found, err := oneNamed(items, want)
	if found != nil || err != nil || !namespaceForm {
		return found, err
	}
	bare, prefixed := strings.CutPrefix(want, "org-")
	if !prefixed {
		return nil, nil
	}
	return oneNamed(items, bare)
}

func oneNamed(items []unstructured.Unstructured, want string) (*unstructured.Unstructured, error) {
	if want == "" {
		return nil, nil
	}
	var found *unstructured.Unstructured
	for i := range items {
		if !slices.Contains(namesOf(&items[i]), want) {
			continue
		}
		if found != nil {
			return nil, ErrAmbiguous
		}
		found = &items[i]
	}
	return found, nil
}

func namesOf(o *unstructured.Unstructured) []string {
	slug, _, _ := unstructured.NestedString(o.Object, "spec", "slug")
	subdomain, _, _ := unstructured.NestedString(o.Object, "spec", "tenantPublic", "subdomain")
	return []string{plain(slug), plain(o.GetName()), plain(subdomain), plain(o.GetLabels()["openova.io/tenant-id"])}
}

func plain(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// dnsName is a plain DNS name: labels of a-z, 0-9 and the hyphen, joined by
// dots. Nothing that ends a host in a URL (/ # ? \ @ :) is in it.
var dnsName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// HostBelongsTo reports whether host is a plain DNS name that is the
// Organization's own domain or lies under it. The host is built from the text
// of a Blueprint, which anyone may write: "elsewhere.example/x.<domain>" ends
// in the domain and opens another host. A Blueprint may also name an address of
// the installation; that one is not an Organization's to open.
func HostBelongsTo(host, orgDomain string) bool {
	return orgDomain != "" && len(host) <= 253 && dnsName.MatchString(host) &&
		(host == orgDomain || strings.HasSuffix(host, "."+orgDomain))
}

// OrgDomain is the domain suffix of the Organization obj describes, its
// subdomain (else its slug, else its name) under its parent domain. "" when it
// has no parent domain, never a partial string: the caller then falls back to
// the domain of the Sovereign.
func OrgDomain(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	field := func(path ...string) string {
		s, _, _ := unstructured.NestedString(obj.Object, path...)
		return plain(s)
	}
	parent := field("spec", "tenantPublic", "parentDomain")
	for _, sub := range []string{field("spec", "tenantPublic", "subdomain"), field("spec", "slug"), plain(obj.GetName())} {
		if parent != "" && sub != "" {
			return sub + "." + parent
		}
	}
	return ""
}
