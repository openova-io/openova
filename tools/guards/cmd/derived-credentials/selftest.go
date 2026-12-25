package main

import (
	"bytes"
	"fmt"
	"io"
	"strings"
)

const (
	chartFile  = "name: fixture\nversion: 0.1.0\n"
	inA        = "platform/a/chart/"
	inB        = "products/b/chart/"
	allowed    = inA + "templates/_h.tpl"
	allowedSrc = "{{- $seed := printf \"%s\" .Release.Name -}}\n{{- $seed | sha256sum -}}\n"
)

// aCase is one tree: files of the chart products/b on top of the base tree.
type aCase struct {
	label string
	files map[string]string
}

func one(body string) map[string]string { return map[string]string{"x.yaml": body} }

// twenty lines of configuration without a credential word.
var twenty = strings.Repeat("# a line about something else\n", 20)

// passes are sums that name an object, however near a credential word stands.
var passes = []aCase{
	{"the sum over a mount class spec in the name of the class, a file named password above it", map[string]string{
		"_files.tpl": `{{- define "b.classSpec" -}}
provider: openbao
parameters:
  objects: |
{{- range .objects }}
    - objectName: {{ .file | quote }}
      secretKey: {{ .key | quote }}
{{- end }}
{{- end }}
{{- define "b.files" -}}
{{- $out := list }}
{{- $out = append $out (dict "name" "db" "objects" (list (dict "key" "password" "file" "password"))) }}
{{- range $out }}
{{- $_ := set . "class" (printf "%s-%s-%s" $.root.Release.Name .name (include "b.classSpec" (dict "root" $.root "objects" .objects) | sha256sum | trunc 10)) }}
{{- end }}
{{- toJson $out }}
{{- end }}
`,
		"class.yaml": `{{- range include "b.files" (dict "root" $) | fromJsonArray }}
---
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ .class }}
spec:
  {{- include "b.classSpec" (dict "root" $ "objects" .objects) | nindent 2 }}
{{- end }}
`,
		"deploy.yaml": `apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      volumes:
        {{- range include "b.files" (dict "root" $) | fromJsonArray }}
        - name: secret-{{ .name }}
          csi:
            driver: secrets-store.csi.k8s.io
            volumeAttributes:
              secretProviderClass: {{ .class }}
        {{- end }}
`,
	}},
	{"a Job named by the sum of its pod template, the credential words near", map[string]string{
		"_pod.tpl": "{{- define \"b.pod\" -}}\ncontainers:\n  - name: x\n    volumeMounts:\n      - name: token\n        mountPath: /etc/password\n{{- end }}\n",
		"job.yaml": `{{- /* the token and the password are files */}}
{{- $pod := include "b.pod" . }}
apiVersion: batch/v1
kind: Job
metadata:
  # the secret token and its password
  name: {{ printf "check-%s" ($pod | sha256sum | trunc 10) }}
spec:
  template:
    {{- $pod | nindent 4 }}
`}},
	{"a sum in a label, a selector, an annotation and a claim name", one(`kind: Deployment
metadata:
  labels: {secret-hash: {{ .Values.secret | sha256sum | trunc 8 | quote }}}
  annotations:
    example.org/password-config: {{ .Values.password | sha256sum }}
spec:
  template:
    spec:
      volumes:
        - name: token
          persistentVolumeClaim:
            claimName: token-{{ .Values.token | sha256sum | trunc 8 }}
`)},
	{"a sum in a checksum annotation called after a secret", one(annotated + "    checksum/secret: {{ .Values.a | sha256sum }}\n")},
	{"a class name with a sum in an annotation", one("{{- $v := .Release.Name | sha256sum }}\n" + annotated + "    example.org/class: x-{{ $v }}\n")},
	{"a sum that is only compared", one("kind: ConfigMap\ndata:\n  {{- if eq (sha256sum .Values.password) .Values.passwordSum }}\n  a: b\n  {{- end }}\n")},
}

// annotated is an object up to its annotations.
const annotated = "apiVersion: v1\nkind: Pod\nmetadata:\n  name: x\n  annotations:\n"

