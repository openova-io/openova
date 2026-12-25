package bootstrapkit

// The disk classes slot 55d gives the AWS chart. An audit of 22 December
// found them with reclaimPolicy Retain, justified as "as the first cloud's
// class does", while the first cloud's default class has been Delete since
// #4350 (Retain there leaked a billed volume for every deleted claim). On AWS
// the same held: a wiped installation left every volume behind, still billed.

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

// The two files the test reads, each one constant path from this package's
// directory, which is the working directory go test gives a test.
const (
	adcHuaweiValues = "../../../platform/huawei-evs-csi/chart/values.yaml"
	adcSlotFile     = "../../../" + ppKit + "/55d-bp-aws-ebs-csi.yaml"
)

// TestAWSDiskClassReclaimsLikeTheFirstCloud: every class slot 55d asks the
// chart for deletes its volume with its claim, as the first cloud's class does.
func TestAWSDiskClassReclaimsLikeTheFirstCloud(t *testing.T) {
	b, err := os.ReadFile(adcHuaweiValues)
	if err != nil {
		t.Fatal(err)
	}
	var huawei struct {
		CatalystStorageClasses []struct {
			Name          string `yaml:"name"`
			ReclaimPolicy string `yaml:"reclaimPolicy"`
		} `yaml:"catalystStorageClasses"`
	}
	if err := yaml.Unmarshal(b, &huawei); err != nil || len(huawei.CatalystStorageClasses) == 0 {
		t.Fatalf("the first cloud's chart values name no disk class (%v)", err)
	}
	want := huawei.CatalystStorageClasses[0].ReclaimPolicy
	if want != "Delete" {
		t.Fatalf("the first cloud's class %s reclaims with %q, want Delete (#4350)", huawei.CatalystStorageClasses[0].Name, want)
	}
	slot, err := os.ReadFile(adcSlotFile)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := ppDocs([]byte(pgwSubstitute(string(slot), map[string]string{"SOVEREIGN_CNPG_STORAGE_CLASS": "gp3"})))
	if err != nil {
		t.Fatal(err)
	}
	classes := 0
	for _, d := range docs {
		if d["kind"] != "HelmRelease" {
			continue
		}
		list, _ := ppGet(d, "spec", "values", "catalystStorageClasses").([]any)
		for _, c := range list {
			class, _ := c.(map[string]any)
			classes++
			if got := class["reclaimPolicy"]; got != want {
				t.Errorf("55d asks for the class %v with reclaimPolicy %v, want %s as the first cloud's class: a deleted claim leaves a volume AWS bills", class["name"], got, want)
			}
		}
	}
	if classes == 0 {
		t.Fatal("55d asks the chart for no disk class: the test lost what it holds")
	}
}
