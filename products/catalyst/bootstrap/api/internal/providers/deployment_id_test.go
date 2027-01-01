package providers

import "testing"

func TestCheckDeploymentID(t *testing.T) {
	for id, whole := range map[string]bool{
		"0a1b2c3d4e5f6071": true, "": false, " ": false, "0a1b2c3d": false, "0a1b2c3d4e5f607": false,
		"0a1b2c3d4e5f607*": false, "0a1b2c3d 4e5f6071": false, "0a1b2c3d/4e5f6071": false, "0A1B2C3D4E5F6071": false,
	} {
		if err := CheckDeploymentID(id); (err == nil) != whole {
			t.Errorf("%q: %v, want whole %t", id, err, whole)
		}
	}
}
