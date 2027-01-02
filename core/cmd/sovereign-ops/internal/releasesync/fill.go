package releasesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// A region that is added to a Sovereign after the hand-over has a registry of
// its own (ADR-0048, ADR-0086), which begins empty.
// Its document says SOVEREIGN_REGISTRY_FILL true, and release-sync fills that
// registry from the one of the writer region. Both have one name,
// LOCAL_REGISTRY_HOST. What tells them apart is the address: the CronJob
// resolves with the resolvers of its node (dnsPolicy Default), where the name
// is the writer region's, and the region's own registry is dialled at the load
// balancer address of its own gateway (closure-copy --to-dial). Each has its
// own login: the pull login of the region reads, the robot of release-sync
// writes.
//
// The first run that finds the whole running release in the own registry, each
// image by its digest, writes the mark. bp-harbor reads it and only then leads
// the region's nodes and Pods to the own registry; until then they pull from
// the writer region, so nothing waits for the copy and nothing is led to a
// registry that lacks an image. Later releases come from the writer as well.

// WriterAuthFile is where the CronJob mounts the pull login of the region, the
// Secret flux-system/ghcr-pull: with it the writer region's registry is read.
const WriterAuthFile = "/var/run/release-sync/writer/config.json"

const (
	fillKey = "SOVEREIGN_REGISTRY_FILL"
	// gatewayPath is the region's own gateway Service, crossRegion.gatewayService
	// of bp-harbor: its load balancer address, never its ClusterIP, which
	// answers on a gateway node only.
	gatewayPath = "/api/v1/namespaces/kube-system/services/cilium-gateway-cilium-gateway"
	// markPath is the ConfigMap of the mark. clusters/_template/release-sync
	// declares it once; filledValues are values of bp-harbor (slot 19).
	markPath     = "/api/v1/namespaces/flux-system/configmaps/registry-filled"
	markKey      = "values.yaml"
	filledValues = "crossRegion:\n  filled: true\n"
)

// Region is what a fill needs of the region's own cluster besides its nodes.
type Region interface {
	Cluster
	// Gateway is the load balancer address of the region's own gateway.
	Gateway(ctx context.Context) (string, error)
	// Filled tells whether the mark is written.
	Filled(ctx context.Context) (bool, error)
	// MarkFilled writes the mark.
	MarkFilled(ctx context.Context) error
}

// fillFlags are the flags of closure-copy for a region whose registry is
// filled from the writer region's: f, the flags of the same Sovereign without
// an origin, with the writer's registry as the origin.
func fillFlags(f flagSet, host, releasePath, ownLogin, writerLogin, gateway string) flagSet {
	ca := slices.Index(f.local, "--to-ca")
	f.origin = f.self
	f.self = nil
	chain := []string{}
	if ca >= 0 {
		chain = f.local[ca : ca+2]
	}
	f.local = slices.Concat([]string{"--to", host, "--to-dial", net.JoinHostPort(gateway, "443"), "--to-auth-file", ownLogin,
		"--auth-file", writerLogin, "--release-path", releasePath}, chain)
	return f
}

// fill makes the region's own registry hold the whole running release and then
// writes the mark. While the mark is missing every run copies what is missing
// and checks every artifact in the own registry; with the mark the bill of
// materials, which a copy writes last, stands for the release.
func fill(ctx context.Context, c Config, cl registryClosure, k Region, log io.Writer) ([]string, error) {
	if c.Running == "" {
		return nil, errors.New("RELEASE_RUNNING_VERSION is empty: the version this region runs is unknown, so its registry is not filled yet")
	}
	marked, err := k.Filled(ctx)
	if err != nil {
		return nil, err
	}
	if marked {
		_, err := cl.read(ctx, cl.args([]string{"--verify-only", "--version", c.Running}, cl.flags.local), log)
		if err == nil {
			return nil, nil
		}
		if !errors.Is(err, closure.ErrNoRelease) {
			return nil, fmt.Errorf("the release %s of the region's own registry: %w", c.Running, err)
		}
	}
	nodes, err := k.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	platforms := platformsOf(nodes)
	if err := cl.Copy(ctx, c.Running, platforms); err != nil {
		return nil, fmt.Errorf("the release %s is not whole in the region's own registry yet, its nodes and Pods stay at the writer region's: %w", c.Running, err)
	}
	evidence, _ := say(log, "the region's own registry holds the whole release %s, each artifact by its digest, copied from the writer region's", c.Running)
	if err := channelAsWriter(ctx, c, cl, platforms); err != nil {
		return evidence, err
	}
	if marked {
		return evidence, nil
	}
	if err := k.MarkFilled(ctx); err != nil {
		return evidence, err
	}
	more, _ := say(log, "marked the region's own registry as filled: its nodes and Pods are led to it from now on")
	return append(evidence, more...), nil
}

// channelAsWriter sets the channel tag of the own registry, which the cutover
// sets in the others, when there is none and the writer's names the release
// that runs.
func channelAsWriter(ctx context.Context, c Config, cl registryClosure, platforms []string) error {
	if _, present, err := cl.Local(ctx, c.Channel); err != nil || present {
		return err
	}
	rel, err := cl.Read(ctx, c.Channel)
	if errors.Is(err, closure.ErrNoRelease) || (err == nil && rel.Version != c.Running) {
		return nil
	}
	if err != nil {
		return err
	}
	return cl.MoveChannel(ctx, c.Running, c.Channel, platforms)
}

// Gateway reads the first load balancer address of the region's gateway
// Service. None yet is transient: the region is still coming up.
func (a *apiServer) Gateway(ctx context.Context) (string, error) {
	var s struct {
		Status struct {
			LoadBalancer struct {
				Ingress []struct {
					IP string `json:"ip"`
				} `json:"ingress"`
			} `json:"loadBalancer"`
		} `json:"status"`
	}
	if err := a.object(ctx, http.MethodGet, gatewayPath, nil, &s); err != nil {
		return "", err
	}
	for _, i := range s.Status.LoadBalancer.Ingress {
		if net.ParseIP(i.IP) != nil {
			return i.IP, nil
		}
	}
	return "", ops.Transient(errors.New("the gateway of this region has no load balancer address yet, so its own registry is not reached"))
}

// Filled reads the mark.
func (a *apiServer) Filled(ctx context.Context) (bool, error) {
	var m struct {
		Data map[string]string `json:"data"`
	}
	if err := a.object(ctx, http.MethodGet, markPath, nil, &m); err != nil {
		return false, err
	}
	return m.Data[markKey] == filledValues, nil
}

// MarkFilled writes the mark.
func (a *apiServer) MarkFilled(ctx context.Context) error {
	return a.object(ctx, http.MethodPatch, markPath, map[string]any{"data": map[string]string{markKey: filledValues}}, nil)
}

// object sends body, a merge patch, or nothing to path and reads the answer
// into out.
func (a *apiServer) object(ctx context.Context, method, path string, body, out any) error {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, in)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	if err := status(method+" "+path, resp.StatusCode, answer); err != nil || out == nil {
		return err
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	return nil
}
