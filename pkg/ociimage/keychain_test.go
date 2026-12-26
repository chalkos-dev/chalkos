package ociimage_test

import (
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

// TestKeychainSourceAllowsPlainHTTPToLoopbackAlone checks that a registry on this machine may be
// read over plain HTTP, and every other one, a private address included, over HTTPS only.
func TestKeychainSourceAllowsPlainHTTPToLoopbackAlone(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	for host, want := range map[string]bool{
		"localhost:5000":          true,
		"registry.localhost:5000": true,
		"127.0.0.1":               true,
		"127.0.0.1:5000":          true,
		"[::1]:5000":              true,
		"10.0.0.5:5000":           false,
		"172.16.0.5:5000":         false,
		"192.168.1.10":            false,
		"192.168.1.10:5000":       false,
		"[fd00::11]:5000":         false,
		"localhost.example:5000":  false,
		"registry.lan:5000":       false,
		"ghcr.io":                 false,
	} {
		src, err := ociimage.KeychainSource(host + "/lab/node-metal:v1")
		if err != nil {
			t.Fatal(err)
		}
		if src.Insecure != want {
			t.Errorf("%s: plain HTTP allowed = %v, want %v", host, src.Insecure, want)
		}
	}
}
