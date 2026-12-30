// Package upstreamwatchtest is, for tests, an API server that holds nothing but
// the variables document.
package upstreamwatchtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// Server answers the list and the watch of the one named ConfigMap, and 404
// for everything else.
type Server struct {
	srv     *httptest.Server
	flip    chan struct{}
	once    sync.Once
	foreign atomic.Int32
}

// URL is the address of the server.
func (s *Server) URL() string { return s.srv.URL }

// Switch sends the second state of the document to the watch.
func (s *Server) Switch() { s.once.Do(func() { close(s.flip) }) }

// Foreign is the number of requests outside the one ConfigMap.
func (s *Server) Foreign() int { return int(s.foreign.Load()) }

// Serve lists the document with the data before and, after Switch, sends it
// with the data after.
func Serve(t testing.TB, before, after map[string]string) *Server {
	t.Helper()
	s := &Server{flip: make(chan struct{})}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/v1/namespaces/"+upstream.Namespace+"/configmaps" ||
			req.URL.Query().Get("fieldSelector") != "metadata.name="+upstream.Name {
			s.foreign.Add(1)
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "" {
			_ = json.NewEncoder(w).Encode(&corev1.ConfigMapList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"},
				ListMeta: metav1.ListMeta{ResourceVersion: "1"},
				Items:    []corev1.ConfigMap{*document("1", before)},
			})
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-s.flip:
		case <-req.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"type": "MODIFIED", "object": document("2", after)})
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func document(version string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name, ResourceVersion: version},
		Data:       data,
	}
}
