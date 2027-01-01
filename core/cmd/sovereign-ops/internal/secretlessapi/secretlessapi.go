// Package secretlessapi is the subcommand api-without-secrets: the Kubernetes
// API of the Pod's own ServiceAccount, on the loopback of the Pod, with an empty
// list in place of every list and watch of Secrets.
//
// It stands beside a program that starts an informer on Secrets although the
// installation gives it no Secret to read. Such a program does not start without
// the right to list and watch every Secret of its namespace. Here it asks the
// loopback address, its informer syncs on "there is none", and its ServiceAccount
// needs no right to Secrets.
//
// Every other request goes to the API server unchanged, under the ServiceAccount
// of the Pod: this program adds no right and takes none away. A get of one
// Secret by name goes there too and is judged by the ServiceAccount's Roles.
package secretlessapi

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/rest"
)

// resourceVersion is the version of the empty list. A watch starts from it and
// never sends a change.
const resourceVersion = "1"

// Main runs the subcommand until ctx ends.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("api-without-secrets", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:8001", "loopback address the API is served on")
	health := fs.String("health", ":8002", "address of /healthz, for the kubelet")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return nil, fmt.Errorf("--listen: %w", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("--listen %s is no loopback address: whoever reaches it acts as the Pod's ServiceAccount", *listen)
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	api, err := Handler(cfg, log.New(stderr, "", log.LstdFlags|log.LUTC))
	if err != nil {
		return nil, err
	}
	return nil, serve(ctx, *listen, api, *health)
}

// serve answers on both addresses until ctx ends or one of them fails. The
// health address opens after the API's: a Pod that is healthy serves the API.
func serve(ctx context.Context, listen string, api http.Handler, health string) error {
	apiListener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	healthListener, err := net.Listen("tcp", health)
	if err != nil {
		return errors.Join(err, apiListener.Close())
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	servers := []*http.Server{
		{Handler: api, ReadHeaderTimeout: 10 * time.Second},
		{Handler: mux, ReadHeaderTimeout: 10 * time.Second},
	}
	failed := make(chan error, len(servers))
	for i, l := range []net.Listener{apiListener, healthListener} {
		go func() { failed <- servers[i].Serve(l) }()
	}
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	// Open watches have no end of their own: close them.
	for _, s := range servers {
		err = errors.Join(err, s.Close())
	}
	return err
}

// Handler serves the API of cfg without the lists and watches of Secrets.
func Handler(cfg *rest.Config, logger *log.Logger) (http.Handler, error) {
	target, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, err
	}
	if target.Scheme == "" || target.Host == "" {
		return nil, fmt.Errorf("the API server's address %q is no URL", cfg.Host)
	}
	// The transport reads the ServiceAccount's token again when it rotates.
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, err
	}
	proxy := &httputil.ReverseProxy{
		Rewrite:       func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport:     transport,
		FlushInterval: -1, // a watch event is passed on at once
		ErrorLog:      logger,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		watch, collection := secretCollection(r)
		if !collection {
			proxy.ServeHTTP(w, r)
			return
		}
		if watch {
			watchNothing(w, r)
			return
		}
		writeJSON(w, map[string]any{"apiVersion": "v1", "kind": "SecretList",
			"metadata": map[string]any{"resourceVersion": resourceVersion}, "items": []any{}})
	}), nil
}

// secretCollection reports whether a request lists or watches Secrets, in one
// namespace or in all, for a client that decodes whole objects. A request for
// the metadata or a table alone is none: it goes to the API server.
func secretCollection(r *http.Request) (watch, collection bool) {
	if r.Method != http.MethodGet || strings.Contains(r.Header.Get("Accept"), "as=") {
		return false, false
	}
	switch p := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); {
	case len(p) == 3 && p[0] == "api" && p[1] == "v1" && p[2] == "secrets":
	case len(p) == 5 && p[0] == "api" && p[1] == "v1" && p[2] == "namespaces" && p[4] == "secrets":
	default:
		return false, false
	}
	watch, _ = strconv.ParseBool(r.URL.Query().Get("watch"))
	return watch, true
}

// watchNothing is a watch of an empty collection: it sends no change and ends
// with the client, or at the time the client asked for. A client that asks for
// the initial events is told that there are none.
func watchNothing(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ctx := r.Context()
	if s, err := strconv.Atoi(q.Get("timeoutSeconds")); err == nil && s > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(s)*time.Second)
		defer cancel()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if initial, _ := strconv.ParseBool(q.Get("sendInitialEvents")); initial {
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "BOOKMARK", "object": map[string]any{
			"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{
				"resourceVersion": resourceVersion,
				"annotations":     map[string]string{"k8s.io/initial-events-end": "true"},
			}}})
	}
	_ = http.NewResponseController(w).Flush()
	<-ctx.Done()
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
