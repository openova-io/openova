#!/usr/bin/env python3
"""gate-outside-dial.py - what the API port of a Sovereign answers from outside.

  python3 scripts/gate-outside-dial.py addresses <region a's objects> <region b's objects>
  python3 scripts/gate-outside-dial.py dial <address>,<address>,...
  python3 scripts/gate-outside-dial.py dial-peer <address>,<address>,...
  python3 scripts/gate-outside-dial.py --self-test
The workflow .github/workflows/foundation-gate.yaml runs it for gate checks NET-G02 and NET-G01.

addresses  asks the suite's program, `sovereign-acceptance outside-addresses <files>`, so that the
           dial and the suite's own checks judge the same address. The program is the one of the
           commit under test: a release older than this subcommand answers with its usage line and
           exit 2. Then, and only then, the addresses are found the way that release's gate found
           them: the ExternalIP of each control-plane node, of the first object of each file (the
           nodes). It prints list=<address>,<address>,... and way=<which of the two found them>.
           An error of a program that knows the subcommand is passed on, never covered by the
           older way.
dial       runs on a runner hosted by GitHub, whose address is in no list of the firewall. It
           opens a TCP connection to port 6443 of each address and prints
           <address>=<outcome>,<address>=<outcome> on one line: the value of the suite's flag
           --api-port-outside. An outcome is open (accepted), refused, timeout (no answer in 5
           seconds) or error (anything else). An address is dialled up to three times; it is
           timeout only when all three timed out. The tool does not judge: check NET-G02 does.
dial-peer  the same, on the same runner, for ports 2379 (the embedded etcd) and 12379 (the mesh
           endpoint) of each address. It prints <address>:<port>=<outcome>,... on one line, an
           IPv6 address in brackets: the value of the suite's flag --peer-ports-outside, which
           check NET-G01 judges. A dial from the machine that runs the suite is no outside dial:
           the firewall lists that machine (gate run 44455908137 saw refused from the parent).
Exit 0: the line was printed. 2: an input cannot be read or the usage is wrong.
"""
import ipaddress, json, os, socket, subprocess, sys, tempfile

PORT, TIMEOUT, ATTEMPTS = 6443, 5.0, 3
PEER_PORTS = (2379, 12379)
PROGRAM, SUBCOMMAND, ROLE_LABEL = "sovereign-acceptance", "outside-addresses", "catalyst.openova.io/role"
WAY_PROGRAM = "the program of the commit under test (sovereign-acceptance outside-addresses)"
WAY_OLDER = ("the ExternalIP of the control-plane nodes, as before: the program of the commit under test is older "
             "than its subcommand outside-addresses")


class Bad(Exception):
    """An input cannot be read: exit 2."""


def ip(text):
    try:
        return str(ipaddress.ip_address(text.strip()))
    except ValueError:
        raise Bad("%r is not an IP address" % text)


def connect(address, port=None):
    """One TCP connection to port (PORT when None) of address. Returns None, or the error."""
    try:
        socket.create_connection((address, PORT if port is None else port), timeout=TIMEOUT).close()
    except OSError as e:
        return e
    return None


def outcome(error):
    if error is None:
        return "open"
    if isinstance(error, (socket.timeout, TimeoutError)):
        return "timeout"
    if isinstance(error, ConnectionRefusedError):
        return "refused"
    return "error"


def hostport(address, port):
    return "[%s]:%d" % (address, port) if ":" in address else "%s:%d" % (address, port)


def dial(text, connect=connect, ports=None):
    """text: addresses joined by commas. Returns the line for --api-port-outside, or, with ports,
    the line for --peer-ports-outside."""
    targets = [ip(a) for a in text.split(",") if a.strip()]
    if not targets or len(set(targets)) != len(targets):
        raise Bad("give every address once, joined by commas; got %r" % text)
    out = []
    for address in targets:
        for port in ports or (None,):
            got = "timeout"
            for _ in range(ATTEMPTS):
                got = outcome(connect(address) if port is None else connect(address, port))
                if got != "timeout":
                    break
            out.append("%s=%s" % (address if port is None else hostport(address, port), got))
    return ",".join(out)


