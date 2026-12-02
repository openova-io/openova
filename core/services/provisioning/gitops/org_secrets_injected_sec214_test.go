package gitops

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"text/template"

	"gopkg.in/yaml.v3"
)

// SEC-214: a marketplace Organization's single-cluster databases and its
// Applications read their credentials as files mounted from OpenBao, and no
// file the provisioning service writes to Git holds one.

// sec214Docs decodes every YAML document of body.
func sec214Docs(t *testing.T, label, body string) []map[string]any {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(body))
	var out []map[string]any
	for {
		var d map[string]any
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s is not valid YAML: %v\n%s", label, err, body)
		}
		if d != nil {
			out = append(out, d)
		}
	}
	return out
}

// sec214Find returns the one document of kind and name.
func sec214Find(t *testing.T, label string, docs []map[string]any, kind, name string) map[string]any {
	t.Helper()
	var hit []map[string]any
	for _, d := range docs {
		if d["kind"] == kind && sec214Get(d, "metadata", "name") == name {
			hit = append(hit, d)
		}
	}
	if len(hit) != 1 {
		t.Fatalf("%s: want exactly one %s %q, found %d", label, kind, name, len(hit))
	}
	return hit[0]
}

// sec214Get walks maps by key; nil when a step is missing.
func sec214Get(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func sec214List(v any) []any {
	l, _ := v.([]any)
	return l
}

// sec214Strings turns a YAML list of strings into a Go slice.
func sec214Strings(v any) []string {
	var out []string
	for _, e := range sec214List(v) {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// sec214DBApps are the catalogue apps that need a database, sorted.
func sec214DBApps(t *testing.T) []string {
	t.Helper()
	var apps []string
	for slug, spec := range KnownApps {
		if spec.NeedsDB != "" {
			apps = append(apps, slug)
		}
	}
	sort.Strings(apps)
	if len(apps) < 12 {
		t.Fatalf("control failed: %d catalogue apps need a database, expected the 12 of the catalogue: %v", len(apps), apps)
	}
	return apps
}

const sec214Mount = "/var/run/secrets/openova"

// TestOrgBirthScriptIsTheLibrarys renders the library's birth script for a
// plan with no seed and no reader, as Helm does (Helm templates are Go
// templates; the define uses no function of Helm's), and holds the Go copy
// equal to it.
func TestOrgBirthScriptIsTheLibrarys(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "platform", "secrets-lib", "chart", "templates", "_birth.tpl"))
	if err != nil {
		t.Fatalf("read the library's birth script: %v", err)
	}
	tpl, err := template.New("birth").Parse(string(src))
	if err != nil {
		t.Fatalf("parse the library's birth script: %v", err)
	}
	var b strings.Builder
	if err := tpl.ExecuteTemplate(&b, "openova.birthScript", map[string]any{"readsApi": false, "readers": false}); err != nil {
		t.Fatalf("render openova.birthScript: %v", err)
	}
	want := b.String()
	if !strings.HasPrefix(want, "#!/bin/sh\n") || !strings.Contains(want, `say "done"`) {
		t.Fatalf("control failed: the rendered library script is not the birth script:\n%s", want)
	}
	if orgBirthScript == want {
		return
	}
	got, exp := strings.Split(orgBirthScript, "\n"), strings.Split(want, "\n")
	for i := 0; i < len(got) || i < len(exp); i++ {
		var g, e string
		if i < len(got) {
			g = got[i]
		}
		if i < len(exp) {
			e = exp[i]
		}
		if g != e {
			t.Fatalf("orgBirthScript differs from the library's birth script at line %d:\n  copy:    %q\n  library: %q\nCopy the library's rendering into orgBirthScript.", i+1, g, e)
		}
	}
}

// TestEveryDBAppReadsItsValuesFromFiles renders every catalogue app that needs
// a database into an Organization's tree and asserts, for each: the host file
// births exactly the values the cart reads and mounts nothing else; no file
// holds a Secret or a value; the database server and every container of the
// app mount SecretProviderClass org-db and take each value by the app's route.
func TestEveryDBAppReadsItsValuesFromFiles(t *testing.T) {
	g := NewManifestGenerator("clusters/sov/org-tenants")
	g.ParentDomain = "omani.homes"
	secretName := regexp.MustCompile(`(?i)(PASSWORD|TOKEN|KEY|SECRET)`)

	for _, app := range sec214DBApps(t) {
		for _, plan := range []string{"s", "m", "flexi"} {
			t.Run(app+"/plan="+plan, func(t *testing.T) {
				files, appDocs := g.GeneratePerOrgAppsTree("acme", plan, []string{app})
				spec := KnownApps[app]
				_, fromFile, compose := appDBEnv(app, spec, "acme", "omani.homes")
				if len(fromFile) == 0 {
					t.Fatalf("control failed: %s needs a database but appDBEnv names no value", app)
				}
				wantObjects := []string{orgDBPasswordObject}
				if spec.DBEnvStyle == "bookstack" {
					wantObjects = []string{orgBookstackAppKeyObject, orgDBPasswordObject}
				}

				// No file holds a Secret.
				for p, c := range files {
					for _, d := range sec214Docs(t, p, c) {
						if d["kind"] == "Secret" {
							t.Errorf("%s holds a Secret %v", p, sec214Get(d, "metadata", "name"))
						}
					}
				}
				for _, d := range appDocs {
					if d == OrgInjectionDoc {
						t.Errorf("appDocs lists %s, a host file: the vCluster index would name a file it does not hold", d)
					}
				}

				// The host file: one value per object, born in acme, mounted by org-db.
				hostPath := PerOrgHostAppsDir + "/" + OrgInjectionDoc
				host, ok := files[hostPath]
				if !ok {
					t.Fatalf("%s not rendered (keys: %v)", hostPath, keys(files))
				}
				hd := sec214Docs(t, hostPath, host)
				spc := sec214Find(t, hostPath, hd, "SecretProviderClass", "org-db")
				if ns := sec214Get(spc, "metadata", "namespace"); ns != "acme" {
					t.Errorf("SecretProviderClass org-db is in namespace %v, want acme (the host namespace the synced pods run in)", ns)
				}
				if sec214Get(spc, "spec", "secretObjects") != nil {
					t.Errorf("SecretProviderClass org-db sets secretObjects: the driver would copy the values into a Secret")
				}
				params, _ := sec214Get(spc, "spec", "parameters").(map[string]any)
				for k, v := range map[string]string{"roleName": "workload", "audience": "openbao", "openbaoAddress": "http://openbao.openbao.svc.cluster.local:8200"} {
					if params[k] != v {
						t.Errorf("SecretProviderClass org-db parameter %s = %v, want %s", k, params[k], v)
					}
				}
				if p := sec214Get(spc, "spec", "provider"); p != "openbao" {
					t.Errorf("SecretProviderClass org-db provider = %v, want openbao", p)
				}
				var objects []map[string]any
				objText, _ := params["objects"].(string)
				if err := yaml.Unmarshal([]byte(objText), &objects); err != nil {
					t.Fatalf("objects of org-db is not a YAML list: %v\n%s", err, objText)
				}
				var gotObjects []string
				for _, o := range objects {
					n, _ := o["objectName"].(string)
					gotObjects = append(gotObjects, n)
					if want := "mounted/data/acme/shared/" + n + "/e1"; o["secretPath"] != want {
						t.Errorf("object %s: secretPath %v, want %s", n, o["secretPath"], want)
					}
					if o["secretKey"] != "password" {
						t.Errorf("object %s: secretKey %v, want password", n, o["secretKey"])
					}
				}
				if !reflect.DeepEqual(gotObjects, wantObjects) {
					t.Errorf("org-db objects = %v, want %v", gotObjects, wantObjects)
				}

				job := sec214Find(t, hostPath, hd, "Job", sec214JobName(t, hd))
				pod := sec214Get(job, "spec", "template", "spec")
				if sa := sec214Get(pod, "serviceAccountName"); sa != "org-db-secrets-birth" {
					t.Errorf("birth Job runs as %v, want org-db-secrets-birth (bound by role secrets-birth as *-secrets-birth)", sa)
				}
				sec214Find(t, hostPath, hd, "ServiceAccount", "org-db-secrets-birth")
				env := map[string]any{}
				for _, e := range sec214List(sec214Get(sec214List(sec214Get(pod, "containers"))[0], "env")) {
					env[sec214Get(e, "name").(string)] = sec214Get(e, "value")
				}
				for k, v := range map[string]string{"BAO_ROLE": "secrets-birth", "MOUNT": "mounted", "PEERS": "", "PLAN_FILE": "/etc/secrets-birth/plan/plan"} {
					if env[k] != v {
						t.Errorf("birth Job env %s = %v, want %q", k, env[k], v)
					}
				}
				cm := sec214Find(t, hostPath, hd, "ConfigMap", sec214JobName(t, hd))
				var wantPlan []string
				for _, o := range wantObjects {
					wantPlan = append(wantPlan, "acme/shared/"+o+"/e1 32 0 - self")
				}
				if got := sec214Get(cm, "data", "plan"); got != strings.Join(wantPlan, "\n")+"\n" {
					t.Errorf("birth plan = %q, want %q", got, strings.Join(wantPlan, "\n")+"\n")
				}
				if got := sec214Get(cm, "data", "birth.sh"); got != orgBirthScript+"\n" {
					t.Errorf("the birth Job's script is not orgBirthScript")
				}

				// The database server: its password file, through its ConfigMap.
				dbFile, dbCM, dbVar := "db-postgres.yaml", "postgres-env", "POSTGRES_PASSWORD_FILE"
				if spec.NeedsDB == "mysql" {
					dbFile, dbCM, dbVar = "db-mysql.yaml", "mysql-env", "MARIADB_PASSWORD_FILE"
				}
				dd := sec214Docs(t, dbFile, files[PerOrgAppsDir+"/"+dbFile])
				if got := sec214Get(sec214Find(t, dbFile, dd, "ConfigMap", dbCM), "data", dbVar); got != sec214Mount+"/db-password" {
					t.Errorf("%s %s = %v, want %s/db-password", dbCM, dbVar, got, sec214Mount)
				}
				srv := sec214Find(t, dbFile, dd, "Deployment", strings.TrimSuffix(dbCM, "-env"))
				sec214AssertMountsOrgDB(t, dbFile, srv, secretName)

				// The app: every container mounts org-db and takes each value by its route.
				appFile := PerOrgAppsDir + "/app-" + app + ".yaml"
				ad := sec214Docs(t, appFile, files[appFile])
				dep := sec214Find(t, appFile, ad, "Deployment", app)
				sec214AssertMountsOrgDB(t, appFile, dep, secretName)

				inj, ok := appInjections[app]
				if !ok {
					t.Fatalf("%s needs a database and has no entry in appInjections", app)
				}
				if inj.image != spec.Image {
					t.Errorf("appInjections[%s] was read for image %s, the app runs %s: read the new image's entrypoint (skopeo inspect --config) and change the entry", app, inj.image, spec.Image)
				}
				podSpec := sec214Get(dep, "spec", "template", "spec")
				containers := append(sec214List(sec214Get(podSpec, "initContainers")), sec214List(sec214Get(podSpec, "containers"))...)
				if (inj.fileVars == nil) == (len(inj.exec) == 0) {
					t.Fatalf("appInjections[%s] must name exactly one route: fileVars (route 2) or exec (route 3)", app)
				}
				for _, c := range containers {
					cname, _ := sec214Get(c, "name").(string)
					if inj.fileVars != nil {
						if len(compose) > 0 {
							t.Errorf("%s: route 2 cannot build %v; only the shim of route 3 does", app, compose)
						}
						if sec214Get(c, "command") != nil {
							t.Errorf("%s/%s: route 2 keeps the image's entrypoint, but command is set", app, cname)
						}
						refs := sec214List(sec214Get(c, "envFrom"))
						if len(refs) != 1 || sec214Get(refs[0], "configMapRef", "name") != app+"-secret-files" {
							t.Errorf("%s/%s: envFrom = %v, want configMapRef %s-secret-files", app, cname, refs, app)
						}
						cmData := sec214Get(sec214Find(t, appFile, ad, "ConfigMap", app+"-secret-files"), "data")
						want := map[string]any{}
						for _, f := range fromFile {
							fv, listed := inj.fileVars[f.name]
							if !listed {
								t.Errorf("%s: route 2 names no file variable for %s", app, f.name)
							}
							if fv != "" {
								want[fv] = sec214Mount + "/" + f.object
							}
						}
						if !reflect.DeepEqual(cmData, want) {
							t.Errorf("%s-secret-files = %v, want %v", app, cmData, want)
						}
						continue
					}
					if got := sec214Strings(sec214Get(c, "command")); !reflect.DeepEqual(got, []string{"/bin/sh", "-c"}) {
						t.Errorf("%s/%s: route 3 command = %v, want [/bin/sh -c]", app, cname, got)
					}
					args := sec214Strings(sec214Get(c, "args"))
					if len(args) != 1 {
						t.Fatalf("%s/%s: route 3 args = %v, want the one shim script", app, cname, args)
					}
					lines := strings.Split(strings.TrimRight(args[0], "\n"), "\n")
					for _, f := range fromFile {
						if !contains(lines, f.name+"="+f.object) {
							t.Errorf("%s/%s: the shim maps no %s=%s:\n%s", app, cname, f.name, f.object, args[0])
						}
					}
					execArgs := inj.exec
					if strings.HasSuffix(cname, "-init") {
						execArgs = []string{"sh", "-c", spec.InitCommand}
					}
					var q []string
					for _, e := range execArgs {
						q = append(q, "'"+strings.ReplaceAll(e, "'", `'\''`)+"'")
					}
					if last := lines[len(lines)-1]; last != "exec "+strings.Join(q, " ") {
						t.Errorf("%s/%s: the shim ends with %q, want the image's own command %q", app, cname, last, "exec "+strings.Join(q, " "))
					}
				}
			})
		}
	}
}

// sec214JobName is the name of the one Job of the host file.
func sec214JobName(t *testing.T, docs []map[string]any) string {
	t.Helper()
	var names []string
	for _, d := range docs {
		if d["kind"] == "Job" {
			n, _ := sec214Get(d, "metadata", "name").(string)
			names = append(names, n)
		}
	}
	if len(names) != 1 || !regexp.MustCompile(`^org-db-secrets-birth-[0-9a-f]{10}$`).MatchString(names[0]) {
		t.Fatalf("want one Job named org-db-secrets-birth-<10 hex>, found %v", names)
	}
	return names[0]
}

// sec214AssertMountsOrgDB: the pod has the CSI volume of org-db, every
// container mounts it read-only at /var/run/secrets/openova, and no container
// has a secretKeyRef or a variable of a secret-shaped name with a value.
func sec214AssertMountsOrgDB(t *testing.T, label string, dep map[string]any, secretName *regexp.Regexp) {
	t.Helper()
	pod := sec214Get(dep, "spec", "template", "spec")
	var vol any
	for _, v := range sec214List(sec214Get(pod, "volumes")) {
		if sec214Get(v, "name") == "openova-secrets" {
			vol = v
		}
	}
	if sec214Get(vol, "csi", "driver") != "secrets-store.csi.k8s.io" || sec214Get(vol, "csi", "volumeAttributes", "secretProviderClass") != "org-db" || sec214Get(vol, "csi", "readOnly") != true {
		t.Errorf("%s: no read-only CSI volume openova-secrets of SecretProviderClass org-db: %v", label, vol)
	}
	containers := append(sec214List(sec214Get(pod, "initContainers")), sec214List(sec214Get(pod, "containers"))...)
	if len(containers) == 0 {
		t.Fatalf("%s: control failed: the pod has no container", label)
	}
	for _, c := range containers {
		cname := sec214Get(c, "name")
		mounted := false
		for _, m := range sec214List(sec214Get(c, "volumeMounts")) {
			if sec214Get(m, "name") == "openova-secrets" && sec214Get(m, "mountPath") == sec214Mount && sec214Get(m, "readOnly") == true {
				mounted = true
			}
		}
		if !mounted {
			t.Errorf("%s/%v: does not mount openova-secrets read-only at %s", label, cname, sec214Mount)
		}
		for _, e := range sec214List(sec214Get(c, "env")) {
			n, _ := sec214Get(e, "name").(string)
			if sec214Get(e, "valueFrom") != nil {
				t.Errorf("%s/%v: env %s takes valueFrom %v", label, cname, n, sec214Get(e, "valueFrom"))
			}
			if secretName.MatchString(n) {
				t.Errorf("%s/%v: env %s = %v: a value of a secret-shaped name in the pod spec", label, cname, n, sec214Get(e, "value"))
			}
		}
	}
}

// TestOrgSecretsShimExportsTheMountedValues runs the route-3 script of umami's
// container with /bin/sh: the shim exports POSTGRES_PASSWORD from the file,
// builds DATABASE_URL from it and runs the image's own command; with the file
// missing it ends with exit code 78 and runs nothing. Two things are moved and
// nothing else: the mount directory is a temporary one, and the image's
// entrypoint docker-entrypoint.sh is /bin/sh under that name, so the shim's
// `exec 'docker-entrypoint.sh' 'yarn' 'start-docker'` runs the stand-in script
// file `yarn` of the working directory, which prints what it receives.
func TestOrgSecretsShimExportsTheMountedValues(t *testing.T) {
	g := NewManifestGenerator("clusters/sov/org-tenants")
	files, _ := g.GeneratePerOrgAppsTree("acme", "m", []string{"umami"})
	ad := sec214Docs(t, "app-umami.yaml", files[PerOrgAppsDir+"/app-umami.yaml"])
	c := sec214List(sec214Get(sec214Find(t, "app-umami.yaml", ad, "Deployment", "umami"), "spec", "template", "spec", "containers"))[0]
	cmd := sec214Strings(sec214Get(c, "command"))
	args := sec214Strings(sec214Get(c, "args"))
	if !reflect.DeepEqual(cmd, []string{"/bin/sh", "-c"}) || len(args) != 1 {
		t.Fatalf("umami's container is not the shim: command %v, args %v", cmd, args)
	}

	dir := t.TempDir()
	mount, bin, work := filepath.Join(dir, "mount"), filepath.Join(dir, "bin"), filepath.Join(dir, "work")
	for _, d := range []string{mount, bin, work} {
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/bin/sh", filepath.Join(bin, "docker-entrypoint.sh")); err != nil {
		t.Fatal(err)
	}
	stand := "printf 'pw=%s\\nurl=%s\\nargs=%s %s\\n' \"$POSTGRES_PASSWORD\" \"$DATABASE_URL\" \"$0\" \"$*\"\n"
	if err := os.WriteFile(filepath.Join(work, "yarn"), []byte(stand), 0o600); err != nil {
		t.Fatal(err)
	}
	mounted := "Kq7zR2vX9mW4tP8n"
	if err := os.WriteFile(filepath.Join(mount, "db-password"), []byte(mounted), 0o600); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(args[0], sec214Mount, mount)
	if script == args[0] {
		t.Fatalf("control failed: the shim never names %s:\n%s", sec214Mount, args[0])
	}
	// The script goes to /bin/sh on its standard input, which runs it as
	// `/bin/sh -c` does.
	run := func() (string, error) {
		proc := exec.Command("/bin/sh")
		proc.Stdin = strings.NewReader(script)
		proc.Dir = work
		proc.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, err := proc.CombinedOutput()
		return string(out), err
	}

	out, err := run()
	if err != nil {
		t.Fatalf("the shim failed: %v\n%s", err, out)
	}
	want := "pw=" + mounted + "\nurl=postgresql://app:" + mounted + "@postgres:5432/db_umami\nargs=yarn start-docker\n"
	if out != want {
		t.Errorf("the image's command received\n%s\nwant\n%s", out, want)
	}

	if err := os.Remove(filepath.Join(mount, "db-password")); err != nil {
		t.Fatal(err)
	}
	out, err = run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 78 {
		t.Fatalf("with the file missing the shim ended with %v, want exit code 78\n%s", err, out)
	}
	if !strings.Contains(out, "openova: secret file db-password is not mounted") || strings.Contains(out, "pw=") {
		t.Errorf("with the file missing: %q, want the not-mounted message and no run of the image's command", out)
	}
}

// TestOrgSecretsLiteralValues pins the exact text of the route-2 ConfigMaps,
// the servers' ConfigMaps and the MariaDB probe.
func TestOrgSecretsLiteralValues(t *testing.T) {
	g := NewManifestGenerator("clusters/sov/org-tenants")
	files, _ := g.GeneratePerOrgAppsTree("acme", "m", []string{"wordpress", "bookstack", "umami"})
	get := func(file, kind, name string) map[string]any {
		return sec214Find(t, file, sec214Docs(t, file, files[PerOrgAppsDir+"/"+file]), kind, name)
	}
	cases := []struct {
		file, name string
		want       map[string]any
	}{
		{"app-wordpress.yaml", "wordpress-secret-files", map[string]any{
			"WORDPRESS_DB_PASSWORD_FILE": "/var/run/secrets/openova/db-password"}},
		{"app-bookstack.yaml", "bookstack-secret-files", map[string]any{
			"FILE__DB_PASS":     "/var/run/secrets/openova/db-password",
			"FILE__DB_PASSWORD": "/var/run/secrets/openova/db-password",
			"FILE__APP_KEY":     "/var/run/secrets/openova/bookstack-app-key"}},
		{"db-mysql.yaml", "mysql-env", map[string]any{
			"MARIADB_ROOT_PASSWORD_FILE": "/var/run/secrets/openova/db-password",
			"MARIADB_PASSWORD_FILE":      "/var/run/secrets/openova/db-password",
			"MYSQL_USER":                 "app",
			"MYSQL_DATABASE":             "db_bookstack"}},
		{"db-postgres.yaml", "postgres-env", map[string]any{
			"POSTGRES_USER":          "app",
			"POSTGRES_PASSWORD_FILE": "/var/run/secrets/openova/db-password",
			"POSTGRES_DB":            "db_umami"}},
	}
	for _, c := range cases {
		if got := sec214Get(get(c.file, "ConfigMap", c.name), "data"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s ConfigMap %s data = %v, want %v", c.file, c.name, got, c.want)
		}
	}
	probe := sec214Strings(sec214Get(sec214List(sec214Get(get("db-mysql.yaml", "Deployment", "mysql"), "spec", "template", "spec", "containers"))[0], "readinessProbe", "exec", "command"))
	if want := []string{"sh", "-c", `mariadb-admin ping -h 127.0.0.1 -uroot -p"$(cat "$MARIADB_ROOT_PASSWORD_FILE")"`}; !reflect.DeepEqual(probe, want) {
		t.Errorf("mysql readiness probe = %q, want %q", probe, want)
	}
	for p, body := range files {
		if strings.Contains(body, "base64:") {
			t.Errorf("%s carries a key literal (base64:...): BookStack's APP_KEY is the mounted value bookstack-app-key", p)
		}
	}
}

// TestOrgInjectionDocFollowsTheCart: the host file and its index entry exist
// exactly when an app of the cart reads a value; the Job's name follows the
// plan; the legacy tree carries the file as a host file and indexes it.
func TestOrgInjectionDocFollowsTheCart(t *testing.T) {
	g := NewManifestGenerator("clusters/sov/org-tenants")
	hostPath := PerOrgHostAppsDir + "/" + OrgInjectionDoc
	for _, cart := range [][]string{nil, {"uptime-kuma"}, {"vaultwarden", "rocket-chat"}, {"openclaw"}} {
		files, _ := g.GeneratePerOrgAppsTree("acme", "m", cart)
		if _, ok := files[hostPath]; ok {
			t.Errorf("cart %v reads no value but renders %s", cart, hostPath)
		}
		if d := PerOrgHostSecretDocs(cart); d != nil {
			t.Errorf("cart %v reads no value but PerOrgHostSecretDocs = %v", cart, d)
		}
	}
	jobOf := func(cart []string) string {
		files, _ := g.GeneratePerOrgAppsTree("acme", "m", cart)
		body, ok := files[hostPath]
		if !ok {
			t.Fatalf("cart %v renders no %s", cart, hostPath)
		}
		if d := PerOrgHostSecretDocs(cart); !reflect.DeepEqual(d, []string{OrgInjectionDoc}) {
			t.Errorf("cart %v renders %s but PerOrgHostSecretDocs = %v", cart, hostPath, d)
		}
		return sec214JobName(t, sec214Docs(t, hostPath, body))
	}
	wp := jobOf([]string{"wordpress"})
	if again := jobOf([]string{"wordpress"}); again != wp {
		t.Errorf("the birth Job's name is not stable: %s then %s", wp, again)
	}
	if both := jobOf([]string{"wordpress", "umami"}); both != wp {
		t.Errorf("a second app that reads the same value renamed the Job (%s to %s): the plan did not change", wp, both)
	}
	if bs := jobOf([]string{"bookstack"}); bs == wp {
		t.Errorf("BookStack adds the value bookstack-app-key but the Job keeps the name %s: no new Job would write it", wp)
	}
	idx := MergePerOrgHostAppsKustomization("", nil, PerOrgHostSecretDocs([]string{"wordpress"}))
	if !strings.Contains(idx, "\n  - "+OrgInjectionDoc+"\n") {
		t.Errorf("the host-apps index does not list %s:\n%s", OrgInjectionDoc, idx)
	}

	legacy := g.GenerateAll("acme", "m", []string{"wordpress"})
	dir := g.TenantDir("acme")
	if _, ok := legacy[dir+"/"+OrgInjectionDoc]; !ok {
		t.Errorf("the legacy tree has no host file %s/%s", dir, OrgInjectionDoc)
	}
	if !strings.Contains(legacy[dir+"/kustomization.yaml"], "- "+OrgInjectionDoc+"\n") {
		t.Errorf("the legacy host kustomization does not list %s:\n%s", OrgInjectionDoc, legacy[dir+"/kustomization.yaml"])
	}
	if _, ok := legacy[dir+"/apps/"+OrgInjectionDoc]; ok {
		t.Errorf("the legacy tree put %s in apps/, which is applied inside the vCluster", OrgInjectionDoc)
	}
}
