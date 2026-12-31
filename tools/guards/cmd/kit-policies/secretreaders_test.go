package main

import "testing"

// A binding to a built-in role reads Secrets although no render holds the role,
// and a role takes the rights of every role that its labels take in. A role
// that no binding names is a reader by itself, whatever it takes in.
func TestBuiltInAndAggregatedRolesReadSecrets(t *testing.T) {
	const (
		secrets = `"rules": [{"apiGroups": [""], "resources": ["secrets"], "verbs": ["get"]}]`
		subject = `"subjects": [{"kind": "ServiceAccount", "name": "reader", "namespace": "a"}]`
	)
	bind := func(role string) string {
		return `{"kind": "ClusterRoleBinding", "metadata": {"name": "b"}, "roleRef": {"kind": "ClusterRole", "name": "` + role + `"}, ` + subject + `}`
	}
	for name, c := range map[string]struct {
		objects string
		want    []readerLine
	}{
		"cluster-admin": {bind("cluster-admin"), []readerLine{{"a/reader", "", "get list watch"}}},
		"edit":          {bind("edit"), []readerLine{{"a/reader", "", "get list watch"}}},
		"view":          {bind("view"), nil},
		"view with a role of the installation": {
			bind("view") + `, {"kind": "ClusterRole", "metadata": {"name": "more", "labels": {"rbac.authorization.k8s.io/aggregate-to-view": "true"}}, ` + secrets + `}`,
			[]readerLine{{"a/reader", "", "get"}, {"role more", "", "get"}},
		},
		"a role that takes in another": {
			bind("whole") + `, {"kind": "ClusterRole", "metadata": {"name": "whole"}, "aggregationRule": {"clusterRoleSelectors": [{"matchLabels": {"part": "yes"}}]}},
			{"kind": "ClusterRole", "metadata": {"name": "part", "labels": {"part": "yes"}}, ` + secrets + `}`,
			[]readerLine{{"a/reader", "", "get"}, {"role part", "", "get"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := []release{{file: "slot.yaml", objects: objs(t, "["+c.objects+"]")}}
			if got, _ := checkReaders(in, c.want, true); len(got) != 0 {
				t.Errorf("want exactly %v, findings %q", c.want, got)
			}
		})
	}
}