def node_addresses(lists):
    """The older way. lists: (name, node list) of each region. Returns the ExternalIPs of the control planes."""
    out = set()
    for name, nodes in lists:
        found = set()
        for node in nodes.get("items") or []:
            if ((node.get("metadata") or {}).get("labels") or {}).get(ROLE_LABEL) != "control-plane":
                continue
            for a in (node.get("status") or {}).get("addresses") or []:
                if a.get("type") == "ExternalIP" and a.get("address"):
                    found.add(ip(a["address"]))
        if not found:
            raise Bad("%s: no control-plane node has an ExternalIP address" % name)
        out |= found
    return sorted(out)


def first_object(path):
    """The nodes: the first of the JSON objects written one after another into the file."""
    try:
        with open(path) as f:
            got = json.JSONDecoder().raw_decode(f.read().lstrip())[0]
    except (OSError, ValueError) as e:
        raise Bad("%s: %s" % (path, e))
    if not isinstance(got, dict):
        raise Bad("%s: the first document is no object" % path)
    return got


def unknown_subcommand(code, err):
    """Whether the program refused the subcommand itself: exit 2 and its usage line, which does not name it."""
    usage = [line for line in err.splitlines() if line.startswith("usage: %s " % PROGRAM)]
    return code == 2 and bool(usage) and not any(SUBCOMMAND in line for line in usage)


def addresses(paths, program=PROGRAM):
    """Returns (the addresses joined by commas, the way they were found)."""
    try:
        got = subprocess.run([program, SUBCOMMAND] + paths, stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True)
    except OSError as e:
        raise Bad("%s could not be started: %s" % (program, e))
    if got.returncode == 0:
        return got.stdout.strip(), WAY_PROGRAM
    if unknown_subcommand(got.returncode, got.stderr):
        return ",".join(node_addresses([(os.path.basename(p), first_object(p)) for p in paths])), WAY_OLDER
    sys.stderr.write(got.stderr)
    raise Bad("%s %s ended with exit code %d" % (PROGRAM, SUBCOMMAND, got.returncode))


