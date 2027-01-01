package main

import (
	"fmt"
	"maps"
	"sort"
	"strings"
)

// everyNamespace is the scope of a right that a ClusterRoleBinding gives.
const everyNamespace = "every namespace"

// secretRight is one right of a subject to read Secrets through the Kubernetes
// API: get, list or watch, in one namespace or in every one, on named Secrets
// or, with no name, on all of them.
type secretRight struct {
	subject string // namespace/name of a ServiceAccount, or "group <name>", "user <name>"
	scope   string // a namespace, or everyNamespace
	names   string // the Secret names, sorted, joined by a space; "" = all
	verbs   string // of get, list, watch
	binding string // Kind name of the binding, and the role it binds
	where   string // the file of the kit, or the chart, that renders the binding
}

// builtinSecrets are the built-in ClusterRoles that read Secrets and are in no
// render. edit and admin give Secrets with every verb.
var builtinSecrets = map[string][]string{"cluster-admin": read, "admin": read, "edit": read}

// builtinLabel is the label by which a built-in role takes the rules of others.
var builtinLabel = map[string]string{
	"admin": "rbac.authorization.k8s.io/aggregate-to-admin",
	"edit":  "rbac.authorization.k8s.io/aggregate-to-edit",
	"view":  "rbac.authorization.k8s.io/aggregate-to-view",
}

// rolesOf adds the Roles and ClusterRoles of a release to the two maps.
func rolesOf(r release, clusterRoles, roles map[string]obj) {
	for _, o := range r.objects {
		name := str(dig(o, "metadata", "name"))
		switch str(o["kind"]) {
		case "ClusterRole":
			clusterRoles[name] = o
		case "Role":
			roles[str(dig(o, "metadata", "namespace"))+"/"+name] = o
		}
	}
}

// secretRights are the rights of every subject of the releases to read Secrets.
// A binding means the role of its own release before one of the same name in
// another: two charts of Applications are rendered under one release name. A
// role that is in no release and is not built in gives nothing here.
func secretRights(releases []release) []secretRight {
	everyClusterRole, everyRole := map[string]obj{}, map[string]obj{}
	for _, r := range releases {
		rolesOf(r, everyClusterRole, everyRole)
	}
	seen := map[secretRight]bool{}
	var out []secretRight
	for _, r := range releases {
		clusterRoles, roles := maps.Clone(everyClusterRole), maps.Clone(everyRole)
		rolesOf(r, clusterRoles, roles)
		for _, o := range r.objects {
			kind := str(o["kind"])
			if kind != "ClusterRoleBinding" && kind != "RoleBinding" {
				continue
			}
			ns, role := str(dig(o, "metadata", "namespace")), str(dig(o, "roleRef", "name"))
			var grants [][2]string
			if str(dig(o, "roleRef", "kind")) == "Role" {
				grants = secretGrants(roles[ns+"/"+role])
			} else {
				grants = clusterRoleGrants(role, clusterRoles, map[string]bool{})
			}
			scope := ns
			if kind == "ClusterRoleBinding" {
				scope = everyNamespace
			}
			for _, s := range list(o["subjects"]) {
				subject := strings.ToLower(str(dig(s, "kind"))) + " " + str(dig(s, "name"))
				if str(dig(s, "kind")) == "ServiceAccount" {
					in := str(dig(s, "namespace"))
					if in == "" {
						in = ns
					}
					subject = in + "/" + str(dig(s, "name"))
				}
				for _, g := range grants {
					right := secretRight{subject: subject, scope: scope, names: g[0], verbs: g[1],
						binding: kind + " " + str(dig(o, "metadata", "name")) + " -> " + str(dig(o, "roleRef", "kind")) + " " + role, where: r.file}
					if !seen[right] {
						seen[right] = true
						out = append(out, right)
					}
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return strings.Join([]string{a.subject, a.scope, a.names, a.verbs, a.binding, a.where}, "\x00") <
			strings.Join([]string{b.subject, b.scope, b.names, b.verbs, b.binding, b.where}, "\x00")
	})
	return out
}

// clusterRoleGrants are the grants of a ClusterRole, built-in ones included, and
// of every ClusterRole that it takes in by its labels.
func clusterRoleGrants(name string, roles map[string]obj, seen map[string]bool) [][2]string {
	if seen[name] {
		return nil
	}
	seen[name] = true
	var out [][2]string
	var selectors []any
	if role, ok := roles[name]; ok {
		out = secretGrants(role)
		selectors = list(dig(role, "aggregationRule", "clusterRoleSelectors"))
	} else {
		if verbs := builtinSecrets[name]; verbs != nil {
			out = append(out, [2]string{"", strings.Join(verbs, " ")})
		}
		if label := builtinLabel[name]; label != "" {
			selectors = []any{obj{"matchLabels": obj{label: "true"}}}
		}
	}
	for other, role := range roles {
		labels := stringMap(dig(role, "metadata", "labels"))
		for _, s := range selectors {
			if selects(s, labels) {
				out = append(out, clusterRoleGrants(other, roles, seen)...)
				break
			}
		}
	}
	return out
}

// secretGrants are the names and verbs of each rule of a role that reads Secrets.
func secretGrants(role obj) [][2]string {
	var out [][2]string
	for _, r := range list(role["rules"]) {
		groups, resources := stringList(dig(r, "apiGroups")), stringList(dig(r, "resources"))
		if !contains(groups, "") && !contains(groups, "*") || !contains(resources, "secrets") && !contains(resources, "*") {
			continue
		}
		var verbs []string
		for _, v := range read {
			if contains(stringList(dig(r, "verbs")), v) || contains(stringList(dig(r, "verbs")), "*") {
				verbs = append(verbs, v)
			}
		}
		if len(verbs) == 0 {
			continue
		}
		names := append([]string{}, stringList(dig(r, "resourceNames"))...)
		sort.Strings(names)
		out = append(out, [2]string{strings.Join(names, " "), strings.Join(verbs, " ")})
	}
	return out
}

func (r secretRight) String() string {
	names := r.names
	if names == "" {
		names = "*"
	}
	return fmt.Sprintf("%s | %s | %s | %s | %s | %s", r.subject, r.scope, names, r.verbs, r.binding, r.where)
}
