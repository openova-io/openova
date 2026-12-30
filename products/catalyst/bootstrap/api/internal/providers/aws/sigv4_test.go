package aws

import (
	"bufio"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The suite's example credentials, region and service: public sample data
// of the vendor's test suite, not a credential of any account.
var (
	vectorCreds   = credentials{accessKey: "AKIDEXAMPLE", secretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	vectorRegion  = "us-east-1"
	vectorService = "service"
	vectorNow     = time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
)

// readVectors reads testdata/aws4-testsuite.txt: a preamble, then one section
// per file of the suite, opened by "-- <vector>.<ext> --". It returns the
// files by name and the names of the vectors in their order.
func readVectors(t *testing.T) (map[string]string, []string) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "aws4-testsuite.txt"))
	if err != nil {
		t.Fatalf("open the test suite: %v", err)
	}
	defer func() { _ = f.Close() }()
	files := map[string]string{}
	var order []string
	var name string
	var lines []string
	flush := func() {
		if name != "" {
			files[name] = strings.Join(lines, "\n")
		}
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "-- ") && strings.HasSuffix(line, " --") {
			flush()
			name = strings.TrimSuffix(strings.TrimPrefix(line, "-- "), " --")
			lines = nil
			if vector, ok := strings.CutSuffix(name, ".req"); ok {
				order = append(order, vector)
			}
			continue
		}
		if name != "" {
			lines = append(lines, line)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read the test suite: %v", err)
	}
	flush()
	return files, order
}

// parseVectorRequest builds the request of a .req file: the request line,
// the headers up to a blank line, and the body after it.
func parseVectorRequest(t *testing.T, raw string) (*http.Request, []byte) {
	t.Helper()
	lines := strings.Split(raw, "\n")
	method, rest, ok := strings.Cut(lines[0], " ")
	target, okProto := strings.CutSuffix(rest, " HTTP/1.1")
	if !ok || !okProto {
		t.Fatalf("request line %q is not METHOD PATH HTTP/1.1", lines[0])
	}
	header := http.Header{}
	host := ""
	i := 1
	for ; i < len(lines) && lines[i] != ""; i++ {
		k, v, found := strings.Cut(lines[i], ":")
		if !found {
			t.Fatalf("header line %q has no ':'", lines[i])
		}
		if strings.EqualFold(k, "host") {
			host = v
			continue
		}
		header.Add(k, v)
	}
	var body []byte
	if i < len(lines) {
		body = []byte(strings.Join(lines[i+1:], "\n"))
	}
	u, err := url.Parse("https://" + host + target)
	if err != nil {
		t.Fatalf("request target %q: %v", target, err)
	}
	return &http.Request{Method: method, URL: u, Host: host, Header: header}, body
}

// TestSigV4VendorVectors reproduces the vendor's Signature Version 4 suite:
// for every vector the canonical request, the string to sign and the
// Authorization header match the suite byte for byte.
func TestSigV4VendorVectors(t *testing.T) {
	files, order := readVectors(t)
	if len(order) < 5 {
		t.Fatalf("the suite holds %d vectors, want at least 5", len(order))
	}
	for _, vector := range order {
		t.Run(vector, func(t *testing.T) {
			for _, ext := range []string{".creq", ".sts", ".authz"} {
				if _, ok := files[vector+ext]; !ok {
					t.Fatalf("the suite has no %s%s", vector, ext)
				}
			}
			req, body := parseVectorRequest(t, files[vector+".req"])
			got, err := sign(req, body, vectorCreds, vectorRegion, vectorService, vectorNow)
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if got.canonical != files[vector+".creq"] {
				t.Errorf("canonical request\n got: %q\nwant: %q", got.canonical, files[vector+".creq"])
			}
			if got.toSign != files[vector+".sts"] {
				t.Errorf("string to sign\n got: %q\nwant: %q", got.toSign, files[vector+".sts"])
			}
			if got.authorization != files[vector+".authz"] {
				t.Errorf("authorization\n got: %q\nwant: %q", got.authorization, files[vector+".authz"])
			}
			if h := req.Header.Get("Authorization"); h != got.authorization {
				t.Errorf("the Authorization header is %q, want the signature %q", h, got.authorization)
			}
		})
	}
}

// TestSignSetsTheRequestTime: a request without X-Amz-Date is signed at now,
// and the header carries that time.
func TestSignSetsTheRequestTime(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://example.amazonaws.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := sign(req, nil, vectorCreds, vectorRegion, vectorService, vectorNow)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if d := req.Header.Get(headerAmzDate); d != "20150830T123600Z" {
		t.Fatalf("X-Amz-Date is %q, want 20150830T123600Z", d)
	}
	const want = "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"
	if got.authorization != want {
		t.Fatalf("authorization %q, want the get-vanilla vector %q", got.authorization, want)
	}
}

// TestSignRefusesABadRequestTime: a request time that is not of the layout
// of X-Amz-Date is refused, never signed.
func TestSignRefusesABadRequestTime(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://example.amazonaws.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(headerAmzDate, "2015-08-30")
	if _, err := sign(req, nil, vectorCreds, vectorRegion, vectorService, vectorNow); err == nil {
		t.Fatal("sign accepted the request time 2015-08-30")
	}
	if h := req.Header.Get("Authorization"); h != "" {
		t.Fatalf("a refused request carries Authorization %q", h)
	}
}

// TestCanonicalQueryIsSendable: the canonical query of a query the adapter
// builds is the same query once more, so what is sent is what is signed.
func TestCanonicalQueryIsSendable(t *testing.T) {
	raw := canonicalQuery("Filter.1.Value.1=a b&Action=DescribeInstances&Filter.1.Name=vpc-id")
	if want := "Action=DescribeInstances&Filter.1.Name=vpc-id&Filter.1.Value.1=a%20b"; raw != want {
		t.Fatalf("canonical query %q, want %q", raw, want)
	}
	if again := canonicalQuery(raw); again != raw {
		t.Fatalf("the canonical query is not stable: %q then %q", raw, again)
	}
}
