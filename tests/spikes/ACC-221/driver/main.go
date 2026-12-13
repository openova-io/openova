// Command driver runs the ACC-221 lab steps against a throwaway Samba AD domain controller,
// an OpenBao dev server, guacd and an RDP server that requires network-level
// authentication, all on one loopback-only network namespace.
//
// It never prints a password or a token: a password is described by its length and
// character classes, an accessor by its first six characters.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"
)

const (
	addr     = "http://127.0.0.1:8200"
	samPath  = "/dev/shm/acc221-sam"
	labSet   = "acc.lab.rdp1"
	otherSet = "acc.other.rdp1"
	probeSet = "acc.lab.probe"
	labUser  = "acc-rdp-1"
)

var fails int

func check(name string, ok bool, detail string) {
	v := "PASS"
	if !ok {
		v = "FAIL"
		fails++
	}
	fmt.Printf("%s %s: %s\n", v, name, detail)
}

func note(format string, a ...any) { fmt.Printf("    "+format+"\n", a...) }

func ctl(name string) string {
	b, err := os.ReadFile("/ctl/" + name)
	if err != nil {
		fmt.Println("cannot read /ctl/" + name)
		os.Exit(2)
	}
	return strings.TrimSpace(string(b))
}

func shape(pw string) string {
	var u, l, d, s bool
	for _, r := range pw {
		switch {
		case unicode.IsUpper(r):
			u = true
		case unicode.IsLower(r):
			l = true
		case unicode.IsDigit(r):
			d = true
		default:
			s = true
		}
	}
	return fmt.Sprintf("length %d, upper=%t lower=%t digit=%t symbol=%t", len(pw), u, l, d, s)
}

func short(acc string) string {
	if len(acc) > 6 {
		return acc[:6] + "..."
	}
	return acc
}

func ok2(r reply) bool { return r.code == 200 || r.code == 204 }

func leasePath(r reply) string {
	id := str(r.top, "lease_id")
	if i := strings.LastIndex(id, "/"); i > 0 {
		return id[:i] + "/<id>"
	}
	return id
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: driver selftest|setup|session <nla|wrongpw|tls|control>|expiry|second|matrix")
		os.Exit(2)
	}
	root := &bao{addr: addr, token: ctl("root-token")}
	switch os.Args[1] {
	case "selftest":
		selftest()
	case "setup":
		setup(root)
	case "session":
		if len(os.Args) < 3 {
			os.Exit(2)
		}
		session(root, os.Args[2])
	case "expiry":
		expiry(root)
	case "second":
		second(root)
	case "matrix":
		matrix(root)
	case "catalog":
		r := root.do("GET", "sys/plugins/catalog", nil)
		fmt.Printf("secret engines in the plugin catalog: %s %v\n", r.brief(), r.data["secret"])
	default:
		os.Exit(2)
	}
	fmt.Printf("RESULT %s: %d failed\n", strings.Join(os.Args[1:], " "), fails)
	if fails > 0 {
		os.Exit(1)
	}
}

func selftest() {
	e := md4Sum(nil)
	a := md4Sum([]byte("abc"))
	check("md4 of the empty string", hex.EncodeToString(e[:]) == "31d6cfe0d16ae931b73c59d7e0c089c0", hex.EncodeToString(e[:]))
	check("md4 of abc", hex.EncodeToString(a[:]) == "a448017aaf21d8525fc10ae87aa6729d", hex.EncodeToString(a[:]))
	check("NT hash of 'password'", ntHash("password") == "8846f7eaee8fb117ad06bdd830b7586c", ntHash("password"))
	admin := ctl("dc-admin")
	c, _ := ldapBind("Administrator@lab.test", admin)
	check("LDAPS bind as the domain administrator", c == 0, fmt.Sprintf("result code %d", c))
	c, d := ldapBind("Administrator@lab.test", admin+"-wrong")
	check("LDAPS bind with a wrong password is refused", c == 49, fmt.Sprintf("result code %d (%s)", c, d))
	g, err := guacRDP(nil, 0, true)
	check("guacd answers select rdp", err == nil && len(g.args) > 10, fmt.Sprintf("%d parameters, first %q, err %v", len(g.args), first(g.args), err))
	have := map[string]bool{}
	for _, x := range g.args {
		have[x] = true
	}
	var miss []string
	for _, w := range []string{"hostname", "port", "security", "ignore-cert", "username", "password", "domain",
		"disable-copy", "disable-paste", "enable-drive", "drive-path", "enable-printing", "disable-audio"} {
		if !have[w] {
			miss = append(miss, w)
		}
	}
	check("guacd rdp accepts the parameters the plan needs", len(miss) == 0, fmt.Sprintf("missing %v", miss))
}

