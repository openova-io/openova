package broker

import (
	"context"
	"fmt"
	"strings"
	"testing"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
)

// TestOpen_Account: each combination of the target's kind, a grant or
// break-glass, the grant's account and the account the body names. A session
// under a grant takes the grant's account, and a body that names another is
// refused; a break-glass session takes the body's; either is opened only when
// the target offers the account (kind pod none, kind ssh one of its
// principals, kind database one of its modes), and the session and its
// opening record carry it.
func TestOpen_Account(t *testing.T) {
	accounts := []string{"", "gate", "ops", "ro", "rw", "root"}
	for _, kind := range []string{accessv1.KindPod, accessv1.KindSSH, accessv1.KindDatabase} {
		for _, glass := range []bool{false, true} {
			for _, granted := range accounts {
				if glass && granted != "" {
					continue // a break-glass session has no grant
				}
				for _, asked := range accounts {
					cell := fmt.Sprintf("%s, break-glass %v, the grant's account %q, the body's %q", kind, glass, granted, asked)
					tg := target(true)
					if kind == accessv1.KindSSH {
						tg.Spec.Kind, tg.Spec.Pod = accessv1.KindSSH, nil
						tg.Spec.SSH = &accessv1.SSHTarget{Host: "db.acme.internal", Principals: []string{"gate", "ops"}}
					}
					if kind == accessv1.KindDatabase {
						tg.Spec.Kind, tg.Spec.Pod, tg.Spec.Policy.MaxDuration = accessv1.KindDatabase, nil, "55m"
						// A target that offers ro only: a grant or a body naming rw is refused.
						tg.Spec.Database = &accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{accessv1.ModeReadOnly}}
					}
					gr := grant("g", jane, accessv1.PhaseActive)
					gr.Spec.Account = granted
					g := newRig(t, tg, gr)
					body, groups := fmt.Sprintf(`{"namespace":"acme","grant":"g","account":%q}`, asked), ""
					if glass {
						body, groups = fmt.Sprintf(`{"namespace":"acme","target":"shell","breakGlassReason":"the database is down","account":%q}`, asked), admins
					}
					want, account := "201 ", asked
					if !glass {
						account = granted
					}
					offers := map[string]bool{accessv1.KindPod: account == "", accessv1.KindSSH: account == "gate" || account == "ops",
						accessv1.KindDatabase: account == "ro"}[kind]
					switch {
					case !glass && asked != "" && asked != granted:
						want = "403 not-in-grant"
					case !offers:
						want = "403 account-not-offered"
					}
					status, code, _ := g.do(t, req{method: "POST", path: "/api/v1/sessions", who: jane, groups: groups, origin: origin, notice: true, body: body})
					if got := fmt.Sprint(status, " ", code); got != want {
						t.Errorf("%s: %s %q, want %s", cell, got, g.said, want)
						continue
					}
					if status != 201 {
						// The refusal names the accounts: the grant's and the body's, or
						// the ones the target offers and the one asked.
						says := fmt.Sprintf("names the account %q, not %q", granted, asked)
						if want == "403 account-not-offered" {
							says = fmt.Sprintf("of kind %s offers %s, not the account %q", kind, map[string]string{accessv1.KindPod: "no account", accessv1.KindSSH: "the accounts gate, ops",
								accessv1.KindDatabase: "the modes ro"}[kind], account)
						}
						if !strings.Contains(g.said, says) {
							t.Errorf("%s: the refusal says %q, not %q", cell, g.said, says)
						}
						continue
					}
					var list accessv1.AccessSessionList
					_ = g.c.List(context.Background(), &list)
					op := g.ev.data(events.SubjectSessionOpened)
					if len(list.Items) != 1 || list.Items[0].Spec.Account != account || len(op) != 1 || op[0]["account"] != account {
						t.Errorf("%s: sessions %v, opening records %v, want the account %q in both", cell, list.Items, op, account)
					}
				}
			}
		}
	}
}
