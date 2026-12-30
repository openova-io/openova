package suite

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The old logins. The parent held one login per region: the account
// kube-system/parent-bootstrap, one kubeconfig for each. After the parent
// release every region must refuse it. Part two tries each one against the
// region's own API server and tells three outcomes apart:
//
//	refused     the API server, proven by the certificate authority of the
//	            login itself, answered HTTP 401 with a Kubernetes Status
//	            "Unauthorized". This is the only pass.
//	accepted    it answered anything that needs the login to be known: 2xx, or
//	            403, which refuses the act and not the person. A failure.
//	not judged  no answer, a refused connection, another certificate, or an
//	            answer that is not the API server's. Never a pass: an address
//	            that does not answer has refused nobody.
//
// A login only counts when it is the file part one read that region with (its
// digest is in the sealed partial record): any made-up token is refused too.
// No address, token or certificate reaches the evidence or an error.

type loginOutcome string

const (
	loginRefused   loginOutcome = "refused"
	loginAccepted  loginOutcome = "accepted"
	loginNotJudged loginOutcome = "not judged"
)

const (
	oldLoginSuffix   = ".kubeconfig"
	oldLoginAttempts = 3
	oldLoginTimeout  = 15 * time.Second
	oldLoginPath     = "/api/v1/namespaces?limit=1"
)

// oldLogin is what one kubeconfig holds.
type oldLogin struct {
	server, serverName, token string
	ca, cert, key             []byte
}

var kubeconfigLine = regexp.MustCompile(`^[\s-]*"?(server|tls-server-name|proxy-url|insecure-skip-tls-verify|token|tokenFile|exec|auth-provider|username|certificate-authority|certificate-authority-data|client-certificate|client-certificate-data|client-key|client-key-data)"?\s*:\s*(.*?)\s*,?\s*$`)

// parseOldLogin reads a kubeconfig with one cluster and one user, each value
// on a line of its own, as every tool that writes one does. Anything else is
// an error, whose text holds no value of the file.
func parseOldLogin(raw []byte) (oldLogin, error) {
	got := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		m := kubeconfigLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		if _, twice := got[m[1]]; twice {
			return oldLogin{}, fmt.Errorf("the login names %s twice", m[1])
		}
		got[m[1]] = strings.Trim(m[2], `"'`)
	}
	if sc.Err() != nil {
		return oldLogin{}, errors.New("the login cannot be read")
	}
	known := []string{"server", "tls-server-name", "token", "certificate-authority-data", "client-certificate-data", "client-key-data"}
	for k := range got {
		if !slices.Contains(known, k) {
			return oldLogin{}, fmt.Errorf("the login uses %s, which this check does not follow", k)
		}
	}
	l := oldLogin{server: strings.TrimRight(got["server"], "/"), serverName: got["tls-server-name"], token: got["token"]}
	var errs [3]error
	l.ca, errs[0] = base64.StdEncoding.DecodeString(got["certificate-authority-data"])
	l.cert, errs[1] = base64.StdEncoding.DecodeString(got["client-certificate-data"])
	l.key, errs[2] = base64.StdEncoding.DecodeString(got["client-key-data"])
	u, err := url.Parse(l.server)
	switch {
	case errs[0] != nil || errs[1] != nil || errs[2] != nil:
		return oldLogin{}, errors.New("a certificate of the login is not base64")
	case err != nil || u.Scheme != "https" || u.Host == "":
		return oldLogin{}, errors.New("the login names no https server")
	case len(l.ca) == 0:
		return oldLogin{}, errors.New("the login names no certificate authority, so the server cannot be proven")
	case l.token == "" && (len(l.cert) == 0 || len(l.key) == 0):
		return oldLogin{}, errors.New("the login holds neither a token nor a client certificate")
	}
	return l, nil
}