// fails are sums that become, or may become, a credential.
var fails = []aCase{
	{"sha256sum on its own credential line", map[string]string{"n.yaml": "password: {{ .Values.p | sha256sum }}\n"}},
	{"sha256sum four lines below a credential word", map[string]string{"m.yaml": "salt: x\n1\n2\n3\nv: {{ .Values.v | sha256sum }}\n"}},
	{"a derived password whose credential word is 20 lines away", one("{{- $v := printf \"%s-x\" .Release.Name | sha256sum | trunc 24 }}\n" + twenty +
		"kind: Secret\nstringData:\n  # the login\n  value: {{ $v }}\n")},
	{"a derived password through a named template", map[string]string{
		"_h.tpl": "{{- define \"b.value\" -}}\n{{- printf \"%s\" .Release.Name | sha256sum | trunc 24 -}}\n{{- end }}\n",
		"s.yaml": "kind: Secret\ndata:\n  login: {{ include \"b.value\" . | b64enc | quote }}\n"}},
	{"a derived password through a dict, toJson and fromJson", map[string]string{
		"_h.tpl": "{{- define \"b.all\" -}}\n{{- $d := dict \"name\" \"x\" }}\n{{- $_ := set $d \"pw\" (sha256sum .Release.Name) }}\n{{- toJson $d }}\n{{- end }}\n",
		"s.yaml": "kind: Secret\nmetadata:\n  name: {{ (include \"b.all\" . | fromJson).name }}\nstringData:\n  login: {{ (include \"b.all\" . | fromJson).pw }}\n"}},
	{"a value used as a name and as a password", one("{{- $v := .Release.Name | sha256sum }}\nkind: Secret\nmetadata:\n  name: x-{{ $v }}\nstringData:\n  login: {{ $v }}\n")},
	{"a derived environment value", one("kind: Pod\nspec:\n  containers:\n    - name: x\n      env:\n        - name: LOGIN\n          value: {{ sha256sum .Release.Name }}\n")},
	{"a derived argument", one("kind: Pod\nspec:\n  containers:\n    - name: x\n      args: [\"--login\", {{ sha256sum .Release.Name | quote }}]\n")},
	{"a derived value in the content of a file", one("kind: X\nspec:\n  file: |\n    login = {{ sha256sum .Release.Name }}\n")},
	{"a derived value in the values of a HelmRelease", one("kind: HelmRelease\nspec:\n  values:\n    auth:\n      name: {{ sha256sum .Release.Name }}\n")},
	{"a derived value in a named template that no file includes", map[string]string{
		"_h.tpl": "{{- define \"b.value\" -}}\n{{- sha256sum .Release.Name -}}\n{{- end }}\n"}},
	{"a derived password through a file included by its path", map[string]string{
		"a.yaml": "kind: ConfigMap\nmetadata:\n  name: {{ sha256sum .Release.Name }}\n",
		"s.yaml": "kind: Secret\nstringData:\n  login: {{ (include (print .Template.BasePath \"/a.yaml\") . | fromYaml).metadata.name }}\n"}},
	{"a derived password of one document of an included file", map[string]string{
		"a.yaml": "kind: ConfigMap\nmetadata:\n  name: {{ sha256sum .Release.Name }}\n---\nkind: Pod\n",
		"s.yaml": "kind: Secret\nstringData:\n{{- range splitList \"\\n---\" (include (print $.Template.BasePath \"/a.yaml\") $) }}\n  login: {{ (fromYaml .).metadata.name }}\n{{- end }}\n"}},
	{"a derived password through a template with a name built at run time", map[string]string{
		"_h.tpl": "{{- define \"b.value\" -}}\n{{- include \"b.inner\" . -}}\n{{- end }}\n{{- define \"b.inner\" -}}\n{{- sha256sum .Release.Name -}}\n{{- end }}\n",
		"s.yaml": "kind: Secret\nstringData:\n  login: {{ include (printf \"b.%s\" .Values.which) . }}\n"}},
	{"a derived value in a script near a credential word", one("kind: X\nspec:\n  file: |\n    PASSWORD=$(echo x | sha256sum)\n")},
	{"a derived annotation whose key ends in a credential word", one(annotated + "    example.org/password: {{ .Release.Name | sha256sum }}\n")},
	{"a derived annotation with such a key, through a variable", one("{{- $v := .Release.Name | sha256sum }}\n" + annotated + "    example.org/password: {{ $v }}\n")},
	{"a derived annotation with such a key in quotes", one(annotated + "    \"example.org/api-token\": {{ .Release.Name | sha256sum | quote }}\n")},
	{"a derived annotation whose key the template prints", one(annotated + "    {{ \"example.org/password\" }}: {{ .Release.Name | sha256sum }}\n")},
	{"a derived value in the block text of an annotation", one(annotated + "    example.org/snippet: |\n      proxy_set_header X-Token {{ .Release.Name | sha256sum }};\n")},
	{"a derived value called name under a printed parent key", one("kind: Secret\n{{ \"stringData\" }}:\n  name: {{ .Release.Name | sha256sum }}\n")},
	{"a sum in a template that does not parse", one("kind: X\nname: {{ sha256sum .Release.Name }\n")},
}