def self_test():
    results = []

    def check(name, good, detail=""):
        results.append((name, bool(good), detail))

    def bad(fn, *args):
        try:
            return fn(*args)
        except Bad as e:
            return "Bad: %s" % e

    for error, want in ((None, "open"), (socket.timeout("timed out"), "timeout"), (TimeoutError(110, "Connection timed out"), "timeout"),
                        (ConnectionRefusedError(111, "Connection refused"), "refused"), (OSError(101, "Network is unreachable"), "error"),
                        (ConnectionResetError(104, "Connection reset by peer"), "error")):
        check("outcome: %r is %s" % (error, want), outcome(error) == want, outcome(error))
    calls = []

    def fake(answers):
        def f(address):
            calls.append(address)
            left = answers[address]
            return left.pop(0) if len(left) > 1 else left[0]
        return f
    t, r = socket.timeout("timed out"), ConnectionRefusedError(111, "Connection refused")
    got = bad(dial, " 203.0.113.9,203.0.113.2 ,2001:DB8::1,192.0.2.7", fake({"203.0.113.9": [t], "203.0.113.2": [t, None], "2001:db8::1": [r], "192.0.2.7": [t, t, OSError(113, "No route to host")]}))
    check("dial: the line, in the order given", got == "203.0.113.9=timeout,203.0.113.2=open,2001:db8::1=refused,192.0.2.7=error", got)
    check("dial: three attempts on a time-out, and no more after an answer", calls == ["203.0.113.9"] * 3 + ["203.0.113.2"] * 2 + ["2001:db8::1"] + ["192.0.2.7"] * 3, calls)
    for text in ("", " , ", "203.0.113.9,203.0.113.9", "203.0.113.9,cp.example.org", "203.0.113.9:6443", "203.0.113.9 203.0.113.2"):
        got = bad(dial, text, fake({}))
        check("dial: %r is refused" % text, str(got).startswith("Bad: "), got)
        got = bad(dial, text, fake({}), PEER_PORTS)
        check("dial-peer: %r is refused" % text, str(got).startswith("Bad: "), got)
    peer_calls = []

    def fake_peer(answers):
        def f(address, port=None):
            peer_calls.append(hostport(address, port))
            left = answers[hostport(address, port)]
            return left.pop(0) if len(left) > 1 else left[0]
        return f
    got = bad(dial, " 203.0.113.9,2001:DB8::1 ", fake_peer({"203.0.113.9:2379": [t], "203.0.113.9:12379": [t, r],
                                                          "[2001:db8::1]:2379": [None], "[2001:db8::1]:12379": [OSError(113, "No route to host")]}), PEER_PORTS)
    check("dial-peer: the line, ports 2379 and 12379 of each address in the order given",
          got == "203.0.113.9:2379=timeout,203.0.113.9:12379=refused,[2001:db8::1]:2379=open,[2001:db8::1]:12379=error", got)
    check("dial-peer: three attempts on a time-out, and no more after an answer",
          peer_calls == ["203.0.113.9:2379"] * 3 + ["203.0.113.9:12379"] * 2 + ["[2001:db8::1]:2379", "[2001:db8::1]:12379"], peer_calls)
    check("dial-peer: never port 6443", not any(c.endswith(":6443") for c in peer_calls), peer_calls)
    # The addresses: the older way by itself, then the choice between the two with stand-in programs.
    def node(role, *pairs):
        return {"metadata": {"labels": {ROLE_LABEL: role}}, "status": {"addresses": [{"type": k, "address": v} for k, v in pairs]}}
    a = {"items": [node("control-plane", ("InternalIP", "10.0.0.5"), ("ExternalIP", "203.0.113.9")), node("worker", ("ExternalIP", "203.0.113.77"))]}
    b = {"items": [node("control-plane", ("ExternalIP", "203.0.113.2"))]}
    inside = {"items": [node("control-plane", ("InternalIP", "10.1.0.5")), node("worker", ("ExternalIP", "203.0.113.78"))]}
    got = bad(node_addresses, [("a", a), ("b", b)])
    check("addresses, older way: the ExternalIP of the control planes only, sorted", got == ["203.0.113.2", "203.0.113.9"], got)
    got = bad(node_addresses, [("a", a), ("b", inside)])
    check("addresses, older way: a region without one is refused by name", got == "Bad: b: no control-plane node has an ExternalIP address", got)
    got = bad(node_addresses, [("a", {"items": [node("control-plane", ("ExternalIP", "cp.example.org"))]})])
    check("addresses, older way: a name is refused", str(got).startswith("Bad: "), got)
    with tempfile.TemporaryDirectory() as tmp:
        def program(name, text):
            path = os.path.join(tmp, name)
            with open(path, "w") as f:
                f.write("#!/bin/sh\n" + text)
            os.chmod(path, 0o700)
            return path

        def objects(name, nodes):
            path = os.path.join(tmp, name + ".json")
            with open(path, "w") as f:  # as the gate writes it: the nodes, then the ConfigMaps
                f.write(json.dumps(nodes, indent=1) + "\n" + json.dumps({"kind": "ConfigMap", "data": {}}) + "\n")
            return path
        fa, fb, finside = objects("a", a), objects("b", b), objects("inside", inside)
        old = program("old", "echo 'usage: sovereign-acceptance run|discover|mint-session|waf-proof [flags]  (see README.md)' >&2\nexit 2\n")
        got = bad(addresses, [fa, fb], old)
        check("addresses: a program without the subcommand: the older way, and it is named", got == ("203.0.113.2,203.0.113.9", WAY_OLDER), got)
        got = bad(addresses, [fa, finside], old)
        check("addresses: a program without the subcommand and a node without an address stays an error", got == "Bad: inside.json: no control-plane node has an ExternalIP address", got)
        new = program("new", "[ \"$1\" = outside-addresses ] && [ \"$#\" = 3 ] || exit 9\necho 203.0.113.9,192.0.2.44\n")
        got = bad(addresses, [fa, fb], new)
        check("addresses: the program's own list and order, and the way is named", got == ("203.0.113.9,192.0.2.44", WAY_PROGRAM), got)
        saved_err, usage_now = sys.stderr, "usage: sovereign-acceptance run|discover|mint-session|waf-proof|outside-addresses [flags]  (see README.md)"
        try:
            sys.stderr = open(os.devnull, "w")
            for name, text in (("an error of its own", "echo 'outside-addresses: no control-plane node of region b' >&2\nexit 2\n"),
                               ("its usage line, which names the subcommand", "echo '%s' >&2\nexit 2\n" % usage_now),
                               ("another exit code beside an old usage line", "echo 'usage: sovereign-acceptance run' >&2\nexit 1\n")):
                got = bad(addresses, [fa, fb], program("failing", text))
                check("addresses: %s is passed on, the older way is not taken" % name, str(got).startswith("Bad: sovereign-acceptance outside-addresses ended with exit code "), got)
        finally:
            sys.stderr.close()
            sys.stderr = saved_err
        got = bad(addresses, [fa, fb], os.path.join(tmp, "absent"))
        check("addresses: a program that is not there is an error", "could not be started" in str(got), got)
    # The real connection, on this machine only: a listening port and a closed one.
    global PORT
    saved, listener = PORT, socket.socket()
    try:
        listener.bind(("127.0.0.1", 0))
        listener.listen(16)  # every dial below stays in the backlog: nothing accepts
        PORT = listener.getsockname()[1]
        check("connect: a listening port is open", dial("127.0.0.1") == "127.0.0.1=open", dial("127.0.0.1"))
        want = "127.0.0.1:%d=open" % PORT
        check("connect: a listening peer port is open", dial("127.0.0.1", ports=(PORT,)) == want, dial("127.0.0.1", ports=(PORT,)))
        listener.close()
        check("connect: a closed port is refused", dial("127.0.0.1") == "127.0.0.1=refused", dial("127.0.0.1"))
        want = "127.0.0.1:%d=refused" % PORT
        check("connect: a closed peer port is refused", dial("127.0.0.1", ports=(PORT,)) == want, dial("127.0.0.1", ports=(PORT,)))
    finally:
        listener.close()
        PORT = saved
    wrong = [(n, d) for n, good, d in results if not good]
    for name, detail in wrong:
        print("self-test: WRONG: %s %r" % (name, detail))
    print("self-test: FAILED, %d of %d cases wrong" % (len(wrong), len(results)) if wrong else "self-test: %d cases passed" % len(results))
    return 1 if wrong else 0


def main(argv):
    try:
        if argv == ["--self-test"]:
            return self_test()
        if len(argv) == 3 and argv[0] == "addresses":
            print("list=%s\nway=%s" % addresses(argv[1:]))
            return 0
        if len(argv) == 2 and argv[0] == "dial":
            print(dial(argv[1]))
            return 0
        if len(argv) == 2 and argv[0] == "dial-peer":
            print(dial(argv[1], ports=PEER_PORTS))
            return 0
    except Bad as e:
        print("gate-outside-dial: %s" % e, file=sys.stderr)
        return 2
    print("usage: python3 scripts/gate-outside-dial.py addresses <file> <file> | dial <address>,<address>,... | dial-peer <address>,<address>,... | --self-test", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
