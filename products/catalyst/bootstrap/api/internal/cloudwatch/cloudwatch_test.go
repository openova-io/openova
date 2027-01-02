package cloudwatch

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	record "github.com/openova-io/openova/core/controllers/pkg/cloudwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

var noon = time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

func configMap(name string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst", Name: name}, Data: data}
}

func cutOver(more ...[2]string) *corev1.ConfigMap {
	data := map[string]string{"cutoverComplete": "true", "custodyHolder": "self"}
	for _, kv := range more {
		data[kv[0]] = kv[1]
	}
	return configMap("self-sovereign-cutover-status", data)
}

func entry(t *testing.T, r record.Record) string {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// twoClouds is a Sovereign whose second cloud has a tag that somebody changed.
func twoClouds(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	at := noon.Add(-time.Hour)
	first := record.Record{Cloud: record.First, Provider: "huawei", Result: record.NoChange}.Next(nil, at)
	second := record.Record{Cloud: "r2", Provider: "aws", Result: record.Difference,
		Changes: []record.Change{{Address: "module.region.aws_vpc.this", Action: "update"}}}.Next(nil, at)
	return configMap(record.Name, map[string]string{record.First: entry(t, first), "r2": entry(t, second)})
}

func viewOf(core kubernetes.Interface) *View {
	v := New(slog.New(slog.DiscardHandler), func() (kubernetes.Interface, error) { return core, nil })
	v.now = func() time.Time { return noon }
	return v
}

// measured is the series whose value is 1, as "cloud/provider/result", and the
// number of all series.
func measured(t *testing.T, v *View) (map[string]bool, int) {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if err := v.Measure(reg); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	has, all := map[string]bool{}, 0
	for _, f := range families {
		if f.GetName() != "catalyst_cloud_watch" {
			t.Fatalf("a series %s", f.GetName())
		}
		for _, m := range f.GetMetric() {
			all++
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if m.GetGauge().GetValue() == 1 {
				has[labels["cloud"]+"/"+labels["provider"]+"/"+labels["result"]] = true
			}
		}
	}
	return has, all
}

func TestEachCloudHasItsSeries(t *testing.T) {
	refused := fake.NewSimpleClientset(cutOver())
	refused.PrependReactor("get", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		get, ok := a.(k8stesting.GetAction)
		return ok && get.GetName() == record.Name, nil, errors.New("the API server does not answer")
	})
	old := twoClouds(t)
	for name, tc := range map[string]struct {
		core kubernetes.Interface
		want map[string]bool
		all  int
	}{
		"a difference at the second cloud": {fake.NewSimpleClientset(cutOver(), twoClouds(t)),
			map[string]bool{"first/huawei/no-change": true, "r2/aws/difference": true}, 6},
		"no run has recorded anything yet": {fake.NewSimpleClientset(cutOver()), map[string]bool{"first//not-known": true}, 3},
		"the record cannot be read":        {refused, map[string]bool{"first//not-known": true}, 3},
		"no cutover is installed":          {fake.NewSimpleClientset(twoClouds(t)), map[string]bool{}, 0},
		"the cutover has not ended":        {fake.NewSimpleClientset(cutOver([2]string{"cutoverComplete", "false"}), twoClouds(t)), map[string]bool{}, 0},
		"the custody is still the parent's": {fake.NewSimpleClientset(cutOver([2]string{"custodyHolder", "parent"}), twoClouds(t)),
			map[string]bool{}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got, all := measured(t, viewOf(tc.core))
			if !maps.Equal(got, tc.want) || all != tc.all {
				t.Fatalf("measured %v of %d series, want %v of %d", got, all, tc.want, tc.all)
			}
		})
	}
	t.Run("the last run is long ago", func(t *testing.T) {
		v := viewOf(fake.NewSimpleClientset(cutOver(), old))
		v.now = func() time.Time { return noon.Add(record.TooOld) }
		got, _ := measured(t, v)
		if want := map[string]bool{"first/huawei/not-known": true, "r2/aws/not-known": true}; !maps.Equal(got, want) {
			t.Fatalf("measured %v, want %v", got, want)
		}
	})
	t.Run("no client", func(t *testing.T) {
		v := New(slog.New(slog.DiscardHandler), func() (kubernetes.Interface, error) { return nil, errors.New("no cluster") })
		got, _ := measured(t, v)
		if want := map[string]bool{"first//not-known": true}; !maps.Equal(got, want) {
			t.Fatalf("measured %v, want %v", got, want)
		}
	})
}

// A second router of one process replaces the view of the first.
func TestMeasureTwice(t *testing.T) {
	reg := prometheus.NewRegistry()
	if err := viewOf(fake.NewSimpleClientset()).Measure(reg); err != nil {
		t.Fatal(err)
	}
	if err := viewOf(fake.NewSimpleClientset(cutOver())).Measure(reg); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil || len(families) != 1 {
		t.Fatalf("gathered %d families, %v: the later view does not answer", len(families), err)
	}
}

func TestGet(t *testing.T) {
	owner := &auth.Claims{Email: "owner@example.test", Tier: "owner"}
	ask := func(v *View, claims *auth.Claims) (int, answerBody, http.Header) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereign/cloud-watch", nil)
		if claims != nil {
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
		}
		w := httptest.NewRecorder()
		v.Get(w, req)
		var got answerBody
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v", w.Body, err)
		}
		return w.Code, got, w.Header()
	}
	v := viewOf(fake.NewSimpleClientset(cutOver(), twoClouds(t)))

	code, got, head := ask(v, owner)
	if code != http.StatusOK || !got.Watches || len(got.Clouds) != 2 || head.Get("Cache-Control") != "no-store" {
		t.Fatalf("an owner gets %d %+v", code, got)
	}
	second := got.Clouds[1]
	if second.Cloud != "r2" || second.Result != record.Difference || second.WatchedSince != "" ||
		len(second.Changes) != 1 || second.Changes[0].Address != "module.region.aws_vpc.this" {
		t.Fatalf("the second cloud is %+v", second)
	}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		want   int
	}{
		"nobody":                       {nil, http.StatusUnauthorized},
		"no address":                   {&auth.Claims{Tier: "owner"}, http.StatusUnauthorized},
		"an admin":                     {&auth.Claims{Email: "a@example.test", Tier: "admin"}, http.StatusForbidden},
		"the owner of an Organization": {&auth.Claims{Email: "a@example.test", Tier: "owner", Org: "acme"}, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			if code, got, _ := ask(v, tc.claims); code != tc.want || len(got.Clouds) != 0 {
				t.Fatalf("got %d with %d clouds, want %d with none", code, len(got.Clouds), tc.want)
			}
		})
	}
	if code, got, _ := ask(viewOf(fake.NewSimpleClientset()), owner); code != http.StatusOK || got.Watches || got.Clouds == nil {
		t.Fatalf("before the cutover: %d %+v", code, got)
	}
	none := New(slog.New(slog.DiscardHandler), func() (kubernetes.Interface, error) { return nil, errors.New("no cluster") })
	if code, _, _ := ask(none, owner); code != http.StatusServiceUnavailable {
		t.Fatalf("without a cluster: %d", code)
	}
}
