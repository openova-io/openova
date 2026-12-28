#!/usr/bin/env bash
# bp-openbao — the openbao-config reconciler, run for real against a fake
# OpenBao (ADR-0015, Refs #7067).
#
# Runs files/openbao-config-reconcile.sh — the exact script the Deployment
# mounts — against a fake OpenBao HTTP API, with the chart's own rendered
# desired state (region A of a two-region registry):
#
#   I1  tick 1 applies EVERY manifest op; the jwt mount and the secrets mounts
#       secret, mounted and transit (SEC-190), ssh (SEC-310) and db (SEC-290)
#       are enabled once;
#   I2  tick 2 is idempotent: no auth or secrets mount is re-enabled, the
#       stored state is byte-identical to tick 1, the login token is reused
#       (one login);
#   I3  a peer whose discovery URL does not answer: its 8 ops are skipped and
#       the tick reports pending; every other op is still applied;
#   I4  login refused (role not bound yet) ⇒ zero writes, tick pending;
#   I5  a failed POLICY write ends the tick before any role is written;
#   I6  every AUTH_ACCESSOR_KUBERNETES in a payload is posted as the accessor
#       of the login mount (also in the policies of SEC-190), every
#       AUTH_ACCESSOR_OF(<mount>) as the accessor of that mount, enabled in
#       the same tick (SEC-259); a payload without one is posted byte-identical;
#   I7  no accessor for the login mount ⇒ the tick ends non-zero with
#       "WARN: no accessor for kubernetes" and that payload is not posted;
#   I8  a probe of a public name is checked against the system roots, a probe
#       of an in-cluster name against the listener CA, over real TLS: the op of
#       a public name served with a certificate the listener CA did not sign is
#       applied, and an op whose server the wrong authority signed waits;
#   I9  the log names the cause of a failed write, mount and login: the HTTP code
#       with the server's errors, or curl's exit when no answer comes; neither
#       the token nor the service-account token is in any log of this test;
#   I10 a peer that takes the call and never answers costs a tick one time limit
#       for all its ops, and the tick applies everything else;
#   I11 a second region whose authority nobody signed yet: role cert-manager-pki
#       alone waits (cert-manager's login is refused, so its requests wait) and
#       every other op is applied; the first tick after the signing writes it;
#   I12 a token with less than two minutes left is not used for the next op: the
#       tick logs in again before it; one with more left is reused (I2, 15 min);
#   I13 a token the store ends in the middle of a tick: the refused op is sent
#       once more with a new login, every op is applied once and none reported;
#   I14 an op refused for another reason (HTTP 403 while the login stands) is
#       sent once, reported with its cause, and asks for no new login.
#
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
TMP="$(mktemp -d)"
cleanup() { for p in ${SRV_PID:-} ${TLS_PIDS:-}; do kill "$p" 2>/dev/null || true; done; rm -rf "$TMP"; }
trap cleanup EXIT
cd "$CHART_DIR"
if ! ls charts/*.tgz >/dev/null 2>&1; then helm dependency build >/dev/null; fi
command -v curl >/dev/null || { echo "FAIL: curl required"; exit 1; }

A="hw-me-east-215-a-rtz-prod"; B="hw-me-east-215-b-rtz-prod"
python3 -c 'import json,sys; print(json.dumps({"peerTrust": {"selfRegion": sys.argv[1], "regions": json.dumps([{"cloudRegion": sys.argv[1]}, {"cloudRegion": sys.argv[2]}])}}))' "$A" "$B" > "$TMP/v.json"
helm template openbao . --namespace openbao -f "$TMP/v.json" > "$TMP/render.yaml"
helm template openbao . --namespace openbao -f "$TMP/v.json" --set pki.enabled=true --set pki.regionRole=secondary \
  --set pki.domain=example.test --set pki.primaryRegion="$B" > "$TMP/render-secondary.yaml"

# ── fake OpenBao ──────────────────────────────────────────────────────────
cat > "$TMP/fake.py" <<'PYEOF'
import json, sys, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
CTL = {"login_ok": True, "fail": set(), "authority": False, "lease": 900, "deny": set(), "ends_after": 0, "live": False}
K8S = {"kubernetes/": {"accessor": "auth_kubernetes_f00d", "type": "kubernetes"}}
BASE_SMOUNTS = {"cubbyhole/": {"type": "cubbyhole"}, "identity/": {"type": "identity"}, "sys/": {"type": "system"}}
STATE, MOUNTS, SMOUNTS, LOG = {}, dict(K8S), dict(BASE_SMOUNTS), []
class H(BaseHTTPRequestHandler):
    def _known(self): return CTL["live"] and self.headers.get("X-Vault-Token") == "t1"
    def log_message(self, *a): pass
    def _send(self, code, body=None):
        b = json.dumps(body, separators=(",", ":")).encode() if body is not None else b""
        self.send_response(code); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
    def do_GET(self):
        p = self.path
        if p.startswith("/ctl/state"): return self._send(200, {"state": STATE, "mounts": sorted(MOUNTS), "smounts": sorted(SMOUNTS), "log": LOG})
        if p.startswith(("/peer-up/", "/peer-hang/")): return self._send(200, {"issuer": "x"}) if "up" in p else (LOG.append(("hang", "")), time.sleep(30))
        if p == "/v1/pki/issuer/default/pem": return self._send(200, {}) if CTL["authority"] else self._send(500, {"errors": ["no default issuer currently configured"]})
        if p == "/v1/auth/token/lookup-self":
            return self._send(200, {"data": {}}) if self._known() else self._send(403, {"errors": ["denied"]})
        if p == "/v1/sys/auth":
            if not self._known(): return self._send(403, {"errors": ["denied"]})
            return self._send(200, dict(MOUNTS))
        if p == "/v1/sys/mounts":
            if not self._known(): return self._send(403, {"errors": ["denied"]})
            return self._send(200, dict(SMOUNTS))
        self._send(404, {"errors": ["nf"]})
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n).decode()
        p = self.path
        if p.startswith("/ctl/"):
            c = json.loads(body); CTL["login_ok"] = c.get("login_ok", True); CTL["fail"] = set(c.get("fail", [])); CTL["authority"] = c.get("authority", False); CTL["lease"] = c.get("lease", 900)
            CTL["deny"] = set(c.get("deny", [])); CTL["ends_after"] = c.get("ends_after", 0); CTL["live"] = False
            STATE.clear(); LOG.clear(); MOUNTS.clear(); SMOUNTS.clear(); SMOUNTS.update(BASE_SMOUNTS)
            if not c.get("no_k8s"): MOUNTS.update(K8S)
            return self._send(204)
        if p == "/v1/auth/kubernetes/login":
            LOG.append(("login", ""))
            j = json.loads(body)
            if CTL["login_ok"] and j.get("role") == "openbao-config-admin" and j.get("jwt") == "sa-jwt":
                CTL["live"] = True
                return self._send(200, {"lease_duration": 0, "auth": {"client_token": "t1", "lease_duration": CTL["lease"], "renewable": True}})
            return self._send(400, {"errors": ["role not found"]})
        if not self._known(): return self._send(403, {"errors": ["denied"]})
        api = p[len("/v1/"):]
        json.loads(body)  # every payload must be valid JSON
        if api in CTL["deny"]: LOG.append(("deny", api)); return self._send(403, {"errors": ["1 error occurred: permission denied"]})
        if CTL["ends_after"] and sum(1 for l in LOG if l[0] != "login") == CTL["ends_after"]:
            CTL["ends_after"] = 0; CTL["live"] = False; return self._send(403, {"errors": ["permission denied"]})
        if api in CTL["fail"]: LOG.append(("fail", api)); return self._send(500, {"errors": ["boom"]})
        if api.startswith("sys/auth/"):
            m = api[len("sys/auth/"):] + "/"
            LOG.append(("mount", api))
            if m in MOUNTS: return self._send(400, {"errors": ["path is already in use"]})
            MOUNTS[m] = dict(accessor="auth_" + m[:-1].replace("-", "_") + "_f00d", **json.loads(body)); return self._send(204)
        if api.startswith("sys/mounts/"):
            m = api[len("sys/mounts/"):] + "/"
            LOG.append(("smount", api))
            if m in SMOUNTS: return self._send(400, {"errors": ["path is already in use"]})
            SMOUNTS[m] = json.loads(body); return self._send(204)
        LOG.append(("write", api)); STATE[api] = body; self._send(204)
srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
print(srv.server_address[1], flush=True)
srv.serve_forever()
PYEOF
python3 "$TMP/fake.py" > "$TMP/port" &
SRV_PID=$!
for _ in $(seq 50); do [ -s "$TMP/port" ] && break; sleep 0.1; done
PORT="$(head -1 "$TMP/port")"
BASE="http://127.0.0.1:${PORT}"

# Desired state exactly as the chart renders it; the peer's in-cluster
# discovery URL is pointed at the fake (up) or at a closed port (down).
# "ca" is the second region: its own store is the fake too (I11).
python3 - "$TMP" "https://openbao-${B}.openbao.svc.cluster.local:8202" "$BASE" <<'PYEOF'
import os, sys, yaml
tmp, url, base = sys.argv[1:]
for name, render, target in (("up", "render", f"{base}/peer-up"), ("down", "render", "http://127.0.0.1:1/peer-down"), ("hang", "render", f"{base}/peer-hang"), ("ca", "render-secondary", f"{base}/peer-up")):
    cm = next(d for d in yaml.safe_load_all(open(f"{tmp}/{render}.yaml")) if d and d["kind"] == "ConfigMap" and d["metadata"]["name"] == "openbao-config-desired")
    d = os.path.join(tmp, "desired-" + name); os.makedirs(d)
    for k, v in cm["data"].items():
        open(os.path.join(d, k), "w").write(v.replace(url, target) if k == "manifest" else v)
PYEOF
sed -i "s#https://openbao\.openbao\.svc\.cluster\.local:8202#$BASE#g" "$TMP/desired-ca/manifest"
printf 'sa-jwt' > "$TMP/sa"
: > "$TMP/ca.crt"

ctl()   { curl -sf -H 'Content-Type: application/json' --data "$1" "$BASE/ctl/reset" >/dev/null 2>&1 || true; }
state() { curl -sf "$BASE/ctl/state"; }
run()   {  # $1 desired dir, $2 ticks → exit code of the last tick
  local rc=0
  BAO_ADDR="$BASE" BAO_CACERT="$TMP/ca.crt" BAO_K8S_AUTH_PATH=kubernetes BAO_ROLE=openbao-config-admin INTERVAL_SECONDS=0 \
    CONFIG_DIR="$1" SA_TOKEN_FILE="$TMP/sa" HEARTBEAT_FILE="$TMP/hb" PAYLOAD_FILE="$TMP/payload.json" MAX_TICKS="$2" \
    sh files/openbao-config-reconcile.sh > "$TMP/run.log" 2>&1 || rc=$?
  return "$rc"
}

FAIL=0
pass() { echo "  PASS  $1"; }
bad()  { echo "  FAIL  $1"; sed 's/^/        /' "$TMP/run.log" | tail -8; FAIL=1; }

OPS="$(grep -c . "$TMP/desired-up/manifest")"

# I1 + I2
ctl '{}'
if run "$TMP/desired-up" 1; then
  state > "$TMP/s1.json"
  if python3 - "$TMP/s1.json" "$TMP/desired-up/manifest" <<'PYEOF'
import json, sys
s = json.load(open(sys.argv[1])); man = [l.split() for l in open(sys.argv[2]) if l.strip()]
writes = {o[1] for o in man if o[0] == "write"}
mounts = {o[1][len("sys/auth/"):] + "/" for o in man if o[0] == "mount"}
smounts = [o[1] for o in man if o[0] == "secrets-mount"]
assert set(s["state"]) == writes, (sorted(writes - set(s["state"])), sorted(set(s["state"]) - writes))
assert mounts <= set(s["mounts"]), s["mounts"]
assert [l for l in s["log"] if l[0] == "mount"] == [["mount", "sys/auth/" + m[:-1]] for m in sorted(mounts)], s["log"]
assert smounts == ["sys/mounts/secret", "sys/mounts/db", "sys/mounts/mounted", "sys/mounts/ssh", "sys/mounts/transit"], smounts
assert "secret/" in s["smounts"], s["smounts"]
assert [l for l in s["log"] if l[0] == "smount"] == [["smount", m] for m in smounts], s["log"]
PYEOF
  then pass "I1 tick 1 applies all ${OPS} ops (auth mount and the five secrets mounts enabled once)"; else bad "I1 tick 1 did not apply the full desired state"; fi
else bad "I1 tick 1 did not converge"; fi
ctl '{}'
if run "$TMP/desired-up" 2; then
  state > "$TMP/s2.json"
  if python3 - "$TMP/s1.json" "$TMP/s2.json" <<'PYEOF'
import json, sys
s1, s2 = json.load(open(sys.argv[1])), json.load(open(sys.argv[2]))
assert s1["state"] == s2["state"], "state differs after a second tick"
assert s1["mounts"] == s2["mounts"]
assert sum(1 for l in s2["log"] if l[0] == "mount") == sum(1 for l in s1["log"] if l[0] == "mount"), "a mount was re-enabled"
assert s1["smounts"] == s2["smounts"]
assert sum(1 for l in s2["log"] if l[0] == "smount") == sum(1 for l in s1["log"] if l[0] == "smount") == 5, "a secrets mount was re-enabled"
assert sum(1 for l in s2["log"] if l[0] == "login") == 1, "token not reused across ticks"
assert sum(1 for l in s2["log"] if l[0] == "write") == 2 * sum(1 for l in s1["log"] if l[0] == "write")
PYEOF
  then pass "I2 tick 2 is idempotent (same state, no auth or secrets re-mount, one login)"; else bad "I2 second tick was not idempotent"; fi
else bad "I2 two ticks did not converge"; fi

# I12
ctl '{"lease": 119}'
if run "$TMP/desired-up" 1 && [ "$(state | python3 -c 'import json,sys; print(sum(1 for l in json.load(sys.stdin)["log"] if l[0] == "login"))')" = "$((OPS + 1))" ]; then
  pass "I12 a token with less than two minutes left: a new login before each op"
else bad "I12 an op was sent with a token that has less than two minutes left"; fi

# I13
ctl '{"ends_after": 5}'
if run "$TMP/desired-up" 1 && state > "$TMP/i13.json" && ! grep -q WARN "$TMP/run.log" && python3 - "$TMP/s1.json" "$TMP/i13.json" <<'PYEOF'
import json, sys
s1, s13 = json.load(open(sys.argv[1])), json.load(open(sys.argv[2]))
assert s13["state"] == s1["state"] and s13["mounts"] == s1["mounts"] and s13["smounts"] == s1["smounts"]
assert [l for l in s13["log"] if l[0] != "login"] == [l for l in s1["log"] if l[0] != "login"], "an op was lost or applied twice"
assert sum(1 for l in s13["log"] if l[0] == "login") == 2, s13["log"]
PYEOF
then pass "I13 a login that the store ends inside a tick: one new login, every op applied once"
else bad "I13 a login that the store ends inside a tick loses an op"; fi

# I14
ctl '{"deny": ["auth/kubernetes/role/external-secrets"]}'
if run "$TMP/desired-up" 1; then bad "I14 a refused op must leave the tick pending"
elif grep -qF 'WARN: write auth/kubernetes/role/external-secrets failed: HTTP 403: "1 error occurred: permission denied"' "$TMP/run.log" && state | python3 -c '
import json,sys
log=json.load(sys.stdin)["log"]
assert sum(1 for l in log if l[0] == "deny") == 1 and sum(1 for l in log if l[0] == "login") == 1, log
'; then pass "I14 an op refused for another reason is sent once and reported with its cause"
else bad "I14 an op refused for another reason was hidden or sent again"; fi

# I3
ctl '{}'
if run "$TMP/desired-down" 1; then bad "I3 an unreachable peer must leave the tick pending"
else
  state > "$TMP/s3.json"
  if python3 - "$TMP/s3.json" "$TMP/desired-down/manifest" <<'PYEOF'
import json, sys
s = json.load(open(sys.argv[1])); man = [l.split() for l in open(sys.argv[2]) if l.strip()]
probed = {o[1] for o in man if len(o) == 3}
plain = {o[1] for o in man if len(o) == 2 and o[0] == "write"}
assert len(probed) == 8, probed
assert not probed & set(s["state"]) and not any(l[0] == "mount" for l in s["log"]), "a probed op ran while the peer was down"
assert plain == set(s["state"]), sorted(plain - set(s["state"]))
PYEOF
  then pass "I3 unreachable peer: its 8 ops wait, every other op applied"; else bad "I3 unreachable peer handling"; fi
  if grep -q 'does not answer yet' "$TMP/run.log" && ! grep -q 'no public authority signed' "$TMP/run.log"; then pass "I3 the wait names an answer that does not come"
  else bad "I3 the wait of an unreachable peer is not named"; fi
fi

# I4
ctl '{"login_ok": false}'
if run "$TMP/desired-up" 1; then bad "I4 a refused login must leave the tick pending"
elif [ "$(state | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["state"]))')" = 0 ]; then pass "I4 login refused: zero writes"
else bad "I4 writes happened without a login"; fi

# I5
ctl '{"fail": ["sys/policies/acl/sso-bridge-write"]}'
if run "$TMP/desired-up" 1; then bad "I5 a failed policy write must leave the tick pending"
elif state | python3 -c '
import json,sys
s=json.load(sys.stdin)
assert not any(k.startswith("auth/") for k in s["state"]), sorted(s["state"])
assert "sys/policies/acl/external-secrets-read" in s["state"]
'; then pass "I5 failed policy write ends the tick before any role"
else bad "I5 a role was written after a failed policy write"; fi

# I9
cause() {  # $1 what, $2 the exact end of the line
  if grep -qF -- "$2" "$TMP/run.log"; then pass "I9 $1 names its cause"; else bad "I9 $1 does not say: $2"; fi
}
ctl '{"fail": ["auth/kubernetes/role/external-secrets", "sys/mounts/transit"]}'
if run "$TMP/desired-up" 1; then bad "I9 a failed write must leave the tick pending"; fi
cp "$TMP/run.log" "$TMP/i9.log"
cause "a failed write" 'WARN: write auth/kubernetes/role/external-secrets failed: HTTP 500: "boom"'
cause "a failed mount" 'WARN: enable secrets mount transit/ failed: HTTP 500: "boom"'
ctl '{"login_ok": false}'
if run "$TMP/desired-up" 1; then bad "I9 a refused login must leave the tick pending"; fi
cat "$TMP/run.log" >> "$TMP/i9.log"
cause "a refused login" '(auth-bootstrap has not bound it yet?): HTTP 400: "role not found"'
if BASE=http://127.0.0.1:1 run "$TMP/desired-up" 1; then bad "I9 a silent server must leave the tick pending"; fi
cat "$TMP/run.log" >> "$TMP/i9.log"
cause "a server that does not answer" '(auth-bootstrap has not bound it yet?): no answer, curl exit 7: '
if grep -qE 'sa-jwt|client_token|t1"' "$TMP/i9.log" "$TMP/payload.json.why"; then bad "I9 a token is in the log"; else pass "I9 no token in the log"; fi

# I10
ctl '{}'
if CALL_SECONDS=2 run "$TMP/desired-hang" 1; then bad "I10 a hanging peer must leave the tick pending"
else
  state > "$TMP/i10.json"
  asked="$(grep -oF '["hang",""]' "$TMP/i10.json" | wc -l || true)"
  waiting="$(grep -c 'does not answer yet' "$TMP/run.log" || true)"
  awk 'NF == 2 && $1 == "write" {print $2}' "$TMP/desired-hang/manifest" > "$TMP/i10.own"
  own=0; missing=""
  while read -r op; do
    own=$((own + 1))
    grep -qF "\"$op\":" "$TMP/i10.json" || missing="$missing $op"
  done < "$TMP/i10.own"
  if [ "$asked" = 1 ] && [ "$waiting" = 8 ] && [ "$own" -gt 0 ] && [ -z "$missing" ]; then pass "I10 a hanging peer is asked once; its 8 ops wait, the $own other writes are applied"
  else bad "I10 asked $asked times, $waiting ops wait, $own writes of this region, not applied:$missing"; fi
fi

# I11: the fake answers for the authority as OpenBao 2.7.2 does before and after the signing.
CA_ROLE="auth/kubernetes/role/cert-manager-pki"
awk '$1 == "write" {print $2}' "$TMP/desired-ca/manifest" | sort > "$TMP/i11.all"
grep -vxF "$CA_ROLE" "$TMP/i11.all" > "$TMP/i11.others"
written() { state | grep -oE '\["write","[^"]*"\]' | cut -d'"' -f4 | sort > "$TMP/i11.written" || true; }
ctl '{}'
if run "$TMP/desired-ca" 1; then bad "I11 an authority nobody signed must leave the tick pending"
else
  written
  waiting="$(grep -c 'does not answer yet' "$TMP/run.log" || true)"
  if [ "$waiting" = 1 ] && [ "$(grep -cxF "$CA_ROLE" "$TMP/i11.all")" = 1 ] && diff "$TMP/i11.others" "$TMP/i11.written"; then
    pass "I11 no signed authority: role cert-manager-pki alone waits, every other op applied"
  else bad "I11 no signed authority: $waiting ops wait"; fi
fi
ctl '{"authority": true}'
if run "$TMP/desired-ca" 1; then
  written
  if diff "$TMP/i11.all" "$TMP/i11.written"; then pass "I11 the first tick after the signing writes the role"; else bad "I11 the role after the signing"; fi
else bad "I11 a signed authority must let the tick converge"; fi

# I6 + I7: one extra policy op whose payload names the accessor twice.
cp -r "$TMP/desired-up" "$TMP/desired-acc"
echo "write sys/policies/acl/accessor-test" >> "$TMP/desired-acc/manifest"
printf '%s' '{"policy":"path \"secret/data/{{identity.entity.aliases.AUTH_ACCESSOR_KUBERNETES.metadata.service_account_namespace}}/*\" { capabilities = [\"read\"] } # AUTH_ACCESSOR_KUBERNETES"}' \
  > "$TMP/desired-acc/sys.policies.acl.accessor-test.json"
ctl '{}'
if run "$TMP/desired-acc" 1; then
  if state | python3 -c '
import json,os,re,sys
s=json.load(sys.stdin)["state"]; d=sys.argv[1]
t=s["sys/policies/acl/accessor-test"]
assert t.count("auth_kubernetes_f00d")==2 and "AUTH_ACCESSOR_KUBERNETES" not in t, t
for k, v in s.items():
    if k != "sys/policies/acl/accessor-test": assert v == re.sub(r"AUTH_ACCESSOR_OF\(([a-z0-9-]+)\)", lambda m: "auth_" + m.group(1).replace("-", "_") + "_f00d", open(os.path.join(d, k.replace("/", ".") + ".json")).read().replace("AUTH_ACCESSOR_KUBERNETES", "auth_kubernetes_f00d")), k
' "$TMP/desired-acc"; then pass "I6 the accessor is substituted in every payload that names it; a payload without it is posted unchanged"
  else bad "I6 accessor substitution"; fi
else bad "I6 a tick with an accessor payload did not converge"; fi
ctl '{"no_k8s": true}'
if run "$TMP/desired-acc" 1; then bad "I7 a payload that needs a missing accessor must leave the tick non-zero"
elif grep -q -F 'WARN: no accessor for kubernetes' "$TMP/run.log" \
  && state | python3 -c 'import json,sys; assert "sys/policies/acl/accessor-test" not in json.load(sys.stdin)["state"]'; then
  pass "I7 no accessor: the tick ends non-zero with the warning and the payload is not posted"
else bad "I7 missing accessor handling"; fi

# I8: two authorities, "listener" (BAO_CACERT) and "public" (the system roots,
# CURL_CA_BUNDLE), and one TLS server under a certificate of each. curl reaches
# both by name through connect-to of its own configuration file.
command -v openssl >/dev/null || { echo "FAIL: openssl required"; exit 1; }
PUBLIC=bao-b.t1.sov.test; CLUSTER=openbao-b.openbao.svc.cluster.local
TLS_PIDS=""; : > "$TMP/.curlrc"
for ca in listener public; do
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=$ca" -keyout "$TMP/$ca-ca.key" -out "$TMP/$ca-ca.crt" 2>/dev/null
  openssl req -newkey rsa:2048 -nodes -subj "/CN=$ca-leaf" -keyout "$TMP/$ca.key" -out "$TMP/$ca.csr" 2>/dev/null
  printf 'subjectAltName=DNS:%s,DNS:rogue.t1.sov.test,DNS:%s,DNS:rogue.openbao.svc.cluster.local\n' "$PUBLIC" "$CLUSTER" > "$TMP/$ca.ext"
  openssl x509 -req -in "$TMP/$ca.csr" -CA "$TMP/$ca-ca.crt" -CAkey "$TMP/$ca-ca.key" -CAcreateserial -days 1 -extfile "$TMP/$ca.ext" -out "$TMP/$ca.crt" 2>/dev/null
  for port in $(seq 20443 20483); do
    openssl s_server -quiet -www -accept "127.0.0.1:$port" -cert "$TMP/$ca.crt" -key "$TMP/$ca.key" > /dev/null 2>&1 &
    pid=$!; sleep 0.3
    if kill -0 "$pid" 2>/dev/null; then TLS_PIDS="$TLS_PIDS $pid"; printf -v "PORT_$ca" %s "$port"; break; fi
  done
done
{ echo "connect-to = \"$PUBLIC:443:127.0.0.1:$PORT_public\""; echo "connect-to = \"rogue.t1.sov.test:443:127.0.0.1:$PORT_listener\""
  echo "connect-to = \"$CLUSTER:8202:127.0.0.1:$PORT_listener\""; echo "connect-to = \"rogue.openbao.svc.cluster.local:8202:127.0.0.1:$PORT_public\""; } > "$TMP/.curlrc"
mkdir -p "$TMP/desired-tls"
{ echo "write sys/policies/acl/public https://$PUBLIC/v1/identity/oidc/.well-known/keys"
  echo "write sys/policies/acl/cluster https://$CLUSTER:8202/v1/identity/oidc/.well-known/openid-configuration"
  echo "write sys/policies/acl/rogue-public https://rogue.t1.sov.test/keys"
  echo "write sys/policies/acl/rogue-cluster https://rogue.openbao.svc.cluster.local:8202/keys"; } > "$TMP/desired-tls/manifest"
for p in public cluster rogue-public rogue-cluster; do echo '{"policy":""}' > "$TMP/desired-tls/sys.policies.acl.$p.json"; done
cp "$TMP/listener-ca.crt" "$TMP/ca.crt"
ctl '{}'
if HOME="$TMP" CURL_CA_BUNDLE="$TMP/public-ca.crt" run "$TMP/desired-tls" 1; then bad "I8 a server the wrong authority signed must leave the tick pending"
elif [ "$(grep -c 'does not answer yet' "$TMP/run.log")" = 1 ] && [ "$(grep -c 'rogue.t1.sov.test.* no public authority signed' "$TMP/run.log")" = 1 ] && got="$(state | grep -oE 'sys/policies/acl/[a-z-]+":' | sort -u | tr '\n' ' ')" \
  && [ "$got" = 'sys/policies/acl/cluster": sys/policies/acl/public": ' ]; then
  pass "I8 a public name is checked against the system roots, an in-cluster name against the listener CA, and neither against the other, and a certificate of no public authority is named as the cause"
else bad "I8 applied: $(state | grep -oE 'sys/policies/acl/[a-z-]+' | sort -u | tr '\n' ' ')"; fi

if [ "$FAIL" -ne 0 ]; then echo "FAIL: bp-openbao config reconciler"; exit 1; fi
echo "PASS: bp-openbao openbao-config reconciler is idempotent"
