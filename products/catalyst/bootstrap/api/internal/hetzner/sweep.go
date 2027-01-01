package hetzner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// sweptKinds are the kinds of SweepEnded in the order of their deletion:
// what refers to another kind goes before it.
var sweptKinds = []string{
	"servers", "load_balancers", "firewalls", "networks", "ssh_keys", "volumes", "primary_ips", "floating_ips",
}

// SweptKinds returns the kinds that SweepEnded sweeps.
func SweptKinds() []string { return slices.Clone(sweptKinds) }

// SweepEnded removes what carries the label of an installation of in.Ended and
// was made before that installation ended. The label names a domain, and a
// later installation may have the same one, also while this sweep runs and also
// one that no record names: what was made after the end is not the ended
// installation's. Without the time of either, and while another installation has
// the domain, an item is reported as remaining and not removed. What carries the
// label of another domain, or none, is reported and never removed: a name is no
// proof here. The project's object storage is not covered: its buckets carry no
// label and need another key.
func SweepEnded(ctx context.Context, token string, in providers.SweepInput) (providers.SweepResult, error) {
	res := providers.SweepResult{Deleted: map[string]int{}, Remaining: map[string][]string{}, NotSearched: map[string]string{}}
	progress := in.Progress
	if progress == nil {
		progress = func(string) {}
	}
	if in.ProtectedIDs == nil {
		return res, errors.New("hetzner: refusing to sweep without the list of the installations in use")
	}
	if strings.TrimSpace(token) == "" {
		return res, errors.New("hetzner token is empty")
	}
	var ended []providers.EndedInstallation
	for _, e := range in.Ended {
		if err := providers.CheckDeploymentID(e.ID); err != nil {
			res.NotSearched[e.ID] = err.Error()
		} else if _, inUse := in.ProtectedIDs[e.ID[:8]]; inUse {
			res.NotSearched[e.ID] = "it is protected"
		} else if e.FQDN == "" {
			res.NotSearched[e.ID] = "its record names no domain"
		} else {
			ended = append(ended, e)
		}
	}
	// claims returns the installations r may belong to, each with why r stays
	// although it may be theirs: "" is the proof that it is.
	claims := func(r hetznerResource) map[string]string {
		out := map[string]string{}
		if strings.Contains(r.Name, "bastion") {
			return out
		}
		made, err := time.Parse(time.RFC3339, r.Created)
		for _, e := range ended {
			switch {
			case r.Labels[PurgeLabelKey] != e.FQDN:
			case err != nil || made.IsZero() || e.EndedAt.IsZero():
				out[e.ID] = "it is not known whether it was made before the end"
			case !made.Before(e.EndedAt.Truncate(time.Second)): // the API gives whole seconds
			case !e.FQDNIsOwn:
				out[e.ID] = "another installation has the domain"
			default:
				out[e.ID] = ""
			}
		}
		return out
	}
	proven := func(r hetznerResource) bool {
		return slices.Contains(slices.Collect(maps.Values(claims(r))), "")
	}
	var errs []error
	for _, kind := range sweptKinds {
		items, err := listAllResources(ctx, token, "/v1/"+kind, kind)
		if err != nil {
			errs = append(errs, fmt.Errorf("list %s: %w", kind, err))
			continue
		}
		var others, unmarked []string
		tried := false
		for _, r := range items {
			switch {
			case proven(r):
				if kind == "volumes" && keepAttachedVolume(r, progress) {
					continue
				}
				if !in.Destructive {
					res.Deleted[kind]++
					continue
				}
				tried = true
				if err := deleteSwept(ctx, token, kind, r, progress); err != nil {
					errs = append(errs, fmt.Errorf("delete %s %s: %w", kind, r.Name, err))
				}
			case len(claims(r)) > 0: // named below as remaining
			case r.Labels[PurgeLabelKey] != "":
				others = append(others, r.Name)
			default:
				unmarked = append(unmarked, r.Name)
			}
		}
		if len(others) > 0 {
			progress("hetzner: " + providers.NotTouched(kind, providers.OfAnother, others))
		}
		if len(unmarked) > 0 {
			progress("hetzner: " + providers.NotTouched(kind, providers.WithoutMark, unmarked))
		}
		left := items
		if tried {
			if left, err = listAllResources(ctx, token, "/v1/"+kind, kind); err != nil {
				errs = append(errs, fmt.Errorf("list %s again: %w", kind, err))
				continue
			}
		}
		for _, r := range items {
			if tried && proven(r) && !slices.ContainsFunc(left, func(l hetznerResource) bool { return l.ID == r.ID }) {
				res.Deleted[kind]++
				progress(fmt.Sprintf("hetzner: removed %s %s of an ended installation", kind, r.Name))
			}
		}
		for _, r := range left {
			for id, why := range claims(r) {
				item := kind + "/" + r.Name
				if why != "" {
					item += " (" + why + ")"
				}
				res.Remaining[id] = append(res.Remaining[id], item)
			}
		}
	}
	for id, items := range res.Remaining {
		progress(fmt.Sprintf("hetzner: still there of the ended installation %s: %s", id, strings.Join(items, ", ")))
	}
	return res, errors.Join(errs...)
}

func deleteSwept(ctx context.Context, token, kind string, r hetznerResource, progress func(string)) error {
	if kind == "firewalls" {
		_, err := deleteFirewallWithRetry(ctx, token, r.ID, progress, r.Name)
		return err
	}
	return deleteResource(ctx, token, "/v1/"+kind+"/"+strconv.FormatInt(r.ID, 10))
}
