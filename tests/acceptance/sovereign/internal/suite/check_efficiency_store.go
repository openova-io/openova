package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/retry"
)

// How check CMP-G27 reads the memory usage: as the installation's owner. Grafana
// of the installation signs a person in who has a session of the console, with
// redirects alone: Grafana -> the realm -> the console's API as identity provider,
// which reads the session cookie -> the realm -> Grafana. The owner's role there
// may query the metrics store through Grafana's default data source. No login to a
// cluster is used and none is needed, so the check reads the same before and after
// the parent's release. The sign-in is the owner's normal one: Grafana may add its
// own user record of the owner, and nothing else is written.

const (
	effQueryPath = "/api/v1/query_range" // below the data source, which adds the store's own prefix and tenant
	effMostHops  = 20
	effMostBytes = 64 << 20
)

// effGrafana is a client that is signed in to Grafana as the owner.
type effGrafana struct {
	http  *http.Client
	base  string
	retry *retry.Policy
}

// errHop is a redirect that the client does not follow. Its text has no query: the
// query of a sign-in holds codes.
type errHop string

func (e errHop) Error() string { return string(e) }

// openGrafana signs the owner in to the installation's Grafana with the session of
// the console client c. The session is sent to the console's API alone, and no
// redirect leaves https or the installation's own domain.
func openGrafana(ctx context.Context, c *api.Client, ev Evidence) (*effGrafana, error) {
	console, err := url.Parse(c.Base)
	if err != nil {
		return nil, errors.New("the console's address cannot be read")
	}
	domain, ok := strings.CutPrefix(console.Host, "console.")
	if !ok || domain == "" || console.Scheme != "https" {
		return nil, errors.New("the console's address is not https://console.<domain>, so Grafana's is not known")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	// No Domain: the cookie goes to this host only.
	jar.SetCookies(&url.URL{Scheme: "https", Host: "api." + domain, Path: "/"},
		[]*http.Cookie{{Name: "catalyst_session", Value: c.SessionValue(), Path: "/", Secure: true, HttpOnly: true}})
	g := &effGrafana{base: "https://grafana." + domain, retry: c.Retry, http: &http.Client{Timeout: time.Minute, Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			switch {
			case len(via) > effMostHops:
				return errHop("more than " + strconv.Itoa(effMostHops) + " redirects")
			case req.URL.Scheme != "https" || !strings.HasSuffix(req.URL.Host, "."+domain):
				return errHop("a redirect to " + req.URL.Scheme + "://" + req.URL.Host + ", which is not an https address of the installation")
			}
			return nil
		}}}
	if c.HTTP != nil {
		g.http.Transport = c.HTTP.Transport
	}
	status, at, _, err := g.read(ctx, "/login/generic_oauth")
	if err != nil {
		return nil, fmt.Errorf("the owner's sign-in to Grafana: %w", err)
	}
	ev["sign_in_ended_at"] = at
	var who struct {
		Login string `json:"login"`
	}
	if err := g.get(ctx, "/api/user", &who); err != nil {
		return nil, fmt.Errorf("the owner's sign-in to Grafana ended at %s with HTTP %d and no signed-in user (%w)", at, status, err)
	}
	if who.Login == "" {
		return nil, fmt.Errorf("the owner's sign-in to Grafana ended at %s with HTTP %d and no signed-in user", at, status)
	}
	return g, nil
}

// read is one GET of Grafana. at is the host and path that answered in the end. No
// error holds a query. A read that got no answer, or "later", is tried again as the
// console client's Retry policy says.
func (g *effGrafana) read(ctx context.Context, path string) (status int, at string, body []byte, err error) {
	name, _, _ := strings.Cut(path, "?")
	err = g.retry.Do(ctx, func() (retry.Kind, error) {
		status, at, body = 0, "", nil
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+path, nil)
		if err != nil {
			return retry.Final, errors.New("GET Grafana " + name + ": not an address")
		}
		req.Header.Set("Accept", "application/json, text/html")
		res, err := g.http.Do(req)
		if err != nil {
			var hop errHop
			if errors.As(err, &hop) {
				return retry.Final, fmt.Errorf("GET Grafana %s: %w", name, hop)
			}
			return retry.Unanswered, unread{fmt.Errorf("GET Grafana %s: %s", name, dialWords(err))}
		}
		defer func() { _ = res.Body.Close() }()
		status, at = res.StatusCode, res.Request.URL.Host+res.Request.URL.Path
		if body, err = io.ReadAll(io.LimitReader(res.Body, effMostBytes)); err != nil {
			return retry.Unanswered, unread{fmt.Errorf("GET Grafana %s: the answer ended early", name)}
		}
		if tryLater(status) {
			return retry.Answered, unread{fmt.Errorf("GET Grafana %s: %s answers HTTP %d %s", name, at, status, api.Snippet(body))}
		}
		return retry.Final, nil
	})
	return status, at, body, err
}

// get reads JSON of Grafana into v. Any answer but 200 is an error.
func (g *effGrafana) get(ctx context.Context, path string, v any) error {
	name, _, _ := strings.Cut(path, "?")
	status, _, body, err := g.read(ctx, path)
	switch {
	case err != nil:
		return err
	case status != http.StatusOK:
		return fmt.Errorf("GET Grafana %s: HTTP %d %s", name, status, api.Snippet(body))
	}
	if json.Unmarshal(body, v) != nil {
		return fmt.Errorf("GET Grafana %s: the answer is not the expected JSON", name)
	}
	return nil
}

// series reads the product's query at every hour from start to end, from the
// default data source, which must be the metrics store.
func (g *effGrafana) series(ctx context.Context, start, end time.Time) (map[[3]string]map[int64]float64, error) {
	var sources []struct {
		UID       string `json:"uid"`
		Type      string `json:"type"`
		IsDefault bool   `json:"isDefault"`
	}
	if err := g.get(ctx, "/api/datasources", &sources); err != nil {
		return nil, err
	}
	uid := ""
	for _, s := range sources {
		if s.IsDefault && s.Type == "prometheus" {
			uid = s.UID
		}
	}
	if uid == "" {
		return nil, fmt.Errorf("the default data source of Grafana is not a metrics store (%d data sources)", len(sources))
	}
	q := url.Values{"query": {effQuery}, "start": {strconv.FormatInt(start.Unix(), 10)}, "end": {strconv.FormatInt(end.Unix(), 10)}, "step": {"3600"}}
	var a struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := g.get(ctx, "/api/datasources/proxy/uid/"+url.PathEscape(uid)+effQueryPath+"?"+q.Encode(), &a); err != nil {
		return nil, err
	}
	if a.Status != "success" {
		return nil, fmt.Errorf("the metrics store answers the status %q", a.Status)
	}
	out := map[[3]string]map[int64]float64{}
	for _, r := range a.Data.Result {
		points := map[int64]float64{}
		for _, p := range r.Values {
			at, _ := p[0].(float64)
			text, _ := p[1].(string)
			if v, err := strconv.ParseFloat(text, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
				points[int64(at)] = v
			}
		}
		out[[3]string{r.Metric["namespace"], r.Metric["pod"], r.Metric["container"]}] = points
	}
	return out, nil
}
