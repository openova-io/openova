package productdoor

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const repoRoot = "../../../../../.."

// itemChart is a copy of the chart of the item's Blueprint with its
// dependencies built, so the tree keeps no archive.
func itemChart(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	for _, chart := range []string{"postgres", "secrets-lib", "topology-lib"} {
		from := filepath.Join(repoRoot, "platform", chart, "chart")
		if err := os.CopyFS(filepath.Join(tmp, chart, "chart"), os.DirFS(from)); err != nil {
			t.Fatal(err)
		}
	}
	chart := filepath.Join(tmp, "postgres", "chart")
	build := exec.Command("bash", filepath.Join(repoRoot, "scripts/helm-dep.sh"), "build", chart) //nolint:gosec // the script of this repository
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("the chart's dependencies: %v\n%s", err, out)
	}
	return chart
}

// render renders the chart with the values of an order, as the release of the
// item does. The error holds what helm said.
func render(t *testing.T, chart string, values any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("helm", "template", "shop-db", chart, "--namespace", "acme", //nolint:gosec // the chart of this repository
		"--api-versions", "postgresql.cnpg.io/v1", "--values", file).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return "", errors.New(string(exit.Stderr))
	}
	if err != nil {
		t.Fatalf("this test renders the chart of the item's Blueprint: %v", err)
	}
	return string(out), nil
}

// contextOrder is an order whose one database is a capability Context.
const contextOrder = `{"blueprint":"bp-postgres","name":"shop-db","values":{
	  "instance":{"name":"shop-db","namespace":"acme"},
	  "databases":[{"name":"shop","capability":"postgres","contract":"v1","alias":"shop",
	    "consumer":{"namespace":"acme"},"binding":{"path":"mounted/data/acme/shared/binding-shop/e1"}}]}}`

// TestAcceptedOrderRenders: the door may neither change nor remove an item, so
// an order it takes has to be one the chart can install, its backup included.
func TestAcceptedOrderRenders(t *testing.T) {
	chart := itemChart(t)
	for name, c := range map[string]struct {
		body string
		want []string
	}{
		"every part": {fullOrder, []string{"kind: Cluster", "kind: ScheduledBackup", "s3://b/database/region-a/acme", "name: \"shop-db-backup-store\"", "retentionPolicy: \"14d\"", "schedule: \"0 0 3 * * *\""}},
		"a Context":  {contextOrder, []string{"kind: Cluster", "kind: Job"}},
		"the least":  {`{"blueprint":"bp-postgres","name":"shop-db","values":{"instance":{"name":"shop-db","namespace":"acme"}}}`, []string{"kind: Cluster"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(rightsFile)
			want(t, f.order(tokenFor("shop"), products(t)[0], c.body), http.StatusCreated, "")
			if len(f.orders) != 1 {
				t.Fatalf("orders = %v, want one", f.orders)
			}
			values := f.orders[0]["values"].(map[string]any)
			if backup, ok := values["backup"].(map[string]any); ok {
				// What the application controller adds for the ordered bucket (render.BackupStore).
				backup["region"] = "region-a"
				backup["objectStore"] = map[string]any{"bucket": "b", "endpoint": "https://s3.example", "secretName": "shop-db-backup-store"}
			}
			out, err := render(t, chart, values)
			if err != nil {
				t.Fatalf("the door took an order that its chart cannot render: %v", err)
			}
			for _, s := range c.want {
				if !strings.Contains(out, s) {
					t.Errorf("the rendered item does not hold %s", s)
				}
			}
		})
	}
}

