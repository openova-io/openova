package intent

import (
	"context"
	"errors"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// Applications returns the Application files of org's repository as Git holds them, by name: every .yaml or
// .yml file of ApplicationsDir that parses as an object. A repository without the folder holds none. It reads
// what readEpochs reads, so a caller that rebuilds a projection from the Organization's decisions sees the
// Contexts the duplicate rule saw.
func Applications(ctx context.Context, d Deps, org string) ([]*unstructured.Unstructured, error) {
	apps, _, err := ApplicationFiles(ctx, d, org)
	return apps, err
}

// ApplicationFiles is Applications together with the paths of the files it leaves out because they do not
// parse, for a caller to whom such a file is no absence: nobody can tell what it would install.
func ApplicationFiles(ctx context.Context, d Deps, org string) (apps []*unstructured.Unstructured, unread []string, err error) {
	scope, repo := gitwrite.OrgIntent(org), TenantRepo(org)
	entries, err := d.Git.List(ctx, scope, repo, ApplicationsDir)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, en := range entries {
		if en.IsDir || (!strings.HasSuffix(en.Path, ".yaml") && !strings.HasSuffix(en.Path, ".yml")) {
			continue
		}
		b, _, err := d.Git.Read(ctx, scope, repo, en.Path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue // removed between the listing and the read: the repository no longer holds it
		}
		if err != nil {
			return nil, nil, err
		}
		if o, ok := parseFile(b); ok {
			apps = append(apps, o)
		} else if yaml.Unmarshal(b, &map[string]any{}) != nil { // an empty file is none
			unread = append(unread, en.Path)
		}
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].GetName() < apps[j].GetName() })
	return apps, unread, nil
}
