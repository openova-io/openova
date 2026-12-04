package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SEC-G15, a first-party service on database users that OpenBao issues
// (SEC-300). The service is the billing engine of the Sovereign: kit slot
// 13f installs release chargeback of bp-chargeback in namespace chargeback,
// in the primary region only. In that region it records:
//
//  1. Deployment chargeback is available, and its container chargeback logs
//     in through OpenBao: DATABASE_OPENBAO_ROLE is
//     <namespace>.<its service account>.<database>.rw and DATABASE_URL
//     names the -rw Service of a CNPG Cluster of the namespace and that
//     database with no user and no password, both plain values, no Secret;
//  2. the engine's sessions in that database are users OpenBao issued: in
//     the Cluster's primary instance, every client session of the database
//     but the superuser's is a user whose name starts with v- (OpenBao's
//     name of a dynamic user), who is a member of <database>_rw and whose
//     VALID UNTIL lies at most 24 hours ahead (the longest lease the binder
//     of platform/secrets-lib allows), and there is at least one;
//  3. no Secret of the namespace holds the password of a role that can log
//     in: the measurement of SEC-G13 (check_sec_db.go, noSecret), with the
//     users of step 2 among the login roles it tries.
//
// The check reads and changes nothing on the Sovereign but the sessions of
// its own probes; the SQL runs in the primary instance as the superuser over
// the local socket, as for SEC-G13. Stopping OpenBao to watch the engine
// keep serving is destructive and is not part of it.
const secSvcID = "SEC-G15"

const (
	secSvcNS        = "chargeback"
	secSvcApp       = "chargeback"
	secSvcContainer = "chargeback"
	secSvcUserMark  = "v-"
)

type secSvcCheck struct {
	kubectl kubectlFunc
}

func init() { RegisterCheck(secSvcCheck{kubectl: kube.Region.Run}) }

func (secSvcCheck) ID() string { return secSvcID }

// secSvcState is what the steps learn and hand on.
type secSvcState struct {
	sa, role, cluster, database, primary string
	users                                []string
}

func (c secSvcCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, secSvcID, n, name, fn)
	}
	st := &secSvcState{}
	wired := step("Deployment "+secSvcNS+"/"+secSvcApp+" is available and logs in to its database through an OpenBao role, with no credential in its address", func(ev Evidence) error {
		return c.deployment(ctx, region, st, ev)
	})
	sessions := wired && step("the engine's sessions in its database are users OpenBao issued", func(ev Evidence) error {
		return c.sessions(ctx, region, st, ev)
	})
	if sessions {
		step("no Secret of namespace "+secSvcNS+" holds the password of a role that can log in", func(ev Evidence) error {
			return secDBCheck{kubectl: c.kubectl}.noSecret(ctx, region, &secDBState{ns: secSvcNS, primary: st.primary, user: st.users[0]}, ev)
		})
	}
	return nil
}

