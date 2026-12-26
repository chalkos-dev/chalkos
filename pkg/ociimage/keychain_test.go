package ociimage_test

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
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

// TestErrPlainHTTPIsTheRegistrysAlone checks that an HTTPS registry whose token service answers in
// plain HTTP does not give ErrPlainHTTP. Plain HTTP to the registry would not help there.
func TestErrPlainHTTPIsTheRegistrysAlone(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	const tokenHost = "auth.example:8443"
	backend := ocitest.RegistryWith(t, func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+tokenHost+`/token",service="ocitest"`)
		w.WriteHeader(http.StatusUnauthorized)
		return true
	})
	ocitest.Reroute(t, map[string]string{tokenHost: backend})
	ca := ocitest.CA(t)
	host, pool, _ := ocitest.TLSRegistry(t, ca, backend)
	client := ocitest.ClientCertificate(t, ca)

	read := func(host string) error {
		src, err := ociimage.KeychainSource(host + "/lab/node-metal:v1")
		if err != nil {
			t.Fatal(err)
		}
		src.Insecure, src.RootCAs = false, pool
		src.Certificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return client, nil }
		_, err = ociimage.Read(t.Context(), host+"/lab/node-metal:v1", []ociimage.Source{src})
		return err
	}
	if err := read(host); !errors.Is(err, http.ErrSchemeMismatch) || errors.Is(err, ociimage.ErrPlainHTTP) {
		t.Errorf("with a token service that serves plain HTTP: %v, want http.ErrSchemeMismatch without ErrPlainHTTP", err)
	}
	if err := read(backend); !errors.Is(err, ociimage.ErrPlainHTTP) {
		t.Errorf("a registry that serves plain HTTP: %v, want ErrPlainHTTP", err)
	}
}

// TestPlainHTTPOnThisMachine checks that a registry on this machine may name a token service on
// another port of this machine over plain HTTP, but not one on another host.
func TestPlainHTTPOnThisMachine(t *testing.T) {
	const otherHost = "auth.example:8080"
	var asked atomic.Int64
	tokens := ocitest.RegistryWith(t, func(w http.ResponseWriter, _ *http.Request) bool {
		asked.Add(1)
		io.WriteString(w, `{"token": "t0ken"}`)
		return true
	})
	ocitest.Reroute(t, map[string]string{otherHost: tokens})
	_, port, err := net.SplitHostPort(tokens)
	if err != nil {
		t.Fatal(err)
	}
	for tokenHost, allowed := range map[string]bool{"localhost:" + port: true, otherHost: false} {
		t.Run(tokenHost, func(t *testing.T) {
			host := ocitest.RegistryWith(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Header.Get("Authorization") == "Bearer t0ken" {
					return false
				}
				w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+tokenHost+`/token",service="ocitest"`)
				w.WriteHeader(http.StatusUnauthorized)
				return true
			})
			ocitest.DockerLogin(t, host, "ci-bot", "s3cret")
			asked.Store(0)
			_, err := ociimage.Read(t.Context(), host+"/lab/node-metal:v1", nil)
			refused, _ := errors.AsType[*ociimage.PlainHTTPError](err)
			if allowed && (refused != nil || asked.Load() == 0) {
				t.Errorf("Read = %v after %d requests to the token service, want it asked", err, asked.Load())
			}
			if !allowed && (refused == nil || refused.Host != otherHost || asked.Load() != 0) {
				t.Errorf("Read = %v after %d requests to the token service, want plain HTTP to it refused", err, asked.Load())
			}
		})
	}
}
