package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/namescan"
)

// nodeImageDir is the image capture module of the AWS pack: its build
// machine's user data is kept by the cloud with the machine, so it may carry
// neither word, plain or encoded.
const nodeImageDir = "infra/providers/aws/node-image"

// genericBuiltPrefix is a sample of the address the build machine writes its
// built mark under.
const genericBuiltPrefix = "https://content-0a1b2c3d.s3.me-central-1.amazonaws.com/built/v1.2.3/"

// renderBuildUserData renders the module's build-user-data.tftpl as
// templatefile does, with generic values: the template has no directive and
// four interpolations, and any other left over fails the test.
func renderBuildUserData(t *testing.T, builtPrefix string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(repo, nodeImageDir, "build-user-data.tftpl")))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer(
		"${content_sha256}", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"${content_url}", "https://content-0a1b2c3d.s3.me-central-1.amazonaws.com/node-content/v1.2.3/content.tar.gz"+
			"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=ASIAQX7EXAMPLE2KQ4ZT%2F20261222%2Fme-central-1%2Fs3%2Faws4_request"+
			"&X-Amz-Date=20261222T101500Z&X-Amz-Expires=3600&X-Amz-SignedHeaders=host"+
			"&X-Amz-Signature=5f1c2e7b9a0d4c3e8f6a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e4f5a6",
		"${content_version}", "v1.2.3",
		"${built_url_prefix}", builtPrefix,
	).Replace(string(b))
	if strings.Contains(text, "${") || strings.Contains(text, "%{") {
		t.Fatalf("the build user data has an interpolation or a directive the test does not render:\n%s", text)
	}
	return text
}

// The build machine's user data names neither word, plain or inside an encoded
// value (namescan decodes before it searches), and each name planted into it is
// found: a plain line, a base64 file and an unpadded value inside the path of
// the built mark's address.
func TestTheBuildUserDataOfTheNodeImageNamesNoProductOrCompanyWord(t *testing.T) {
	doc := renderBuildUserData(t, genericBuiltPrefix)
	if !strings.Contains(doc, "write_files:\n") {
		t.Fatal("the build user data has no write_files to plant a file into")
	}
	if found := namescan.Occurrences(doc); len(found) != 0 {
		t.Errorf("the build user data of the node image: %v", found)
	}
	file := func(entry string) string {
		return strings.Replace(doc, "write_files:\n", "write_files:\n  - path: /etc/planted\n"+entry, 1)
	}
	planted := map[string]string{
		"plain, in a file": file("    content: owner: OpenOva\n"),
		"base64 of a file": file("    encoding: b64\n    content: " + base64.StdEncoding.EncodeToString([]byte("name: catalyst\n")) + "\n"),
		"unpadded, in the path of the built mark's address": renderBuildUserData(t,
			strings.Replace(genericBuiltPrefix, "/built/", "/built/"+base64.RawStdEncoding.EncodeToString([]byte("openova"))+"/", 1)),
	}
	for name, p := range planted {
		if p == doc {
			t.Fatalf("%s: nothing planted", name)
		}
		if found := namescan.Occurrences(p); len(found) == 0 {
			t.Errorf("a name planted %s is not found", name)
		}
	}
}
