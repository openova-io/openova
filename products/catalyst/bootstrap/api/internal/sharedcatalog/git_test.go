package sharedcatalog

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

// fakeGit holds files by "org/repo/path"; fail is a place that cannot be read.
type fakeGit struct {
	files map[string]string
	fail  string
}

func (g fakeGit) GetFile(_ context.Context, org, repo, _, path string) (gitea.File, error) {
	at := org + "/" + repo + "/" + path
	if at == g.fail {
		return gitea.File{}, errors.New("the server is down")
	}
	body, ok := g.files[at]
	if !ok {
		return gitea.File{}, gitea.ErrFileNotFound
	}
	return gitea.File{ContentBase64: base64.StdEncoding.EncodeToString([]byte(body))}, nil
}

func TestFromGit(t *testing.T) {
	order := []string{
		"catalog-sovereign/bp-x/blueprint.yaml", "catalog-sovereign/x/blueprint.yaml",
		"openova/openova/platform/x/blueprint.yaml", "openova/openova/products/x/blueprint.yaml",
		"public/bp-x/blueprint.yaml", "public/x/blueprint.yaml",
	}
	files := map[string]string{}
	for i := len(order) - 1; i >= 0; i-- { // each place wins over all behind it
		files[order[i]] = "at: " + order[i]
		doc, err := FromGit(context.Background(), fakeGit{files: files}, "public", "bp-x")
		if err != nil || doc["at"] != order[i] {
			t.Errorf("got %v, %v; want the card of %s", doc, err, order[i])
		}
	}
	// The live card is read as the catalog service reads it: its library takes yes for true.
	served := fakeGit{files: map[string]string{order[0]: "flag: yes"}}
	if doc, err := FromGit(context.Background(), served, "public", "bp-x"); err != nil || doc["flag"] != true {
		t.Errorf("got %v, %v; want the flag as the catalog serves it: true", doc, err)
	}
	if doc, err := FromGit(context.Background(), fakeGit{}, "public", "bp-x"); doc != nil || err != nil {
		t.Errorf("a card that is nowhere: got %v, %v; want nil, nil", doc, err)
	}
	for name, tc := range map[string]struct {
		git  Git
		want string
	}{
		"no Git":     {nil, "not configured"},
		"down":       {fakeGit{fail: order[4]}, "get public/bp-x/blueprint.yaml: the server is down"},
		"not YAML":   {fakeGit{files: map[string]string{order[0]: "\t:"}}, "parse catalog-sovereign/bp-x"},
		"empty file": {fakeGit{files: map[string]string{order[0]: "\n"}}, "holds no Blueprint"},
	} {
		if doc, err := FromGit(context.Background(), tc.git, "public", "bp-x"); doc != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, %v; want an error with %q", name, doc, err, tc.want)
		}
	}
}