func first(a []string) string {
	if len(a) == 0 {
		return ""
	}
	return a[0]
}

const sessionPolicy = `path "ldap/library/acc.lab.*" {
  capabilities = ["update"]
  allowed_parameters = { "ttl" = [] }
}`

const binderPolicy = `path "auth/token/revoke-accessor" { capabilities = ["update"] }
path "auth/token/lookup-accessor" { capabilities = ["update"] }`

// The external LDAP secrets plugin (openbao/openbao-plugins release secrets-ldap-v0.1.1,
// linux amd64 binary), registered in the catalog by its digest.
const (
	pluginBin = "openbao-plugin-secrets-ldap_linux_amd64_v1"
	pluginSHA = "4b24d4deec624d76bd8f950dfaf6f59822de14cfb9bd344e2e7c4c492cc77789"
)

func setup(root *bao) {
	cat := root.do("GET", "sys/plugins/catalog", nil)
	// The dev server lists the binaries of -dev-plugin-dir under their file names too; the
	// question is whether a catalog entry named ldap exists before the registration.
	builtin := fmt.Sprint(cat.data["secret"])
	named := false
	if l, ok := cat.data["secret"].([]any); ok {
		for _, x := range l {
			named = named || x == "ldap"
		}
	}
	check("the secret catalog of this OpenBao has no entry named ldap", !named, "secret catalog "+builtin)
	r := root.do("POST", "sys/mounts/ldap-builtin", map[string]any{"type": "ldap"})
	check("mounting type ldap without a registered plugin is refused", r.code == 400, r.brief())
	r = root.do("PUT", "sys/plugins/catalog/secret/ldap", map[string]any{"sha256": pluginSHA, "command": pluginBin})
	check("register the external LDAP secrets plugin as secret/ldap by digest", ok2(r), r.brief())
	r = root.do("POST", "sys/mounts/ldap", map[string]any{"type": "ldap"})
	check("enable the ldap secrets engine at ldap/", ok2(r), r.brief())
	m := root.do("GET", "sys/mounts/ldap", nil)
	note("mount type=%s running_plugin_version=%s", str(m.data, "type"), str(m.data, "running_plugin_version"))
	cfg := map[string]any{
		"binddn":       "CN=Administrator,CN=Users,DC=lab,DC=test",
		"bindpass":     ctl("dc-admin"),
		"url":          "ldaps://127.0.0.1:636",
		"insecure_tls": true,
		"schema":       "ad",
		"userdn":       "CN=Users,DC=lab,DC=test",
		"userattr":     "sAMAccountName",
	}
	r = root.do("POST", "ldap/config", cfg)
	check("ldap/config with schema ad over LDAPS", ok2(r), r.brief())
	rc := root.do("GET", "ldap/config", nil)
	_, leak := rc.data["bindpass"]
	check("ldap/config reads back schema ad", str(rc.data, "schema") == "ad",
		fmt.Sprintf("schema=%s url=%s userattr=%s userdn=%s bindpass returned=%t",
			str(rc.data, "schema"), str(rc.data, "url"), str(rc.data, "userattr"), str(rc.data, "userdn"), leak))
	for _, s := range [][2]string{{labSet, "acc-rdp-1"}, {otherSet, "acc-rdp-2"}, {probeSet, "acc-rdp-3"}} {
		r = root.do("POST", "ldap/library/"+s[0], map[string]any{
			"service_account_names": []string{s[1]}, "ttl": "10m", "max_ttl": "55m",
		})
		check("library set "+s[0]+" with "+s[1], ok2(r), r.brief())
	}
	ls := root.do("GET", "ldap/library/"+labSet, nil)
	note("library set %s: service_account_names=%v ttl=%v max_ttl=%v disable_check_in_enforcement=%v",
		labSet, ls.data["service_account_names"], ls.data["ttl"], ls.data["max_ttl"], ls.data["disable_check_in_enforcement"])
	pub, err := newJWTKey()
	check("lab signing key for the jwt auth method", err == nil, fmt.Sprint(err))
	r = root.do("POST", "sys/auth/jwt", map[string]any{"type": "jwt"})
	check("enable the jwt auth method", ok2(r), r.brief())
	r = root.do("POST", "auth/jwt/config", map[string]any{"jwt_validation_pubkeys": []string{pub}, "bound_issuer": jwtIssuer})
	check("jwt auth config", ok2(r), r.brief())
	r = root.do("POST", "auth/jwt/role/acc-session-lab", map[string]any{
		"role_type": "jwt", "bound_audiences": []string{"openbao"}, "user_claim": "sub",
		"bound_subject": jwtSubject, "token_policies": []string{"acc-session-lab"},
		"token_ttl": "10m", "token_max_ttl": "55m",
	})
	check("jwt role acc-session-lab", ok2(r), r.brief())
	r = root.do("PUT", "sys/policies/acl/acc-session-lab", map[string]any{"policy": sessionPolicy})
	check("policy acc-session-lab", ok2(r), r.brief())
	r = root.do("PUT", "sys/policies/acl/acc-binder-lab", map[string]any{"policy": binderPolicy})
	check("policy acc-binder-lab", ok2(r), r.brief())
}

