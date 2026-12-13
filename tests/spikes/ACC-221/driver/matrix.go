package main

// The policy matrix: which path forms let a session check out only its own library set,
// and which let the binder check an account in through the manage endpoint.

import (
	"fmt"
	"strings"
	"time"
)

type pol struct{ name, text string }

var sessionPolicies = []pol{
	{"s0-none", ``},
	{"s1-prefix", `path "ldap/library/acc.lab.*" { capabilities = ["update"] }`},
	{"s2-prefix-ttl-only", sessionPolicy},
	{"s3-plus-inside-segment", `path "ldap/library/acc.lab.+/check-out" { capabilities = ["update"] }`},
	{"s4-plus-segment", `path "ldap/library/+/check-out" { capabilities = ["update"] }`},
	{"s5-star-mid-path", `path "ldap/library/acc.*/check-out" { capabilities = ["update"] }`},
	{"s6-exact", `path "ldap/library/acc.lab.rdp1/check-out" { capabilities = ["update"] }`},
}

var binderPolicies = []pol{
	{"b1-manage-star-mid-path", `path "ldap/library/manage/acc.*/check-in" { capabilities = ["update"] }`},
	{"b2-manage-plus-segment", `path "ldap/library/manage/+/check-in" { capabilities = ["update"] }`},
	{"b3-manage-prefix", `path "ldap/library/manage/acc.*" { capabilities = ["update"] }`},
}

func verdict(r reply) string {
	if r.code == 403 {
		return "denied   " + r.brief()
	}
	return "allowed  " + r.brief()
}

func obs(p, what string, r reply) {
	fmt.Printf("MATRIX %-24s %-34s %s\n", p, what, verdict(r))
}

// tokenFor writes the policy (when it has text) and creates a token that carries it.
func tokenFor(root *bao, p pol) (*bao, string) {
	pols := []string{"default"}
	if p.text != "" {
		r := root.do("PUT", "sys/policies/acl/m-"+p.name, map[string]any{"policy": p.text})
		if !ok2(r) {
			fmt.Printf("MATRIX %-24s policy write refused: %s\n", p.name, r.brief())
		}
		pols = append(pols, "m-"+p.name)
	}
	t := root.do("POST", "auth/token/create", map[string]any{"policies": pols, "ttl": "5m"})
	return root.with(str(t.auth, "client_token")), str(t.auth, "accessor")
}

func capsSelf(c *bao, p string, paths ...string) {
	r := c.do("POST", "sys/capabilities-self", map[string]any{"paths": paths})
	for _, x := range paths {
		fmt.Printf("MATRIX %-24s capabilities %-44s %v\n", p, x, r.top[x])
	}
}

func probeSetBody() map[string]any {
	return map[string]any{"service_account_names": []string{"acc-rdp-3"}, "ttl": "10m", "max_ttl": "55m"}
}

func matrix(root *bao) {
	fmt.Println("== policy matrix (allowed = not 403; a 4xx other than 403 passed the policy check)")
	var s2 = map[string]reply{}
	for _, p := range sessionPolicies {
		c, acc := tokenFor(root, p)
		capsSelf(c, p.name, "ldap/library/"+labSet+"/check-out", "ldap/library/"+otherSet+"/check-out", "ldap/library/"+probeSet)
		lab := c.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "1m"})
		obs(p.name, "check-out own set", lab)
		other := c.do("PUT", "ldap/library/"+otherSet+"/check-out", map[string]any{"ttl": "1m"})
		obs(p.name, "check-out other namespace set", other)
		names := c.do("POST", "ldap/library/"+probeSet, probeSetBody())
		obs(p.name, "write set config (accounts)", names)
		ttl := c.do("POST", "ldap/library/"+probeSet, map[string]any{"ttl": "11m"})
		obs(p.name, "write set config (ttl only)", ttl)
		if ttl.code != 403 {
			rs := root.do("GET", "ldap/library/"+probeSet, nil)
			fmt.Printf("MATRIX %-24s %-34s ttl now %v, accounts %v\n", p.name, "set config after the write", rs.data["ttl"], rs.data["service_account_names"])
			root.do("POST", "ldap/library/"+probeSet, probeSetBody())
		}
		evil := c.do("POST", "ldap/library/acc.lab.evil", map[string]any{"service_account_names": []string{"acc-rdp-9"}})
		obs(p.name, "create a new set", evil)
		if evil.code != 403 {
			root.do("DELETE", "ldap/library/acc.lab.evil", nil)
		}
		root.do("POST", "auth/token/revoke-accessor", map[string]any{"accessor": acc})
		for _, s := range [][2]string{{labSet, "acc-rdp-1"}, {otherSet, "acc-rdp-2"}} {
			if back, _ := waitAvailable(root, s[0], s[1], 60*time.Second); !back {
				fmt.Printf("MATRIX %-24s %s did not come back\n", p.name, s[1])
			}
		}
		if p.name == "s2-prefix-ttl-only" {
			s2["lab"], s2["other"], s2["names"], s2["evil"] = lab, other, names, evil
		}
	}
	check("chosen session policy: own set check-out allowed", s2["lab"].code == 200, s2["lab"].brief())
	check("chosen session policy: other namespace's set denied", s2["other"].code == 403, s2["other"].brief())
	check("chosen session policy: set accounts cannot be rewritten", s2["names"].code == 403, s2["names"].brief())
	check("chosen session policy: no new set", s2["evil"].code == 403 || s2["evil"].code == 400, s2["evil"].brief())

	for _, p := range binderPolicies {
		out := root.do("PUT", "ldap/library/"+labSet+"/check-out", map[string]any{"ttl": "1m"})
		c, acc := tokenFor(root, p)
		capsSelf(c, p.name, "ldap/library/manage/"+labSet+"/check-in")
		r := c.do("POST", "ldap/library/manage/"+labSet+"/check-in", map[string]any{"service_account_names": []string{labUser}})
		obs(p.name, "manage check-in", r)
		if r.code == 200 {
			back, took := waitAvailable(root, labSet, labUser, 10*time.Second)
			fmt.Printf("MATRIX %-24s %-34s available=%t after %s, check-in data %v\n", p.name, "after the manage check-in", back, took.Round(time.Millisecond), keysOf(r.data))
		}
		rl := root.do("PUT", "sys/leases/revoke", map[string]any{"lease_id": str(out.top, "lease_id")})
		fmt.Printf("MATRIX %-24s %-34s %s\n", p.name, "root lease revoke afterwards", rl.brief())
		root.do("POST", "auth/token/revoke-accessor", map[string]any{"accessor": acc})
		if back, _ := waitAvailable(root, labSet, labUser, 60*time.Second); !back {
			fmt.Printf("MATRIX %-24s acc-rdp-1 did not come back\n", p.name)
		}
	}
}

func keysOf(m map[string]any) string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return "[" + strings.Join(k, " ") + "]"
}
