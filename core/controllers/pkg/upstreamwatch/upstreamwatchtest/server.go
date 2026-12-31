// Package upstreamwatchtest is, for tests, an API server that holds nothing but
// the variables document and Leases.
package upstreamwatchtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// Server answers the list and the watch of the one named ConfigMap, the get,
// create and update of Leases, and 404 for everything else.
type Server struct {
	srv     *httptest.Server
	after   map[string]string
	foreign atomic.Int32

	mu      sync.Mutex
	events  []watchEvent  // every state of the document, the oldest first
	changed chan struct{} // closed and replaced at each new event
	leases  map[string]*coordinationv1.Lease
}

type watchEvent struct {
	Type   string            `json:"type"`
	Object *corev1.ConfigMap `json:"object"`
}

// URL is the address of the server.
func (s *Server) URL() string { return s.srv.URL }

// Switch sends the second state of the document to the watch.
func (s *Server) Switch() { s.add("MODIFIED", s.after) }

// Remove deletes the document.
func (s *Server) Remove() { s.add("DELETED", nil) }

// Restore creates the document again, in its second state.
func (s *Server) Restore() { s.add("ADDED", s.after) }

// Foreign is the number of requests outside the one ConfigMap and the Leases.
func (s *Server) Foreign() int { return int(s.foreign.Load()) }

// Leases is the number of Leases the server holds.
func (s *Server) Leases() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.leases)
}

func (s *Server) add(kind string, data map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, watchEvent{Type: kind, Object: document(strconv.Itoa(len(s.events)+1), data)})
	close(s.changed)
	s.changed = make(chan struct{})
}

// since is the events after the first n, the number of all, and a channel that
// closes when there are more.
func (s *Server) since(n int) ([]watchEvent, int, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.events[min(n, len(s.events)):], len(s.events), s.changed
}

// Serve lists the document with the data before and, after Switch, sends it
// with the data after.
func Serve(t testing.TB, before, after map[string]string) *Server {
	t.Helper()
	s := &Server{after: after, changed: make(chan struct{}), leases: map[string]*coordinationv1.Lease{}}
	s.add("ADDED", before)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/apis/coordination.k8s.io/v1/namespaces/") {
			s.serveLease(w, req)
			return
		}
		if req.URL.Path != "/api/v1/namespaces/"+upstream.Namespace+"/configmaps" ||
			req.URL.Query().Get("fieldSelector") != "metadata.name="+upstream.Name {
			s.foreign.Add(1)
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "" {
			all, n, _ := s.since(0)
			list := &corev1.ConfigMapList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"},
				ListMeta: metav1.ListMeta{ResourceVersion: strconv.Itoa(n)},
			}
			if last := all[n-1]; last.Type != "DELETED" {
				list.Items = []corev1.ConfigMap{*last.Object}
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		n, _ := strconv.Atoi(req.URL.Query().Get("resourceVersion"))
		for {
			more, all, changed := s.since(n)
			for _, e := range more {
				_ = json.NewEncoder(w).Encode(e)
			}
			w.(http.Flusher).Flush()
			n = all
			select {
			case <-changed:
			case <-req.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *Server) serveLease(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	key := req.URL.Path
	switch req.Method {
	case http.MethodGet:
	case http.MethodPost, http.MethodPut:
		var l coordinationv1.Lease
		if err := json.NewDecoder(req.Body).Decode(&l); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		l.TypeMeta = metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"}
		if req.Method == http.MethodPost {
			key += "/" + l.Name
		}
		s.leases[key] = &l
	default:
		s.foreign.Add(1)
		http.NotFound(w, req)
		return
	}
	l, ok := s.leases[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(&metav1.Status{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
			Status:   metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(l)
}

func document(version string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name, ResourceVersion: version},
		Data:       data,
	}
}