// TestOrderTheChartRefuses: what the chart refuses for the values of an order,
// the door refuses first, when the caller can still correct it. The chart is
// asked too, so a case that it learns to render shows here.
func TestOrderTheChartRefuses(t *testing.T) {
	chart := itemChart(t)
	context := contextOrder[strings.Index(contextOrder, `{"name":"shop",`):strings.LastIndex(contextOrder, `]}}`)]
	long := "shop-" + strings.Repeat("a", 27)
	for name, c := range map[string]struct{ order, old, new string }{
		"a copy named as its password": {fullOrder, `"secretName":"shop-copy"`, `"secretName":"shop-login"`},
		"two copies of one name":       {fullOrder, `"databases":[`, `"databases":[{"name":"b","owner":"b","reflect":{"secretName":"shop-copy","namespaces":["acme"]}},`},
		"a database without owner":     {contextOrder, context, `{"name":"shop"}`},
		"an epoch below one":           {fullOrder, `"databases":[`, `"rolePasswords":{"epoch":-1},"databases":[`},
		"an unknown listener stage":    {fullOrder, `"openbaoListenerStage":"tls"`, `"openbaoListenerStage":"none"`},
		"a Context with another name":  {contextOrder, `"name":"shop",`, `"name":"Shop",`},
		"a Context of another kind":    {contextOrder, `"capability":"postgres"`, `"capability":"sql"`},
		"a Context without contract":   {contextOrder, `"contract":"v1",`, ``},
		"a Context with a long alias":  {contextOrder, context, strings.NewReplacer(`"alias":"shop"`, `"alias":"`+long+`"`, "binding-shop", "binding-"+long).Replace(context)},
		"a Context without consumer":   {contextOrder, `"consumer":{"namespace":"acme"},`, ``},
		"a Context without binding":    {contextOrder, `,"binding":{"path":"mounted/data/acme/shared/binding-shop/e1"}`, ``},
		"a Context with another path":  {contextOrder, `/e1"`, `/one"`},
		"a Context listed twice":       {contextOrder, context, context + "," + context},
		"two Contexts of one binding":  {contextOrder, context, context + "," + strings.Replace(context, `"name":"shop"`, `"name":"shop2"`, 1)},
		"a login without role":         {fullOrder, `,"role":"shop_app"`, ``},
		"a login of a reserved role":   {fullOrder, `"role":"shop_app"`, `"role":"postgres"`},
		"a login of a system role":     {fullOrder, `"role":"shop_app"`, `"role":"pg_monitor"`},
		"a login taking a wrong role":  {fullOrder, `"role":"shop_app"`, `"role":"shop_app","setRole":"Shop"`},
		"a login of a group role":      {fullOrder, `"role":"shop_app"`, `"role":"shop_ro"`},
		"a login of the test's role":   {fullOrder, `"role":"shop_app"`, `"role":"function_test"`},
		"a login on a dashed database": {fullOrder, `"database":"shop","role"`, `"database":"shop-a","role"`},
		"a login listed twice":         {fullOrder, `"static":[`, `"static":[{"serviceAccount":"shop","database":"shop","role":"shop_b"},`},
		"a role listed twice":          {fullOrder, `"static":[`, `"static":[{"serviceAccount":"shop-b","database":"shop","role":"shop_app"},`},
		"a user without mode":          {fullOrder, `,"mode":"ro"`, ``},
		"a user of two days":           {fullOrder, `"ttl":"24h"`, `"ttl":"48h"`},
		"a user of a broken time":      {fullOrder, `"ttl":"24h"`, `"ttl":"1h30m"`},
		"a user on a dashed database":  {fullOrder, `"database":"shop","mode"`, `"database":"shop-a","mode"`},
		"a user listed twice":          {fullOrder, `"dynamic":[`, `"dynamic":[{"serviceAccount":"shop","database":"shop","mode":"ro"},`},
		"a test on a dashed database":  {fullOrder, `"databases":[`, `"databases":[{"name":"shop-a","owner":"a"},`},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(c.order, c.old) {
				t.Fatalf("the order does not hold %s", c.old)
			}
			body := strings.Replace(c.order, c.old, c.new, 1)
			it, err := parseItem([]byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := render(t, chart, it.Values); err == nil {
				t.Error("the chart renders this order, so the door has no reason to refuse it")
			}
			f := newFixture(rightsFile)
			want(t, f.order(tokenFor("shop"), products(t)[0], body), http.StatusForbidden, "")
			f.nothingDone(t)
		})
	}
}