// login performs the session login; the returned client carries the session token.
func login(root *bao) (*bao, string) {
	j, err := signJWT()
	if err != nil {
		check("sign the service-account JWT", false, err.Error())
		return root.with(""), ""
	}
	r := root.with("").do("POST", "auth/jwt/login", map[string]any{"role": "acc-session-lab", "jwt": j})
	tok, acc := str(r.auth, "client_token"), str(r.auth, "accessor")
	check("session login (jwt role acc-session-lab)", r.code == 200 && tok != "",
		fmt.Sprintf("%s, accessor %s, policies %v, ttl %ss", r.brief(), short(acc), r.auth["token_policies"], str(r.auth, "lease_duration")))
	return root.with(tok), acc
}

func status(root *bao, set, acct string) (bool, []string) {
	r := root.do("GET", "ldap/library/"+set+"/status", nil)
	m, _ := r.data[acct].(map[string]any)
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	a, _ := m["available"].(bool)
	return a, keys
}

func waitAvailable(root *bao, set, acct string, limit time.Duration) (bool, time.Duration) {
	t0 := time.Now()
	for time.Since(t0) < limit {
		if a, _ := status(root, set, acct); a {
			return true, time.Since(t0)
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false, time.Since(t0)
}

func writeSAM(user, pw string) error {
	line := fmt.Sprintf("%s:LAB::%s:::\n", user, ntHash(pw))
	return os.WriteFile(samPath, []byte(line), 0o600)
}

func randWord() string {
	b := make([]byte, 9)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func session(root *bao, mode string) {
	fmt.Printf("== session mode %s\n", mode)
	sess, loginAcc := login(root)
	// The shape of the mount objects: one PUT on the check-out path with the args as the
	// body, two objects reading the keys service_account_name and password from it.
	r := sess.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "10m"})
	user, pw := str(r.data, "service_account_name"), str(r.data, "password")
	check("check-out through the mount-object shape (PUT, body {ttl})", r.code == 200 && user != "" && pw != "",
		fmt.Sprintf("%s, service_account_name=%s, password %s, lease %s ttl %ss renewable=%s",
			r.brief(), user, shape(pw), leasePath(r), str(r.top, "lease_duration"), str(r.top, "renewable")))
	if user == "" || pw == "" {
		return
	}
	var keys []string
	for k := range r.data {
		keys = append(keys, k)
	}
	note("check-out data keys: %v", keys)
	lk := sess.do("GET", "auth/token/lookup-self", nil)
	check("lookup-self accessor equals the login accessor (the db-accessor object)", str(lk.data, "accessor") == loginAcc,
		fmt.Sprintf("%s, accessor %s", lk.brief(), short(str(lk.data, "accessor"))))
	av, skeys := status(root, labSet, user)
	check("library status shows the account checked out", !av, fmt.Sprintf("available=%t, status fields %v", av, skeys))
	st := root.do("GET", "ldap/library/"+labSet+"/status", nil)
	if m, ok := st.data[user].(map[string]any); ok {
		if t := str(m, "borrower_client_token"); t != "" {
			note("status borrower_client_token equals the raw session token: %t", t == sess.token)
		}
	}
	c, _ := ldapBind(user+"@lab.test", pw)
	check("checked-out password binds to the directory", c == 0, fmt.Sprintf("result code %d", c))

	if err := writeSAM(user, pw); err != nil {
		check("RDP server account file", false, err.Error())
	}
	params := map[string]string{
		"hostname": "127.0.0.1", "port": "3389", "security": "nla", "ignore-cert": "true",
		"username": user, "password": pw, "domain": "LAB",
		"disable-copy": "true", "disable-paste": "true", "disable-audio": "true",
	}
	switch mode {
	case "wrongpw":
		params["password"] = "Wrong-" + randWord()
	case "tls":
		params["security"] = "tls"
	case "control":
		params["disable-copy"], params["disable-paste"] = "", ""
		params["enable-drive"], params["drive-path"], params["create-drive-path"] = "true", "/tmp/acc221-drive", "true"
	}
	g, err := guacRDP(params, 10*time.Second, false)
	_ = os.WriteFile(samPath, nil, 0o600)
	detail := fmt.Sprintf("err=%v ready=%t error=%q code=%s first sync after %s, size %sx%s, ops: %s",
		err, g.ready, g.errMsg, g.errCode, g.firstSync.Round(time.Millisecond), g.width, g.height, g.opsLine())
	frames := g.ops["sync"] > 0 && g.ops["img"] > 0 && g.errMsg == ""
	switch mode {
	case "nla", "control":
		check("guacd rdp security="+params["security"]+" logs on and streams frames", err == nil && frames, detail)
	case "wrongpw":
		check("guacd rdp with a wrong password is refused by NLA", !frames && g.errMsg != "", detail)
	case "tls":
		check("guacd rdp security=tls is refused by an NLA-only server", !frames && g.errMsg != "", detail)
	}

	// Check-in: the binder revokes the session token by accessor; its leases go with it.
	bt := root.do("POST", "auth/token/create", map[string]any{"policies": []string{"acc-binder-lab"}, "ttl": "5m"})
	binder := root.with(str(bt.auth, "client_token"))
	t0 := time.Now()
	rv := binder.do("POST", "auth/token/revoke-accessor", map[string]any{"accessor": loginAcc})
	check("binder revokes the session token by accessor", rv.code == 204, rv.brief())
	back, took := waitAvailable(root, labSet, user, 60*time.Second)
	check("account checked in after the token revocation", back, fmt.Sprintf("available after %s (%s since revoke)", took.Round(time.Millisecond), time.Since(t0).Round(time.Millisecond)))
	lk = sess.do("GET", "auth/token/lookup-self", nil)
	check("the session token is gone", lk.code == 403, lk.brief())
	c, _ = ldapBind(user+"@lab.test", pw)
	check("the directory refuses the old password after check-in", c == 49, fmt.Sprintf("result code %d", c))
	r2 := root.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "1m"})
	pw2 := str(r2.data, "password")
	check("next check-out returns a different password", r2.code == 200 && pw2 != "" && pw2 != pw, fmt.Sprintf("%s, password %s", r2.brief(), shape(pw2)))
	c, _ = ldapBind(user+"@lab.test", pw2)
	check("the new password binds", c == 0, fmt.Sprintf("result code %d", c))
	rl := root.do("PUT", "sys/leases/revoke", map[string]any{"lease_id": str(r2.top, "lease_id")})
	back, took = waitAvailable(root, labSet, user, 60*time.Second)
	check("lease revocation checks the account in", ok2(rl) && back, fmt.Sprintf("%s, available after %s", rl.brief(), took.Round(time.Millisecond)))
	c, _ = ldapBind(user+"@lab.test", pw2)
	check("that password no longer binds either", c == 49, fmt.Sprintf("result code %d", c))
	binder.do("POST", "auth/token/revoke-self", nil)
}