// base is the tree at its allow-list, with the look-alikes that are no finding.
func base(extra map[string]string) map[string]string {
	files := map[string]string{
		inA + "Chart.yaml":           chartFile,
		inA + "templates/d.yaml":     "checksum/secret: {{ include \"x\" . | sha256sum }}\n",
		inA + "templates/far.yaml":   "token: x\n1\n2\n3\n4\nv: {{ .Values.v | sha256sum }}\n",
		allowed:                      allowedSrc,
		baseline:                     allowed + ":1\n",
		inB + "Chart.yaml":           chartFile,
		inB + "charts/up/Chart.yaml": chartFile,
		inB + "charts/up/templates/vendored.yaml": "password: {{ .Values.p | sha256sum }}\n",
	}
	for p, s := range extra {
		files[inB+"templates/"+p] = s
	}
	return files
}

// selfTest proves on fixtures that each rule can fail.
func selfTest(w io.Writer) int {
	failed := 0
	expect := func(label string, ok bool, detail string) {
		if ok {
			say(w, "  ok   %s", label)
			return
		}
		failed++
		say(w, "  FAIL %s\n       %s", label, strings.ReplaceAll(detail, "\n", "\n       "))
	}
	judged := func(files map[string]string) (int, string) {
		var out bytes.Buffer
		code, err := check(files, &out)
		if err != nil {
			return code, err.Error()
		}
		return code, out.String()
	}
	found := findings(base(nil))
	expect("the allowed file is found once and no look-alike is counted",
		len(found) == 1 && len(found[allowed]) == 1, fmt.Sprintf("found: %v", found))
	folder := inA + "templates"
	expect("--count and --list select by path",
		total(selectPath(found, folder)) == 1 && total(selectPath(found, folder+"x")) == 0 && total(selectPath(found, ".")) == 1,
		fmt.Sprintf("found: %v", found))
	code, out := judged(base(nil))
	expect("the tree at its allow-list passes", code == 0 && !strings.Contains(out, "LOWER"), out)
	files := base(nil)
	files[allowed] += "password: {{ .Values.p | sha256sum }}\n"
	code, out = judged(files)
	expect("a rise of an allowed file fails", code == 1, out)
	files = base(nil)
	delete(files, allowed)
	code, out = judged(files)
	expect("a removed finding passes and asks to delete its line",
		code == 0 && strings.Contains(out, "LOWER "+baseline+": delete the line '"+allowed+":1'"), out)
	files = base(nil)
	files[baseline] = allowed + ":x\n"
	code, out = judged(files)
	expect("a malformed allow-list line is a setup error", code == 2, out)
	for _, c := range passes {
		code, out = judged(base(c.files))
		expect("passes: "+c.label, code == 0, out)
	}
	for _, c := range fails {
		code, out = judged(base(c.files))
		expect("fails on "+c.label, code == 1, out)
	}
	if failed > 0 {
		say(w, "SELF-TEST FAILED: %s (%d case(s))", guard, failed)
		return 1
	}
	say(w, "OK %s: self-test passed; fixtures only, no cluster was contacted.", guard)
	return 0
}
