#!/usr/bin/env bash
# test-prov-preflight-parent-address.sh - item 2c of scripts/prov-preflight.sh reads the
# parent's public address once over a connection whose certificate is checked, and refuses the
# create when that fails. The parent is a real TLS server on 127.0.0.1 with a certificate made
# here, which no public authority signed; the real curl calls it. A case that must pass trusts
# that certificate through CURL_CA_BUNDLE. Every other call of the script meets a stand-in
# (kubectl, git, gh, and curl for any other host): nothing leaves this host.
#   kubectl: the address the parent hands out from $T/address; no such file = unreadable
#   server:  one line per request in $T/requests: <path> <Authorization or -> <Cookie or ->
# A line with ❌ is a refusal: the script prints one only through bad(), which makes it exit 1.
# Usage: bash scripts/tests/test-prov-preflight-parent-address.sh   Exit 0: every case passed.
set -uo pipefail
export KUBECONFIG=/dev/null

here="$(cd "$(dirname "$0")/../.." && pwd)"
t="$(mktemp -d)"; server=""
trap '[ -z "$server" ] || kill "$server" 2>/dev/null; rm -rf "$t"' EXIT
mkdir -p "$t/bin" "$t/home"
REAL_CURL="$(command -v curl)" || { echo "FAIL curl is missing"; exit 1; }
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=localhost -addext subjectAltName=DNS:localhost \
  -keyout "$t/key.pem" -out "$t/cert.pem" 2>/dev/null || { echo "FAIL no test certificate"; exit 1; }
command -v go > /dev/null || { echo "FAIL go is missing (the test server is built here)"; exit 1; }
# The parent: answers GET of the version route with 200 and every other GET with a redirect to it, and writes
# one line per GET to $t/requests. Built outside any module (standard library only), before HOME changes below.
cat > "$t/server.go" <<'EOF'
package main

import (
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
)

func header(r *http.Request, name string) string {
	if v := r.Header.Values(name); len(v) > 0 {
		return v[0]
	}
	return "-"
}

func main() {
	t := os.Args[1]
	cert, err := tls.LoadX509KeyPair(t+"/cert.pem", t+"/key.pem")
	if err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	var mu sync.Mutex
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		mu.Lock()
		if fh, err := os.OpenFile(t+"/requests", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintf(fh, "%s %s %s\n", r.RequestURI, header(r, "Authorization"), header(r, "Cookie"))
			fh.Close()
		}
		mu.Unlock()
		w.Header().Set("Location", "/sovereign/api/v1/version")
		w.Header().Set("Content-Length", "0")
		if r.RequestURI == "/sovereign/api/v1/version" {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusFound)
		}
	})
	if err := os.WriteFile(t+"/port.new", []byte(strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)), 0o600); err != nil {
		log.Fatal(err)
	}
	if err := os.Rename(t+"/port.new", t+"/port"); err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ErrorLog: log.New(io.Discard, "", 0)}
	log.Fatal(srv.Serve(tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}})))
}
EOF
(cd "$t" && env GOWORK=off GOFLAGS= GO111MODULE=on go build -o server server.go) \
  || { echo "FAIL the test server did not build"; exit 1; }
"$t/server" "$t" 2>/dev/null & server=$!
for _ in $(seq 100); do [ -s "$t/port" ] && break; sleep 0.1; done
[ -s "$t/port" ] || { echo "FAIL the test server did not start"; exit 1; }
port="$(cat "$t/port")"

cat > "$t/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  "-n catalyst exec deploy/catalyst-api "*CATALYST_API_PUBLIC_URL*) [ -f "$T/address" ] && cat "$T/address" ;;
  *) exit 1 ;;
esac
EOF
cat > "$t/bin/curl" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  *://localhost:*|*://127.0.0.1:*) exec "$REAL_CURL" "$@" ;;
  *"/sovereign/api/v1/version") echo "$*" >> "$T/default"; printf '\nstatus 200' ;;
  *) echo '{"deployments":[]}' ;;
esac
EOF
printf '#!/usr/bin/env bash\nexit 1\n' > "$t/bin/gh"
cp "$t/bin/gh" "$t/bin/git"
chmod +x "$t/bin/"*
echo insecure > "$t/home/.curlrc"   # a machine that switched the check off: item 2c must not follow it
export T="$t" REAL_CURL HOME="$t/home" PATH="$t/bin:$PATH" no_proxy='*'
unset COOK HW_TFVARS GITOPS_BRANCH CURL_CA_BUNDLE SSL_CERT_FILE CURL_HOME XDG_CONFIG_HOME
failed=0

run() { # run <address, - for unreadable> <trusted: 0|1> [<PREFLIGHT_BEFORE_WIPE>]
  rm -f "$t/address" "$t/requests" "$t/default"; : > "$t/requests"
  [ "$1" = - ] || printf '%s' "$1" > "$t/address"
  local trust=(); [ "$2" = 0 ] || trust=("CURL_CA_BUNDLE=$t/cert.pem")
  env "${trust[@]}" BEARER=stand-in PREFLIGHT_BEFORE_WIPE="${3:-0}" \
    bash "$here/scripts/prov-preflight.sh" new.example.test bucket > "$t/out" 2>&1
  grep -F ' 2c. ' "$t/out" > "$t/line"
}
check() { # check <case> <✅|❌> <text the line carries> <requests the parent answered>
  local why=""
  [ "$(wc -l < "$t/line")" = 1 ] && grep -q -F "  $2 2c. " "$t/line" && grep -q -F -- "$3" "$t/line" || why="the line"
  [ "$(cat "$t/requests")" = "$4" ] || why="$why, the requests: $(cat "$t/requests")"
  if [ -z "$why" ]; then echo "ok   $1"; else echo "FAIL $1 ($why)"; sed 's/^/     | /' "$t/line"; failed=1; fi
}
once="/sovereign/api/v1/version - -"

run "https://localhost:${port}/sovereign" 0
check "a certificate no public authority signed stops the create" ❌ "is not accepted (curl: (60)" ""
run "https://localhost:${port}/sovereign" 0 1
check "the same before the wipe" ❌ "could not arrive" ""
run "https://localhost:${port}/sovereign" 1
check "a certificate this machine trusts passes, read once and without a credential" ✅ "its certificate is valid" "$once"
run "https://127.0.0.1:${port}/sovereign" 1
check "a trusted certificate of another name stops the create" ❌ "is not accepted (curl: (60)" ""
run "https://localhost:${port}/elsewhere" 1
check "a redirect is no answer" ❌ "answers 302 instead of 200" "/elsewhere/api/v1/version - -"
run "http://localhost:${port}/sovereign" 1
check "an address without https stops the create" ❌ "does not answer" ""
run "https://localhost:1/sovereign" 1
check "a parent that does not answer stops the create" ❌ "does not answer" ""
run - 1
check "an address that cannot be read stops the create" ❌ "could not be read" ""
run "" 1
check "no address set: the provisioner's default is read" ✅ "/sovereign from outside" ""
[ -f "$t/default" ] && [ "$(wc -l < "$t/default")" = 1 ] || { echo "FAIL the default address was not read once"; failed=1; }

if [ "$failed" = 0 ]; then echo "every case passed"; else echo "a case failed"; fi
exit "$failed"
