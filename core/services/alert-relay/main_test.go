package main

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadConfigBuildsTheSourceFromTheSovereignAndTheRegion(t *testing.T) {
	c, err := loadConfig(env(map[string]string{"SOVEREIGN_FQDN": "t1.omani.works", "REGION_ID": "region-b"}))
	if err != nil {
		t.Fatal(err)
	}
	want := config{listenAddr: ":8080", natsURL: "nats://nats-jetstream.nats-system.svc.cluster.local:4222",
		source: "alert-relay/t1.omani.works/region-b", region: "region-b", publishTimeout: 5 * time.Second}
	if c != want {
		t.Errorf("loadConfig = %+v\nwant %+v", c, want)
	}
	c, err = loadConfig(env(map[string]string{"SOVEREIGN_FQDN": "t1.omani.works", "REGION_ID": "a",
		"LISTEN_ADDR": ":9000", "NATS_URL": "nats://bus:4222", "PUBLISH_TIMEOUT": "250ms"}))
	if err != nil || c.listenAddr != ":9000" || c.natsURL != "nats://bus:4222" || c.publishTimeout != 250*time.Millisecond {
		t.Errorf("loadConfig with every variable set = %+v, %v", c, err)
	}
}

func TestLoadConfigNamesTheVariableThatIsMissingOrWrong(t *testing.T) {
	for _, c := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{"REGION_ID": "a"}, "SOVEREIGN_FQDN"},
		{map[string]string{"SOVEREIGN_FQDN": " ", "REGION_ID": "a"}, "SOVEREIGN_FQDN"},
		{map[string]string{"SOVEREIGN_FQDN": "x/y", "REGION_ID": "a"}, "SOVEREIGN_FQDN"},
		{map[string]string{"SOVEREIGN_FQDN": "t1.omani.works"}, "REGION_ID"},
		{map[string]string{"SOVEREIGN_FQDN": "t1.omani.works", "REGION_ID": "a/b"}, "REGION_ID"},
		{map[string]string{"SOVEREIGN_FQDN": "t1.omani.works", "REGION_ID": "a", "PUBLISH_TIMEOUT": "soon"}, "PUBLISH_TIMEOUT"},
		{map[string]string{"SOVEREIGN_FQDN": "t1.omani.works", "REGION_ID": "a", "PUBLISH_TIMEOUT": "-1s"}, "PUBLISH_TIMEOUT"},
	} {
		if _, err := loadConfig(env(c.vars)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("loadConfig(%v) = %v, want an error naming %s", c.vars, err, c.want)
		}
	}
}
