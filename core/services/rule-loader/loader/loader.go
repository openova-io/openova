package loader

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Source lists the PrometheusRule objects of the cluster.
type Source interface {
	List(ctx context.Context) ([]PrometheusRule, error)
}

// Store is the rule API of the ruler.
type Store interface {
	List(ctx context.Context) (map[string][]Group, error)
	Set(ctx context.Context, ns string, g Group) error
	Remove(ctx context.Context, ns, group string) error
}

// Loader keeps the owned namespaces of the ruler equal to the PrometheusRule objects.
type Loader struct {
	Source Source
	Store  Store
	Log    *slog.Logger
}

// Result is what one pass did.
type Result struct {
	// Objects is the number of PrometheusRule objects listed.
	Objects int
	// Written and Deleted count the groups written and removed.
	Written, Deleted int
	// Refused names each object that could not be converted and each write or removal that
	// the ruler refused; the next pass tries them again.
	Refused []string
}

// Sync makes one pass. It returns an error, and changes nothing, when either list is refused.
func (l *Loader) Sync(ctx context.Context) (Result, error) {
	var res Result
	objs, err := l.Source.List(ctx)
	if err != nil {
		return res, err
	}
	res.Objects = len(objs)
	want := map[string][]Group{}
	keep := map[string]bool{}
	for _, o := range objs {
		if o.Metadata.DeletionTimestamp != "" {
			continue
		}
		ns := RulerNamespace(o.Metadata.Namespace, o.Metadata.Name)
		groups, err := Convert(o)
		if err != nil {
			keep[ns] = true
			res.Refused = append(res.Refused, fmt.Sprintf("PrometheusRule %s/%s: %v", o.Metadata.Namespace, o.Metadata.Name, err))
			continue
		}
		want[ns] = groups
	}
	have, err := l.Store.List(ctx)
	if err != nil {
		return res, err
	}
	for _, ns := range sortedKeys(want) {
		held := map[string]Group{}
		for _, g := range have[ns] {
			held[g.Name] = g
		}
		for _, g := range want[ns] {
			if h, ok := held[g.Name]; ok && Equal(h, g) {
				continue
			}
			if err := l.Store.Set(ctx, ns, g); err != nil {
				res.Refused = append(res.Refused, fmt.Sprintf("write %s/%s: %v", ns, g.Name, err))
				continue
			}
			res.Written++
		}
	}
	for _, ns := range sortedKeys(have) {
		if !strings.HasPrefix(ns, NamespacePrefix) || keep[ns] {
			continue
		}
		wanted := map[string]bool{}
		for _, g := range want[ns] {
			wanted[g.Name] = true
		}
		for _, g := range have[ns] {
			if wanted[g.Name] {
				continue
			}
			if err := l.Store.Remove(ctx, ns, g.Name); err != nil {
				res.Refused = append(res.Refused, fmt.Sprintf("remove %s/%s: %v", ns, g.Name, err))
				continue
			}
			res.Deleted++
		}
	}
	return res, nil
}

// Run makes a pass at once and then every interval until ctx ends, and records each outcome
// in status.
func (l *Loader) Run(ctx context.Context, interval, timeout time.Duration, status *Status) {
	for {
		pass, cancel := context.WithTimeout(ctx, timeout)
		res, err := l.Sync(pass)
		cancel()
		status.Record(err)
		switch {
		case err != nil:
			l.Log.Error("pass refused, nothing changed", "error", err)
		default:
			l.Log.Info("pass", "objects", res.Objects, "written", res.Written, "deleted", res.Deleted, "refused", len(res.Refused))
		}
		for _, r := range res.Refused {
			l.Log.Error("refused", "what", r)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Status is the outcome of the last pass, for the readiness probe.
type Status struct {
	mu   sync.Mutex
	done bool
	err  error
}

// Record keeps the outcome of a pass.
func (s *Status) Record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done, s.err = true, err
}

// Ready is nil when the last pass listed both sides, and else says why not.
func (s *Status) Ready() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.done:
		return errors.New("no pass has ended yet")
	case s.err != nil:
		return s.err
	}
	return nil
}

// NewMux serves /healthz (the process answers) and /readyz (200 when the last pass listed
// both sides, else 503 with the reason).
func NewMux(s *Status) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if err := s.Ready(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}
