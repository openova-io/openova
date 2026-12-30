package firstboot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEveryConsumerOfTheLoginReadsTheComposedKey names every reader of the release
// registry's login on the node. The program writes the line loginVariable=<B> into the
// placed seed (seedName); the seed step makes Secret flux-system/bootstrap-seed from that
// file with --from-env-file, and every other consumer takes the key from there. The
// composed bytes are the template's (TestComposedLoginIsWhatTheTemplateWrites), so each
// consumer gets what it got from the template as long as it still reads this key from this
// file: that is what each row holds.
func TestEveryConsumerOfTheLoginReadsTheComposedKey(t *testing.T) {
	repo := filepath.Join("..", "..", "..", "..", "..")
	consumers := []struct{ who, file, reads string }{
		{"the seed step makes Secret bootstrap-seed from the placed seed",
			"core/cmd/sovereign-ops/internal/firstboot/steps.go",
			`"bootstrap-seed", "--from-env-file="+filepath.Join(dir, "` + seedName + `")`},
		{"the seed Job copies the key into Secret ghcr-pull and fails hard without it",
			"clusters/_template/bootstrap-secrets/seed/job.yaml",
			loginVariable + " flux-system ghcr-pull .dockerconfigjson data"},
		{"Kustomization bootstrap-secrets substitutes it into Secret ghcr-pull",
			"clusters/_template/bootstrap-secrets/ghcr-pull.yaml",
			"${" + loginVariable + "}"},
		{"the acceptance suite expects bootstrap-seed to carry it",
			"tests/acceptance/sovereign/internal/suite/check_parent_release_test.go",
			loginVariable},
		{"the release step's test expects bootstrap-seed to carry it",
			"core/cmd/sovereign-ops/internal/release/release_test.go",
			loginVariable},
	}
	for _, c := range consumers {
		body, err := os.ReadFile(filepath.Join(repo, c.file)) // #nosec G304 -- a fixed list of repository files
		if err != nil {
			t.Errorf("%s: %v", c.who, err)
			continue
		}
		if !strings.Contains(strings.Join(strings.Fields(string(body)), " "), c.reads) {
			t.Errorf("%s: %s no longer reads %q", c.who, c.file, c.reads)
		}
	}
}
