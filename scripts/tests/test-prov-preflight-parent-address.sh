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
cat > "$t/server.py" <<'EOF'
import http.server, os, ssl, sys
t = sys.argv[1]
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(t + "/requests", "a") as fh:
            fh.write("%s %s %s\n" % (self.path, self.headers.get("Authorization", "-"), self.headers.get("Cookie", "-")))
        self.send_response(200 if self.path == "/sovereign/api/v1/version" else 302)
        self.send_header("Location", "/sovereign/api/v1/version")
        self.send_header("Content-Length", "0")
        self.end_headers()
    def log_message(self, *a): pass
s = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
c.load_cert_chain(t + "/cert.pem", t + "/key.pem")
s.socket = c.wrap_socket(s.socket, server_side=True, do_handshake_on_connect=False)
with open(t + "/port.new", "w") as fh:
    fh.write(str(s.server_address[1]))
os.rename(t + "/port.new", t + "/port")
s.serve_forever()
EOF
python3 "$t/server.py" "$t" 2>/dev/null & server=$!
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
