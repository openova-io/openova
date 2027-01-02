// Command cloud-tenant-check reads a cloud account against an installation
// document of contract C2 and names each thing an installation would not find
// there: a zone, the machine image, a machine type, a quota. It reads only.
//
//	cloud-tenant-check -providers <providers directory> [-region <code>] <installation document>
//
// Standard input is a JSON object with the credentials under the names the
// provider's pack uses, for example {"access_key":"","secret_key":"",
// "project_id":""}. They are taken from nowhere else and are cut out of every
// line that is printed. -region names the region of the document to read; it
// can be left out when the document has one.
//
// Standard output has one line for each thing: "there", "missing" or
// "not read", and what it is. What the cloud did not tell is not taken for
// there.
//
// Exit codes: 0 everything was read and is there; 1 something is missing or was
// not read; 2 usage error, a file that cannot be read, or a document or
// credentials that the check cannot begin with.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	checkLimit = 10 * time.Minute
	maxInput   = 1 << 20
)

// checkerOf is the check of a pack. A variable only so a test can stand in.
var checkerOf = providers.As[providers.TenantChecker]

const usage = "usage: cloud-tenant-check -providers <providers directory> [-region <code>] <installation document>, the credentials as JSON on standard input"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cloud-tenant-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("providers", "", "the providers directory (infra/providers of this repository)")
	region := fs.String("region", "", "the region of the document to read")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	// json names the kind of a fault and no value, except for a wrong character.
	creds := map[string]string{}
	if err := json.NewDecoder(io.LimitReader(stdin, maxInput)).Decode(&creds); err != nil {
		_, _ = fmt.Fprintln(stderr, "cloud-tenant-check: standard input is not a JSON object of credentials")
		return 2
	}
	given := values(creds)
	report, err := check(*dir, *region, fs.Arg(0), creds)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "cloud-tenant-check: %s\n", redact(err.Error(), given))
		return 2
	}
	for _, part := range []struct {
		word  string
		lines []string
	}{{"there", report.Found}, {"missing", report.Missing}, {"not read", report.Unread}} {
		for _, line := range part.lines {
			if _, err := fmt.Fprintf(stdout, "%-9s %s\n", part.word, redact(line, given)); err != nil {
				return 2
			}
		}
	}
	if !report.Complete() {
		return 1
	}
	return 0
}

func check(dir, region, file string, creds map[string]string) (providers.TenantReport, error) {
	none := providers.TenantReport{}
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return none, err
	}
	profile, err := cloudprofile.CheckInstallation(dir, data)
	if err != nil {
		return none, err
	}
	if fe := provisioner.RefuseCloudCallKeys(creds); fe != nil {
		return none, errors.New(fe.Field + " comes from the installation document, not from standard input")
	}
	if region != "" {
		creds["region"] = region
	}
	if err := provisioner.StampCloudCall(creds, profile); err != nil {
		return none, err
	}
	pack := cloudprofile.PackName(profile)
	checker, ok, err := checkerOf(pack)
	if err != nil {
		return none, err
	}
	if !ok {
		return none, fmt.Errorf("the pack %q has no check of an account", pack)
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkLimit)
	defer cancel()
	return checker.CheckTenant(ctx, profile, providers.ProviderCreds{Raw: creds})
}

// values are the values of creds but the region, the longest first, so that a
// value inside another is not left half cut.
func values(creds map[string]string) []string {
	var out []string
	for k, v := range creds {
		if v != "" && k != "region" {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// redact cuts the values out of a line.
func redact(line string, values []string) string {
	for _, v := range values {
		line = strings.ReplaceAll(line, v, "[redacted]")
	}
	return line
}
