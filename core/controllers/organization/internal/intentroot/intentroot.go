// Package intentroot keeps the placeholder file of the fleet intent path
// (CTL-120; contract C4, docs/contracts/C4-git-layout-and-commit-library.md).
//
// The Flux Kustomization sovereign-intent of the writer region
// (clusters/_template/sovereign-region/base/intent-kustomization.yaml)
// applies clusters/<fqdn>/intent/ of the Sovereign region repo. Flux fails
// on a missing path, so the folder always holds clusters/<fqdn>/intent/
// intent-root.yaml: a ConfigMap intent-root in flux-system with no data,
// committed once with the gitwrite scope fleet-intent and never deleted.
package intentroot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// Name and Namespace name the placeholder ConfigMap.
	Name      = "intent-root"
	Namespace = "flux-system"

	// summary is the first line of the commit message.
	summary = "intent: add the placeholder of the fleet intent path"
)

// Path returns the repository path of the placeholder of one Sovereign.
func Path(sovereignFQDN string) string {
	return "clusters/" + sovereignFQDN + "/intent/" + Name + ".yaml"
}

// Manifest returns the placeholder ConfigMap as the bytes of its file: no
// data, the label app.kubernetes.io/managed-by: flux and the annotation
// catalyst.openova.io/change-id that every intent object carries; keys
// sorted, two-space YAML, one trailing newline.
func Manifest(changeID string) ([]byte, error) {
	return yaml.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":        Name,
			"namespace":   Namespace,
			"labels":      map[string]any{"app.kubernetes.io/managed-by": "flux"},
			"annotations": map[string]any{"catalyst.openova.io/change-id": changeID},
		},
	})
}

// Ensure commits the placeholder of sovereignFQDN into repo with the scope
// gitwrite.FleetIntent and IfMatch gitwrite.AbsentSHA. A conflict means the
// file exists already, and is success: an existing placeholder is never
// rewritten. Every other error of the commit is returned. An FQDN that is
// empty, "." or "..", or holds a "/" returns gitwrite.ErrInvalid before any
// call to w.
func Ensure(ctx context.Context, w gitwrite.Writer, repo gitwrite.Repo, sovereignFQDN string) error {
	return ensure(ctx, w, repo, sovereignFQDN, gitwrite.NewChangeID())
}

func ensure(ctx context.Context, w gitwrite.Writer, repo gitwrite.Repo, sovereignFQDN, changeID string) error {
	if sovereignFQDN == "" || sovereignFQDN == "." || sovereignFQDN == ".." || strings.Contains(sovereignFQDN, "/") {
		return fmt.Errorf("%w: %q is not a Sovereign FQDN", gitwrite.ErrInvalid, sovereignFQDN)
	}
	content, err := Manifest(changeID)
	if err != nil {
		return fmt.Errorf("intentroot: render the placeholder: %w", err)
	}
	_, err = w.Commit(ctx, gitwrite.Change{
		Scope: gitwrite.FleetIntent(sovereignFQDN),
		Repo:  repo,
		Files: []gitwrite.FileChange{{
			Path:    Path(sovereignFQDN),
			Op:      gitwrite.OpUpsert,
			Content: content,
			IfMatch: gitwrite.AbsentSHA,
		}},
		Summary:  summary,
		ChangeID: changeID,
		Via:      gitwrite.ViaController,
	})
	if err == nil || gitwrite.IsConflict(err) {
		return nil
	}
	return fmt.Errorf("intentroot: commit %s: %w", Path(sovereignFQDN), err)
}

// Retry bounds the waits between the tries of EnsureRetrying: First after
// the first failed try, then doubled after each failed try, at most Max.
type Retry struct {
	First time.Duration
	Max   time.Duration
}

// DefaultRetry is the retry of the organization-controller's start-up. The
// repository may not exist yet when the controller starts on a new
// Sovereign: the Gitea chart's Job and the first Organization's reconcile
// create it.
var DefaultRetry = Retry{First: 5 * time.Second, Max: 5 * time.Minute}

// final reports whether err is one that a new try cannot change: the
// errors gitwrite returns before any network call.
func final(err error) bool {
	return errors.Is(err, gitwrite.ErrInvalid) || errors.Is(err, gitwrite.ErrForbiddenPath) || errors.Is(err, gitwrite.ErrSecretContent)
}

// EnsureRetrying calls Ensure until it returns nil, and returns nil then.
// It returns the error of Ensure at once when no new try can change it
// (gitwrite.ErrInvalid, gitwrite.ErrForbiddenPath, gitwrite.ErrSecretContent),
// and ctx.Err() when ctx ends first. Every other failed try is logged with
// the wait before the next one.
func EnsureRetrying(ctx context.Context, w gitwrite.Writer, repo gitwrite.Repo, sovereignFQDN string, r Retry, log logr.Logger) error {
	if r.First <= 0 || r.Max < r.First {
		return fmt.Errorf("%w: retry needs 0 < First <= Max, got First %s and Max %s", gitwrite.ErrInvalid, r.First, r.Max)
	}
	wait := r.First
	for {
		err := Ensure(ctx, w, repo, sovereignFQDN)
		if err == nil {
			log.Info("the placeholder of the fleet intent path is in the repository",
				"path", Path(sovereignFQDN), "repo", repo.Owner+"/"+repo.Name)
			return nil
		}
		if final(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Error(err, "the placeholder of the fleet intent path is not committed yet; trying again",
			"path", Path(sovereignFQDN), "repo", repo.Owner+"/"+repo.Name, "wait", wait.String())
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		wait *= 2
		if wait > r.Max {
			wait = r.Max
		}
	}
}
