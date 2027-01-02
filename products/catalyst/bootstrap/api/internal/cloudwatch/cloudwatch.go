// Package cloudwatch shows what the Sovereign found at each of its clouds when
// it last planned them: to its owner in the console, and to the metric store,
// whose alert names the cloud
// (clusters/_template/sovereign-region/observability/cloud-drift.yaml).
//
// The command sovereign-ops watch-clouds writes the record, a ConfigMap
// (core/controllers/pkg/cloudwatch). This package reads it at every request and
// at every scrape and keeps no answer of its own, so a restart changes nothing.
// A record that cannot be read is "not known", never "no change".
package cloudwatch

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	record "github.com/openova-io/openova/core/controllers/pkg/cloudwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
)

// readFor bounds the reads of one answer.
const readFor = 5 * time.Second

// series is one series for each cloud and result: 1 for the result it has, else 0.
var series = prometheus.NewDesc("catalyst_cloud_watch",
	"What the last plan of each cloud of the Sovereign found: 1 for the result it has.",
	[]string{"cloud", "provider", "result"}, nil)

// View is the record as the console and the metric store read it.
type View struct {
	log     *slog.Logger
	clients func() (kubernetes.Interface, error)
	now     func() time.Time
}

// New builds the view on the client of clients.
func New(log *slog.Logger, clients func() (kubernetes.Interface, error)) *View {
	return &View{log: log, clients: clients, now: time.Now}
}

func env(key, otherwise string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return otherwise
}

// read answers the record and whether the Sovereign watches its clouds at all:
// before the cutover ends, its clouds are still the parent's to look after.
func (v *View) read(ctx context.Context) (clouds []record.Record, watches bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, readFor)
	defer cancel()
	core, err := v.clients()
	if err != nil {
		return nil, false, err
	}
	status, err := core.CoreV1().ConfigMaps(env("CATALYST_CUTOVER_NAMESPACE", "catalyst")).
		Get(ctx, env("CATALYST_CUTOVER_STATUS_CONFIGMAP", "self-sovereign-cutover-status"), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil // no cutover is installed here
	}
	if err != nil {
		return nil, false, err
	}
	if status.Data["cutoverComplete"] != "true" || status.Data["custodyHolder"] != "self" {
		return nil, false, nil
	}
	cm, err := core.CoreV1().ConfigMaps(record.Namespace).Get(ctx, record.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return record.Read(nil, v.now()), true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return record.Read(cm.Data, v.now()), true, nil
}

// answerBody is the answer of GET /api/v1/sovereign/cloud-watch.
type answerBody struct {
	// Watches is false until the cutover has ended.
	Watches bool            `json:"watches"`
	Clouds  []record.Record `json:"clouds"`
}

// Get answers an owner of the Sovereign. The tier of a session bound to one
// Organization is its tier there.
func (v *View) Get(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil || strings.TrimSpace(claims.Email) == "" {
		refuse(w, http.StatusUnauthorized, "unauthenticated", "Sign in again.")
		return
	}
	if !clusterwrite.OwnerTier(claims) || strings.TrimSpace(claims.Org) != "" {
		refuse(w, http.StatusForbidden, "owner-only", "Only an owner of the Sovereign may see what differs at its clouds.")
		return
	}
	clouds, watches, err := v.read(r.Context())
	if err != nil {
		v.log.Warn("the record of the clouds could not be read", "err", err.Error())
		refuse(w, http.StatusServiceUnavailable, "record-unavailable", "What the Sovereign found at its clouds could not be read.")
		return
	}
	if clouds == nil {
		clouds = []record.Record{}
	}
	answer(w, http.StatusOK, answerBody{Watches: watches, Clouds: clouds})
}

func refuse(w http.ResponseWriter, status int, code, detail string) {
	answer(w, status, map[string]string{"error": code, "detail": detail})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Describe implements prometheus.Collector.
func (v *View) Describe(ch chan<- *prometheus.Desc) { ch <- series }

// Collect implements prometheus.Collector. A record that cannot be read leaves
// the first cloud, which every Sovereign has, not known, so that an alert can
// fire on it; an absent series would be silent.
func (v *View) Collect(ch chan<- prometheus.Metric) {
	clouds, _, err := v.read(context.Background())
	if err != nil {
		v.log.Warn("the record of the clouds could not be read", "err", err.Error())
		clouds = []record.Record{{Cloud: record.First, Result: record.NotKnown}}
	}
	for _, c := range clouds {
		for _, result := range record.Results {
			has := 0.0
			if c.Result == result {
				has = 1
			}
			ch <- prometheus.MustNewConstMetric(series, prometheus.GaugeValue, has, c.Cloud, c.Provider, string(result))
		}
	}
}

// Measure makes v the source of the series. The collector of an earlier view
// leaves first: one process has one answer.
func (v *View) Measure(reg prometheus.Registerer) error {
	reg.Unregister(v)
	return reg.Register(v)
}
