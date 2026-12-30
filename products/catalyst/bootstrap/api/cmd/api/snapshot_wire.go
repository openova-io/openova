package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
)

// newSnapshots builds the daily posture snapshot of the compliance plane
// (CMP-131): the posture of the cluster every compliance route of this
// Sovereign reads (Deps.Sovereign of h.CompliancePosture), the decisions of that cluster
// from the informer cache of h, committed to the fleet repository with the
// commit library of package intent (intentGitConfig). Without that
// configuration routes R16 and R20 answer 503 and no snapshot is taken.
// With it, the timer of the snapshot runs until ctx ends: the process's
// context in production (main's, which ends with the process), getenv
// os.Getenv. A tick during the drain of a shutdown commits at most the file
// of the day, which Gitea writes whole, and the next Pod then finds it (409).
func newSnapshots(ctx context.Context, log *slog.Logger, h *handler.Handler, getenv func(string) string) *compliance.Snapshots {
	var store compliance.Lister
	if f := h.K8sCache(); f != nil {
		store = f
	}
	src := decisions.NewSource(store)
	fqdn := strings.TrimSpace(getenv("SOVEREIGN_FQDN"))
	s := &compliance.Snapshots{FQDN: fqdn, Sovereign: h.CompliancePosture().Sovereign, Log: log,
		Decisions: func(t compliance.Target, now time.Time) (compliance.DecisionCounts, error) {
			return decisionCounts(src, t, now)
		}}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		var w *gitwrite.Client
		if w, err = gitwrite.New(cfg); err == nil {
			s.Git, s.CommitOf = w, commitOf(cfg, gitwrite.FleetEvidence(fqdn).Robot)
		}
	}
	if err != nil {
		log.Warn("compliance snapshot: the commit library is not configured; no snapshot is taken", "err", err)
		return s
	}
	s.Start(ctx)
	return s
}

// decisionCounts counts the decisions of the target's cluster at now by
// state: waivers active and pending, remediation requests open and overdue,
// a request read with the measurement of that cluster (decisions.Source.States).
// It returns the error of decisions not read (no informer cache, a cluster
// or a kind the cache does not hold, a decision that does not parse): the
// snapshot then holds no decision counts rather than zeros it did not measure.
func decisionCounts(src *decisions.Source, t compliance.Target, now time.Time) (compliance.DecisionCounts, error) {
	var n compliance.DecisionCounts
	var m decisions.Measure
	if t.Model != nil {
		m = t.Model
	}
	states, err := src.States(t.Cluster, m, now)
	if err != nil {
		return n, err
	}
	for _, st := range states {
		switch st {
		case decisions.StateActive:
			n.Active++
		case decisions.StatePending:
			n.Pending++
		case decisions.StateOpen:
			n.RemediationOpen++
		case decisions.StateOverdue:
			n.RemediationOverdue++
		}
	}
	return n, nil
}

// commitOf names the commit of the fleet repository's branch that last
// changed a file, read from Gitea's list of the commits of a path with the
// token of robot. The commit library has no such read.
func commitOf(cfg gitwrite.Config, robot string) func(context.Context, string) (string, error) {
	hc := &http.Client{Timeout: 15 * time.Second}
	r := compliance.FleetRepo
	base := strings.TrimRight(cfg.BaseURL, "/") + "/api/v1/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name) + "/commits?"
	return func(ctx context.Context, path string) (string, error) {
		token, err := cfg.Tokens.Token(ctx, robot)
		if err != nil {
			return "", err
		}
		q := url.Values{"sha": {r.Branch}, "path": {path}, "limit": {"1"}, "stat": {"false"}, "verification": {"false"}, "files": {"false"}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+q.Encode(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "token "+token)
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("gitea: the commits of %s: HTTP %d", path, resp.StatusCode)
		}
		var commits []struct {
			SHA string `json:"sha"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&commits); err != nil {
			return "", fmt.Errorf("gitea: the commits of %s: %w", path, err)
		}
		if len(commits) == 0 || commits[0].SHA == "" {
			return "", fmt.Errorf("gitea: no commit changed %s", path)
		}
		return commits[0].SHA, nil
	}
}
