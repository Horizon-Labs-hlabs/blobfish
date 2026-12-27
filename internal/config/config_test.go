package config

import "testing"

// 1<<32 would become uid 0 (root) when converted to uint32.
func TestAppIDRange(t *testing.T) {
	for v, ok := range map[string]bool{"10001": true, "4294967296": false, "-1": false} {
		t.Setenv("BLOBFISH_APP_UID", v)
		if _, err := Load(); (err == nil) != ok {
			t.Errorf("uid %s: err = %v", v, err)
		}
	}
}
