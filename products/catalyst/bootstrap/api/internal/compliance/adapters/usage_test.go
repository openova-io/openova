package adapters

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// TestMimirRange: the request Range makes, and what it reads of each answer.
func TestMimirRange(t *testing.T) {
	end := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	start := end.Add(-23 * time.Hour)
	ok := `{"status":"success","data":{"resultType":"matrix","result":[` +
		`{"metric":{"namespace":"acme","pod":"web-1","container":"app"},"values":[[1764583200,"1048576"],[1764586800,"NaN"],[1764590400,"+Inf"],[1764594000,"2.5e6"]]},` +
		`{"metric":{"namespace":"acme","pod":"db-0","container":"db"},"values":[]}]}}`
	for _, c := range []struct {
		name, status, body string
		want               []compliance.UsageSeries
		err                string
	}{
		{name: "a matrix", status: "200", body: ok, want: []compliance.UsageSeries{
			{Namespace: "acme", Pod: "web-1", Container: "app", Bytes: map[int64]float64{1764583200: 1 << 20, 1764594000: 2.5e6}},
			{Namespace: "acme", Pod: "db-0", Container: "db", Bytes: map[int64]float64{}}}},
		{name: "no series", status: "200", body: `{"status":"success","data":{"resultType":"matrix","result":[]}}`, want: []compliance.UsageSeries{}},
		{name: "not 2xx", status: "503", body: "no querier", err: "HTTP 503"},
		{name: "not json", status: "200", body: "<html>", err: "the answer is not read: invalid character '<'"},
		{name: "an error", status: "200", body: `{"status":"error","error":"bad query"}`, err: `status "error": bad query`},
		{name: "a vector", status: "200", body: `{"status":"success","data":{"resultType":"vector","result":[]}}`, err: `the result is a "vector", not a matrix`},
		{name: "a value that is not a number", status: "200", body: `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"namespace":"a","pod":"p","container":"c"},"values":[[1,"ten"]]}]}}`,
			err: `the series of a/p/c: the value "ten" is not a number`},
		{name: "a point of three fields", status: "200", body: `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"namespace":"a","pod":"p","container":"c"},"values":[[1,"1",2]]}]}}`,
			err: "the series of a/p/c: a point has 3 fields, not 2"},
		{name: "a value that is not text", status: "200", body: `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"namespace":"a","pod":"p","container":"c"},"values":[[1,1]]}]}}`,
			err: "the series of a/p/c: a point is not a time and a value: [1 1]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.Method+" "+r.URL.Path+" tenant="+r.Header.Get("X-Scope-OrgID"), r.URL.Query().Encode())
				var code int
				_, _ = fmt.Sscan(c.status, &code)
				w.WriteHeader(code)
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			series, err := MimirAt(srv.URL+"/").Range(context.Background(), compliance.UsageQuery, start, end, time.Hour)
			wantReq := []string{"GET /prometheus/api/v1/query_range tenant=anonymous",
				fmt.Sprintf("end=%d&query=%s&start=%d&step=3600", end.Unix(), url.QueryEscape(compliance.UsageQuery), start.Unix())}
			if !reflect.DeepEqual(got, wantReq) {
				t.Errorf("request %q\nwant %q", got, wantReq)
			}
			switch {
			case c.err != "" && (err == nil || !strings.HasPrefix(err.Error(), c.err)):
				t.Errorf("err %v, want %q", err, c.err)
			case c.err == "" && err != nil:
				t.Errorf("err %v", err)
			case c.err == "" && !reflect.DeepEqual(series, c.want):
				t.Errorf("series %+v\nwant %+v", series, c.want)
			}
		})
	}
}

// TestMimirAt: no URL is no store; an address nothing listens at is an error
// that names the address, not the query.
func TestMimirAt(t *testing.T) {
	if s := MimirAt(""); s != nil {
		t.Fatalf("MimirAt(\"\") = %#v, want no store", s)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	_, err := MimirAt(srv.URL).Range(context.Background(), compliance.UsageQuery, time.Unix(0, 0), time.Unix(3600, 0), time.Hour)
	if err == nil || !strings.HasPrefix(err.Error(), "dial tcp "+addr+": ") || strings.Contains(err.Error(), "query") {
		t.Fatalf("err %v, want one of dial tcp %s without the query", err, addr)
	}
}
