package main

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func base() map[string]string {
	return map[string]string{
		"RULER_URL":               "http://mimir-ruler.mimir.svc.cluster.local:8080",
		"TENANT":                  "anonymous",
		"KUBERNETES_SERVICE_HOST": "10.96.0.1",
		"KUBERNETES_SERVICE_PORT": "443",
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	c, err := loadConfig(env(base()))
	if err != nil {
		t.Fatal(err)
	}
	want := config{listenAddr: ":8080", rulerURL: "http://mimir-ruler.mimir.svc.cluster.local:8080", tenant: "anonymous",
		interval: 30 * time.Second, timeout: 20 * time.Second, kubeHost: "10.96.0.1", kubePort: "443"}
	if c != want {
		t.Fatalf("config %+v, want %+v", c, want)
	}
}

func TestLoadConfigRefuses(t *testing.T) {
	for _, tc := range []struct{ key, value, want string }{
		{"RULER_URL", "", "RULER_URL must be"},
		{"RULER_URL", "mimir-ruler:8080", "RULER_URL must be"},
		{"RULER_URL", "http://mimir-ruler:8080/prometheus", "RULER_URL must be"},
		{"TENANT", "", "TENANT is required"},
		{"KUBERNETES_SERVICE_HOST", "", "KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are required"},
		{"SYNC_INTERVAL", "0s", "SYNC_INTERVAL must be a positive duration"},
		{"REQUEST_TIMEOUT", "soon", "REQUEST_TIMEOUT must be a positive duration"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			e := base()
			e[tc.key] = tc.value
			if _, err := loadConfig(env(e)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error %v, want %q", err, tc.want)
			}
		})
	}
}