func expiry(root *bao) {
	fmt.Println("== expiry of a check-out lease")
	sess, acc := login(root)
	r := sess.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "20s"})
	pw := str(r.data, "password")
	check("check-out with ttl 20s", r.code == 200 && pw != "", fmt.Sprintf("%s, lease ttl %ss", r.brief(), str(r.top, "lease_duration")))
	back, took := waitAvailable(root, labSet, labUser, 120*time.Second)
	check("account back in the library when the lease expires", back, fmt.Sprintf("after %s", took.Round(time.Second)))
	c, _ := ldapBind(labUser+"@lab.test", pw)
	check("password of the expired check-out no longer binds", c == 49, fmt.Sprintf("result code %d", c))
	rv := root.do("POST", "auth/token/revoke-accessor", map[string]any{"accessor": acc})
	note("session token revoked: %s", rv.brief())
}

func second(root *bao) {
	fmt.Println("== a second check-out while the only account is out")
	a, accA := login(root)
	r := a.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "10m"})
	check("session A checks out", r.code == 200, r.brief())
	b, accB := login(root)
	r = b.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "10m"})
	check("session B is refused while A holds the account", r.code != 200, r.brief())
	rv := root.do("POST", "auth/token/revoke-accessor", map[string]any{"accessor": accA})
	back, took := waitAvailable(root, labSet, labUser, 60*time.Second)
	check("revoking A returns the account", ok2(rv) && back, fmt.Sprintf("available after %s", took.Round(time.Millisecond)))
	r = b.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "10m"})
	check("session B checks out after A is gone", r.code == 200, r.brief())
	rv = root.do("POST", "auth/token/revoke-accessor", map[string]any{"accessor": accB})
	back, took = waitAvailable(root, labSet, labUser, 60*time.Second)
	check("revoking B returns the account", ok2(rv) && back, fmt.Sprintf("available after %s", took.Round(time.Millisecond)))
}
