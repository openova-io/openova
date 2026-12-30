package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// MimirTenant is the tenant the collector of a region writes its series to
// (platform/opentelemetry/chart/values.yaml), and the one Mimir reads.
const MimirTenant = "anonymous"

// mimirBodyLimit bounds the answer read: 64 MiB.
const mimirBodyLimit = 64 << 20

// Mimir is the store of the series of the measure memory-efficiency
// (CMP-170): the query frontend of the metrics store of the API's own region.
// Range asks GET <URL>/prometheus/api/v1/query_range with the query, start,
// end and step, and the tenant MimirTenant. An answer that is not 2xx, whose
// status is not success, whose result is not a matrix, or with a value that is
// not a number is an error; a point whose value is NaN or infinite is absent.
type Mimir struct {
	URL    string
	Client *http.Client // nil: one that waits compliance.UsageReadTimeout at most
}

// MimirAt is the store at url, or none (nil) when url is empty.
func MimirAt(url string) compliance.UsageStore {
	if url == "" {
		return nil
	}
	return Mimir{URL: url}
}

// mimirAnswer is the part of an answer of query_range Range reads.
type mimirAnswer struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Values [][]any           `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// Range reads the series of query from start to end at every step.
func (m Mimir) Range(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]compliance.UsageSeries, error) {
	u, err := url.Parse(strings.TrimRight(m.URL, "/") + "/prometheus/api/v1/query_range")
	if err != nil {
		return nil, err
	}
	u.RawQuery = url.Values{
		"query": {query},
		"start": {strconv.FormatInt(start.Unix(), 10)},
		"end":   {strconv.FormatInt(end.Unix(), 10)},
		"step":  {strconv.FormatInt(int64(step/time.Second), 10)},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Scope-OrgID", MimirTenant)
	client := m.Client
	if client == nil {
		client = &http.Client{Timeout: compliance.UsageReadTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the address, which repeats the query
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var a mimirAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, mimirBodyLimit)).Decode(&a); err != nil {
		return nil, fmt.Errorf("the answer is not read: %w", err)
	}
	switch {
	case a.Status != "success":
		return nil, fmt.Errorf("status %q: %s", a.Status, a.Error)
	case a.Data.ResultType != "matrix":
		return nil, fmt.Errorf("the result is a %q, not a matrix", a.Data.ResultType)
	}
	out := make([]compliance.UsageSeries, 0, len(a.Data.Result))
	for _, r := range a.Data.Result {
		s := compliance.UsageSeries{Namespace: r.Metric["namespace"], Pod: r.Metric["pod"], Container: r.Metric["container"], Bytes: map[int64]float64{}}
		for _, p := range r.Values {
			at, v, err := mimirPoint(p)
			if err != nil {
				return nil, fmt.Errorf("the series of %s/%s/%s: %w", s.Namespace, s.Pod, s.Container, err)
			}
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				s.Bytes[at] = v
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// mimirPoint is the Unix second and the value of the point [time, "value"].
func mimirPoint(p []any) (int64, float64, error) {
	if len(p) != 2 {
		return 0, 0, fmt.Errorf("a point has %d fields, not 2", len(p))
	}
	at, ok := p[0].(float64)
	text, isText := p[1].(string)
	if !ok || !isText {
		return 0, 0, fmt.Errorf("a point is not a time and a value: %v", p)
	}
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("the value %q is not a number", text)
	}
	return int64(at), v, nil
}
