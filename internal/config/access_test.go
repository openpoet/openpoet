package config

import "testing"

func TestAccessDev(t *testing.T) {
	for _, tc := range []struct {
		flag, host string
		port       int
		want       bool
	}{
		{"", "localhost", 8080, false}, {"true", "localhost", 8080, false}, {"1", "0.0.0.0", 8080, false}, {"1", "127.0.0.1", 8082, false}, {"1", "127.0.0.1", 8080, true},
	} {
		t.Setenv("OPENPOET_ACCESS_DEV", tc.flag)
		if AccessDev(tc.host, tc.port) != tc.want {
			t.Fatal("incorrect development gate")
		}
	}
}
