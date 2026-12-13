package main

// A minimal OpenBao HTTP client: the lab talks to the dev server on 127.0.0.1:8200.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var httpc = &http.Client{Timeout: 30 * time.Second}

type bao struct {
	addr, token string
}

type reply struct {
	code int
	data map[string]any
	auth map[string]any
	top  map[string]any
	errs string
}

func (b *bao) with(tok string) *bao { return &bao{addr: b.addr, token: tok} }

func (b *bao) do(method, path string, body any) reply {
	var rdr io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rdr = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, b.addr+"/v1/"+path, rdr)
	if err != nil {
		return reply{code: -1, errs: err.Error()}
	}
	if b.token != "" {
		req.Header.Set("X-Vault-Token", b.token)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return reply{code: -1, errs: err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	r := reply{code: resp.StatusCode}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &r.top)
	}
	if d, ok := r.top["data"].(map[string]any); ok {
		r.data = d
	}
	if a, ok := r.top["auth"].(map[string]any); ok {
		r.auth = a
	}
	if e, ok := r.top["errors"].([]any); ok {
		var parts []string
		for _, x := range e {
			parts = append(parts, fmt.Sprint(x))
		}
		r.errs = strings.Join(parts, "; ")
	}
	return r
}

// brief is the status code plus the error text, cut short; it never carries response data.
func (r reply) brief() string {
	if r.errs == "" {
		return fmt.Sprint(r.code)
	}
	e := strings.ReplaceAll(r.errs, "\n", " ")
	if len(e) > 170 {
		e = e[:170] + "..."
	}
	return fmt.Sprintf("%d (%s)", r.code, e)
}

func str(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[k]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}
