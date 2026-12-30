"""helm test: each model that the installation brings with a key of its own answers through an agent.

It starts an Agenity of its own from the image of the workspace, with the same entries and keys, and
one agent after the other, one for each model. The workspace itself is not touched. It prints the first answer of each, never a
key."""
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

AGENITY = os.environ.get("TRY_AGENITY", "/usr/local/bin/agenity")
MODELS = os.environ["TRY_MODELS"].split()  # <source>/<model> ...
SECONDS = int(os.environ.get("TRY_SECONDS", "100"))
API = "http://127.0.0.1:18080"
home = os.path.join(os.environ.get("TMPDIR", "/tmp"), "try")
for part in ("home", "state", "work"):
    os.makedirs(os.path.join(home, part), exist_ok=True)

env = dict(os.environ, HOME=os.path.join(home, "home"), CHEPHERD_AUTH_MODE="none",
           KUBERNETES_SERVICE_HOST="", KUBERNETES_SERVICE_PORT="", KUBERNETES_PORT="")
log = open(os.path.join(home, "log"), "w+")
daemon = subprocess.Popen(
    [AGENITY, "run", "--headless", "--listen", "127.0.0.1:18080", "--mcp-listen", "127.0.0.1:19090",
     "--state-dir", os.path.join(home, "state"), "--cwd", os.path.join(home, "work"), "--itself=false"],
    env=env, stdout=log, stderr=subprocess.STDOUT)
began = time.time()


def ask(path, body=None, method=None):
    request = urllib.request.Request(API + path, data=None if body is None else json.dumps(body).encode(), method=method,
                                     headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(request, timeout=30) as answer:
            return json.loads(answer.read() or b"null")
    except urllib.error.HTTPError as no:
        return {"error": no.read().decode(errors="replace")[:300]}


def end(code):
    daemon.terminate()
    if code:
        log.flush()
        log.seek(0)
        print("---- the last lines of Agenity")
        print("\n".join(line[:240] for line in log.read().splitlines()[-25:]))
    sys.exit(code)


while True:
    try:
        urllib.request.urlopen(API + "/healthz", timeout=2)
        break
    except OSError:
        if daemon.poll() is not None or time.time() > began + 60:
            print("Agenity does not start")
            end(1)
        time.sleep(0.5)

bad = 0
for number, model in enumerate(MODELS, 1):
    name, start, said = f"try-{number}", time.time(), None
    begun = ask("/api/v1/sessions", {
        "name": name, "agent": "opencode", "team": name,
        "goal": "This is only a check of the connection. Send the person one short message that begins with the word READY, and end. Plan nothing, start nobody, write no file.",
        "stat_sheet": {"model_tier": model, "token_budget_usd": 0.3}})
    why = begun.get("error") or f"no answer in {SECONDS} s"
    while not begun.get("error") and not said and time.time() < start + SECONDS:
        time.sleep(1)
        got = ask(f"/api/v1/chats/{name}/messages")
        lines = got if isinstance(got, list) else got.get("messages") or []
        said = next((m["body"] for m in lines if not m.get("by_person") and m.get("body")), None)
        if said and said.startswith("[shift]"):  # a word of Agenity itself, such as that the key is refused
            why = said
            break
    good = said and not said.startswith("[shift]")
    print(f"OK   {model} after {time.time() - start:.0f} s: {' '.join(said.split())[:160]}" if good else f"NO   {model}: {why}", flush=True)
    bad += not good
    ask(f"/api/v1/sessions/{name}", method="DELETE")
end(1 if bad else 0)
