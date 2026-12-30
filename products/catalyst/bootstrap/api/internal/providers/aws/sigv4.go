// sigv4.go — the vendor's request signing, Signature Version 4, written with
// the standard library alone, as huawei/sigv3.go signs for the second cloud.
// TestSigV4VendorVectors proves it against the vendor's published test suite
// (testdata/aws4-testsuite.txt): the canonical request, the string to sign
// and the Authorization header of every vector match byte for byte.
//
// The steps are the vendor's:
//
//  1. the canonical request: the method, the URI-encoded path, the query in
//     sorted order, the headers in sorted order with their values trimmed,
//     the names of the signed headers, and the SHA-256 of the body, one per
//     line;
//  2. the string to sign: the algorithm, the request time, the credential
//     scope (date/region/service/aws4_request) and the SHA-256 of the
//     canonical request;
//  3. the signing key: HMAC-SHA256 chained from "AWS4" and the secret key
//     over the date, the region, the service and "aws4_request";
//  4. the Authorization header: the access key and scope, the signed headers
//     and the hex HMAC of the string to sign under the signing key.
package aws

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	// sigAlgorithm names the signing algorithm in the string to sign and in
	// the Authorization header.
	sigAlgorithm = "AWS4-HMAC-SHA256"
	// amzDateLayout is the request time of the header X-Amz-Date.
	amzDateLayout = "20060102T150405Z"
	// headerAmzDate carries the request time; it is signed.
	headerAmzDate = "X-Amz-Date"
)

// credentials are an access key and its secret key.
type credentials struct {
	accessKey string
	secretKey string
}

// signature holds the three results of signing one request: the canonical
// request, the string to sign and the Authorization header.
type signature struct {
	canonical     string
	toSign        string
	authorization string
}

// sign signs req, whose body is body, for service in region with c at now.
// It sets X-Amz-Date to now when the header is absent (a header that is set
// is signed as it is) and sets Authorization. Every header req holds when it
// is called is signed, the host always; headers a transport adds later are
// not. It refuses a request time that is not of the layout of X-Amz-Date.
func sign(req *http.Request, body []byte, c credentials, region, service string, now time.Time) (signature, error) {
	amzDate := req.Header.Get(headerAmzDate)
	if amzDate == "" {
		amzDate = now.UTC().Format(amzDateLayout)
		req.Header.Set(headerAmzDate, amzDate)
	}
	if _, err := time.Parse(amzDateLayout, amzDate); err != nil {
		return signature{}, errors.New("aws: the request time " + amzDate + " is not of the layout " + amzDateLayout)
	}
	creq, signed := canonicalRequest(req, body)
	scope := amzDate[:8] + "/" + region + "/" + service + "/aws4_request"
	sts := stringToSign(amzDate, scope, creq)
	mac := hmacSHA256(signingKey(c.secretKey, amzDate[:8], region, service), []byte(sts))
	authz := sigAlgorithm + " Credential=" + c.accessKey + "/" + scope + ", SignedHeaders=" + signed + ", Signature=" + hex.EncodeToString(mac)
	req.Header.Set("Authorization", authz)
	return signature{canonical: creq, toSign: sts, authorization: authz}, nil
}

// canonicalRequest returns the canonical request of req with body and the
// names of the signed headers joined by ";".
func canonicalRequest(req *http.Request, body []byte) (string, string) {
	path := req.URL.Path
	if path == "" {
		path = "/"
	}
	headers := map[string][]string{}
	for name, values := range req.Header {
		lower := strings.ToLower(name)
		if lower == "authorization" || lower == "host" {
			continue
		}
		for _, v := range values {
			headers[lower] = append(headers[lower], strings.Join(strings.Fields(v), " "))
		}
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers["host"] = []string{host}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(req.Method + "\n")
	b.WriteString(uriEncode(path, false) + "\n")
	b.WriteString(canonicalQuery(req.URL.RawQuery) + "\n")
	for _, name := range names {
		b.WriteString(name + ":" + strings.Join(headers[name], ",") + "\n")
	}
	signed := strings.Join(names, ";")
	b.WriteString("\n" + signed + "\n")
	b.WriteString(hexSHA256(body))
	return b.String(), signed
}

// canonicalQuery returns the query raw in the vendor's canonical form: every
// name and value decoded, then encoded with uriEncode, the pairs sorted by
// name and then by value, joined by "&". A name without "=" has the empty
// value. The result is also a valid query to send.
func canonicalQuery(raw string) string {
	if raw == "" {
		return ""
	}
	type pair struct{ name, value string }
	var pairs []pair
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		pairs = append(pairs, pair{uriEncode(unescape(name), true), uriEncode(unescape(value), true)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].name != pairs[j].name {
			return pairs[i].name < pairs[j].name
		}
		return pairs[i].value < pairs[j].value
	})
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.name + "=" + p.value
	}
	return strings.Join(out, "&")
}

// unescape decodes the percent escapes of s; an escape that is not two hex
// digits is kept as it is. A "+" stays a "+": the vendor reads it so.
func unescape(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			b = append(b, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
			continue
		}
		b = append(b, s[i])
	}
	return string(b)
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// uriEncode encodes every byte of s except the unreserved characters
// A-Z a-z 0-9 - . _ ~ as %XX with upper-case hex; "/" is kept unless
// encodeSlash.
func uriEncode(s string, encodeSlash bool) string {
	const upper = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(upper[c>>4])
			b.WriteByte(upper[c&15])
		}
	}
	return b.String()
}

// stringToSign returns the string to sign of the canonical request creq at
// the request time amzDate under the credential scope scope.
func stringToSign(amzDate, scope, creq string) string {
	return sigAlgorithm + "\n" + amzDate + "\n" + scope + "\n" + hexSHA256([]byte(creq))
}

// signingKey derives the key of one day, region and service from secret.
func signingKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), []byte(date))
	k = hmacSHA256(k, []byte(region))
	k = hmacSHA256(k, []byte(service))
	return hmacSHA256(k, []byte("aws4_request"))
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