// deployment reads the engine's Deployment: its availability, its service
// account and the two variables of its database.
func (c secSvcCheck) deployment(ctx context.Context, region kube.Region, st *secSvcState, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", secSvcNS, "get", "deployment", secSvcApp, "-o", "json")
	if err != nil {
		return err
	}
	var d struct {
		Spec struct {
			Replicas *int `json:"replicas"`
			Template struct {
				Spec struct {
					ServiceAccountName string `json:"serviceAccountName"`
					Containers         []struct {
						Name string `json:"name"`
						Env  []struct {
							Name      string          `json:"name"`
							Value     string          `json:"value"`
							ValueFrom json.RawMessage `json:"valueFrom"`
						} `json:"env"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
		Status struct {
			AvailableReplicas int `json:"availableReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return fmt.Errorf("the Deployment %s/%s is not JSON: %v", secSvcNS, secSvcApp, err)
	}
	want := 1
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	st.sa = d.Spec.Template.Spec.ServiceAccountName
	ev["replicas"], ev["available"], ev["service_account"] = want, d.Status.AvailableReplicas, st.sa
	if want < 1 || d.Status.AvailableReplicas != want {
		return fmt.Errorf("the Deployment %s/%s has %d of %d replicas available", secSvcNS, secSvcApp, d.Status.AvailableReplicas, want)
	}
	env, from := map[string]string{}, map[string]bool{}
	found := false
	for _, ct := range d.Spec.Template.Spec.Containers {
		if ct.Name != secSvcContainer {
			continue
		}
		found = true
		for _, e := range ct.Env {
			env[e.Name], from[e.Name] = e.Value, len(e.ValueFrom) > 0
		}
	}
	if !found {
		return fmt.Errorf("the Deployment %s/%s has no container %s", secSvcNS, secSvcApp, secSvcContainer)
	}
	for _, name := range []string{"DATABASE_URL", "DATABASE_OPENBAO_ROLE"} {
		if from[name] {
			return fmt.Errorf("the container's %s is read from another object (valueFrom), not a plain value", name)
		}
	}
	u, err := url.Parse(env["DATABASE_URL"])
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return errors.New("the container's DATABASE_URL is not a postgres:// address")
	}
	q := u.Query()
	if u.User != nil || q.Has("user") || q.Has("password") || q.Has("passfile") {
		return errors.New("the container's DATABASE_URL carries a user or a password")
	}
	host := u.Hostname()
	st.cluster = strings.TrimSuffix(strings.SplitN(host, ".", 2)[0], "-rw")
	st.database = strings.TrimPrefix(u.Path, "/")
	st.role = env["DATABASE_OPENBAO_ROLE"]
	ev["database_host"], ev["database"], ev["openbao_role"] = host, st.database, st.role
	switch {
	case st.cluster == "" || (host != st.cluster+"-rw."+secSvcNS+".svc.cluster.local" && host != st.cluster+"-rw."+secSvcNS+".svc"):
		return fmt.Errorf("the container's DATABASE_URL names host %q, not the -rw Service of a CNPG Cluster of namespace %s", host, secSvcNS)
	case !secDBName.MatchString(st.database):
		return fmt.Errorf("the container's DATABASE_URL names database %q", st.database)
	case st.role != secSvcNS+"."+st.sa+"."+st.database+".rw":
		return fmt.Errorf("the container's DATABASE_OPENBAO_ROLE is %q, not %s.%s.%s.rw", st.role, secSvcNS, st.sa, st.database)
	}
	return nil
}

// sessions lists the client sessions of the database in the primary instance.
func (c secSvcCheck) sessions(ctx context.Context, region kube.Region, st *secSvcState, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", secSvcNS, "get", "pods", "-l", "cnpg.io/cluster="+st.cluster+",cnpg.io/instanceRole=primary",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return err
	}
	pods := strings.Fields(string(out))
	if len(pods) != 1 {
		return fmt.Errorf("the Cluster %s has %d running primary instances (%v), want 1", st.cluster, len(pods), pods)
	}
	st.primary = pods[0]
	ev["primary"] = st.primary
	v, err := secDBCheck{kubectl: c.kubectl}.psql(ctx, region, &secDBState{ns: secSvcNS, primary: st.primary}, Evidence{}, "super", st.database, secSvcSQL(st.database), "", "")
	if err != nil {
		return err
	}
	if v.one("result") != "ok" {
		return fmt.Errorf("the sessions of database %s could not be listed in %s (%q)", st.database, st.primary, v.one("result"))
	}
	bad := []string{}
	for _, s := range strings.Split(v.one("answer"), ",") {
		if s == "" {
			continue
		}
		user, rest, _ := strings.Cut(s, ":")
		st.users = append(st.users, user)
		if !strings.HasPrefix(user, secSvcUserMark) || rest != "true:true" {
			bad = append(bad, s)
		}
	}
	ev["users"], ev["not_issued"] = st.users, bad
	switch {
	case len(st.users) == 0:
		return fmt.Errorf("database %s has no client session but the superuser's: the engine is not connected, nothing was measured", st.database)
	case len(bad) > 0:
		return fmt.Errorf("sessions of database %s are not users OpenBao issued (<user>:<member of %s_rw>:<valid until at most 24h ahead>): %s", st.database, st.database, strings.Join(bad, ", "))
	}
	return nil
}

// secSvcSQL lists, once per user, the client sessions of the database other
// than the superuser's and this one: <user>:<member of <database>_rw>:<VALID
// UNTIL in the next 24 hours>, separated by commas.
func secSvcSQL(database string) string {
	return "SELECT coalesce(string_agg(DISTINCT a.usename || ':' || pg_catalog.pg_has_role(a.usename, '" + database + "_rw', 'MEMBER')::text || ':' || " +
		"coalesce((r.rolvaliduntil > now() AND r.rolvaliduntil <= now() + interval '24 hours')::text, 'false'), ','), '') " +
		"FROM pg_catalog.pg_stat_activity a JOIN pg_catalog.pg_roles r ON r.rolname = a.usename " +
		"WHERE a.datname = '" + database + "' AND a.backend_type = 'client backend' AND a.pid <> pg_catalog.pg_backend_pid() AND a.usename <> 'postgres'"
}
