package releasesync

import "testing"

func mustVersion(t *testing.T, s string) version {
	t.Helper()
	v, err := parseVersion(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCompare(t *testing.T) {
	// Each version is lower than the next one.
	order := []string{"0.0.1", "0.0.2", "0.0.9", "0.0.10", "0.1.0", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta",
		"1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.10.0", "10.0.0", "123456789012345678901.0.0"}
	for i := range order {
		for j := range order {
			want := compareInts(i, j)
			if got := mustVersion(t, order[i]).compare(mustVersion(t, order[j])); got != want {
				t.Fatalf("compare(%s, %s) = %d, want %d", order[i], order[j], got, want)
			}
		}
	}
	if c := mustVersion(t, "1.0.0+build.7").compare(mustVersion(t, "1.0.0")); c != 0 {
		t.Fatalf("a build is not ordered: %d", c)
	}
	for _, bad := range []string{"", "1.0", "v1.0.0", "01.0.0", "1.0.0-", "1.0.0-a..b", "20261201T101500Z-1a2b3c4", "1.0.0 "} {
		if _, err := parseVersion(bad); err == nil {
			t.Fatalf("%q parsed", bad)
		}
	}
}

func TestInRange(t *testing.T) {
	for _, tc := range []struct {
		r, v string
		in   bool
	}{
		{">=0.0.1 <0.0.2", "0.0.1", true},
		{">=0.0.1 <0.0.2", "0.0.2", false},
		{">=0.0.1 <0.0.2", "0.0.0", false},
		{"0.0.1", "0.0.1", true},
		{"0.0.1", "0.0.2", false},
		{"=0.0.1", "0.0.1", true},
		{">0.0.1", "0.0.1", false},
		{">0.0.1", "0.0.2", true},
		{"<=0.0.1", "0.0.1", true},
		{"<=0.0.1", "0.0.2", false},
		{"<0.1.0", "0.1.0-rc.1", true},
		{"", "0.0.1", false},
		{">=0.0.1  <0.0.2", "0.0.1", false},
		{"~0.0.1", "0.0.1", false},
		{">=x", "0.0.1", false},
	} {
		if got := inRange(tc.r, mustVersion(t, tc.v)); got != tc.in {
			t.Fatalf("inRange(%q, %s) = %v", tc.r, tc.v, got)
		}
	}
}

func TestKubeVersion(t *testing.T) {
	for _, tc := range []struct {
		s    string
		want [3]string
	}{{"v1.31.4", [3]string{"1", "31", "4"}}, {"v1.31.4+k3s1", [3]string{"1", "31", "4"}}} {
		got, err := kubeVersion(tc.s)
		if err != nil || got != tc.want {
			t.Fatalf("kubeVersion(%q) = %v %v", tc.s, got, err)
		}
	}
	for _, bad := range []string{"", "1.31.4", "v1.31", "v1.31.4-rc.1", "+k3s1"} {
		if _, err := kubeVersion(bad); err == nil {
			t.Fatalf("%q parsed", bad)
		}
	}
	a, _ := kubeVersion("v1.9.0")
	b, _ := kubeVersion("v1.10.0")
	if compareKube(a, b) != -1 || compareKube(b, a) != 1 || compareKube(a, a) != 0 {
		t.Fatal("v1.9.0 is below v1.10.0")
	}
}
