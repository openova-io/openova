package main

import (
	"io"
	"testing"
)

func TestParse(t *testing.T) {
	o, err := parse([]string{"--caller", "system:serviceaccount:guacamole:access-controller"}, io.Discard)
	if err != nil || o.addr != ":8090" || o.chrome != "/usr/lib/chromium/chromium" || o.bindingDir != "/bindings/recordings" {
		t.Fatalf("the defaults: %+v %v", o, err)
	}
	for _, args := range [][]string{
		{},
		{"--caller", "system:serviceaccount:guacamole"},
		{"--caller", "system:serviceaccount::access-controller"},
		{"--caller", "system:serviceaccount:guacamole:"},
		{"--caller", "user:serviceaccount:guacamole:access-controller"},
		{"--caller", "system:node:guacamole:access-controller"},
		{"--caller", "system:serviceaccount:guacamole:access-controller", "--chrome", ""},
		{"--caller", "system:serviceaccount:guacamole:access-controller", "--recording-binding-dir", ""},
		{"--caller", "system:serviceaccount:guacamole:access-controller", "--address", ""},
		{"--unknown"},
	} {
		if _, err := parse(args, io.Discard); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}