// try calls the API server with the login.
func (l oldLogin) try(ctx context.Context, sleep sleeper, ev Evidence) (loginOutcome, string) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(l.ca) {
		return loginNotJudged, "the login's certificate authority cannot be read"
	}
	conf := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: l.serverName}
	if len(l.cert) > 0 {
		pair, err := tls.X509KeyPair(l.cert, l.key)
		if err != nil {
			return loginNotJudged, "the login's client certificate cannot be read"
		}
		// Sent whatever authorities the server names: an API server that no
		// longer asks for this one must refuse it, not never see it.
		conf.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
	}
	client := &http.Client{Timeout: oldLoginTimeout,
		Transport:     &http.Transport{TLSClientConfig: conf, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	why := ""
	for n := 1; n <= oldLoginAttempts; n++ {
		ev["attempts"] = n
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.server+oldLoginPath, nil)
		if err != nil {
			return loginNotJudged, "the login's server is not an address"
		}
		req.Header.Set("Accept", "application/json")
		if l.token != "" {
			req.Header.Set("Authorization", "Bearer "+l.token)
		}
		res, err := client.Do(req)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
			_ = res.Body.Close()
			ev["http"] = res.StatusCode
			outcome, text := judgeOldLoginAnswer(res.StatusCode, body)
			if outcome != loginNotJudged {
				return outcome, text
			}
			why = text
		} else {
			why = dialWords(err)
			ev["dial"] = why
		}
		if n < oldLoginAttempts {
			if err := sleep(ctx, 10*time.Second); err != nil {
				break
			}
		}
	}
	return loginNotJudged, why
}

// judgeOldLoginAnswer judges one answer of the server.
func judgeOldLoginAnswer(code int, body []byte) (loginOutcome, string) {
	var st struct {
		Kind   string `json:"kind"`
		Reason string `json:"reason"`
		Code   int    `json:"code"`
	}
	_ = json.Unmarshal(body, &st)
	switch {
	case code == http.StatusUnauthorized && st.Kind == "Status" && st.Reason == "Unauthorized" && st.Code == http.StatusUnauthorized:
		return loginRefused, "HTTP 401, Unauthorized, from the API server"
	case code >= 200 && code < 300 || code == http.StatusForbidden:
		return loginAccepted, fmt.Sprintf("the API server still knows the login: HTTP %d", code)
	}
	return loginNotJudged, fmt.Sprintf("HTTP %d is not an answer of an API server about the login", code)
}

// dialWords says why no answer came, without the address.
func dialWords(err error) string {
	var unknown x509.UnknownAuthorityError
	var host x509.HostnameError
	var invalid x509.CertificateInvalidError
	var timeout interface{ Timeout() bool }
	switch {
	case errors.As(err, &unknown), errors.As(err, &host), errors.As(err, &invalid):
		return "the address shows a certificate that is not the region's"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the address refused the connection"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "the address did not answer in time"
	}
	return "the connection failed"
}

// findOldLogin returns the content of the login file in dir whose digest is
// digest. The file's name says nothing: only the digest ties it to a region.
func findOldLogin(dir, digest string) ([]byte, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*"+oldLoginSuffix))
	if err != nil || len(files) == 0 {
		return nil, errors.New("the folder of the old logins holds none")
	}
	for _, f := range files {
		raw, err := os.ReadFile(f) // #nosec G304 -- a file of the folder that the run names
		if err != nil {
			continue
		}
		if sum := sha256.Sum256(raw); digest != "" && "sha256:"+hex.EncodeToString(sum[:]) == digest {
			return raw, nil
		}
	}
	return nil, errors.New("no file of the folder is the login that part one read the region with")
}

// tryOldLogin judges the old login of one region.
func tryOldLogin(ctx context.Context, dir, region, digest string, sleep sleeper, ev Evidence) (loginOutcome, string) {
	ev["region"] = region
	if dir == "" {
		return loginNotJudged, "the run was not given the parent's old logins (--old-logins)"
	}
	raw, err := findOldLogin(dir, digest)
	if err != nil {
		return loginNotJudged, err.Error()
	}
	login, err := parseOldLogin(raw)
	if err != nil {
		return loginNotJudged, err.Error()
	}
	ev["login"] = "client certificate"
	if login.token != "" {
		ev["login"] = "token"
	}
	return login.try(ctx, sleep, ev)
}

// workingLogin returns the digest of the login file name of dir when its server
// takes the login, and else why not; both are empty when there is no such file.
func workingLogin(ctx context.Context, dir, name string, sleep sleeper) (digest, why string) {
	if dir == "" {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- a file of the folder that the run names
	if errors.Is(err, os.ErrNotExist) {
		return "", ""
	}
	if err != nil {
		return "", "its file cannot be read"
	}
	login, err := parseOldLogin(raw)
	if err != nil {
		return "", err.Error()
	}
	if outcome, why := login.try(ctx, sleep, Evidence{}); outcome != loginAccepted {
		return "", "the region did not take it: " + why
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), ""
}

// removeOldLogins deletes the login files of dir, and only them.
func removeOldLogins(dir string) error {
	if dir == "" {
		return nil
	}
	files, err := filepath.Glob(filepath.Join(dir, "*"+oldLoginSuffix))
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, errors.New("an old login could not be deleted"))
		}
	}
	return errors.Join(errs...)
}
