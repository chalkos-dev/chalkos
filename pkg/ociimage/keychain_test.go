package ociimage_test

import (
	"cmp"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote"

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

// TestPlainHTTPHostOfAnHTTPSRegistry checks that PlainHTTPHosts allows plain HTTP to a host to which
// an HTTPS registry redirects a download, without allowing it to the registry itself.
func TestPlainHTTPHostOfAnHTTPSRegistry(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	const blobHost = "blobs.example:8080"
	var downloads atomic.Int64
	backend := ocitest.RegistryWith(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Host == blobHost {
			downloads.Add(1)
		} else if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			http.Redirect(w, r, "http://"+blobHost+r.URL.Path, http.StatusTemporaryRedirect)
			return true
		}
		return false
	})
	ocitest.PushManifests(t, ocitest.DiskImage(t), backend+"/lab/node-metal:v1")
	ca := ocitest.CA(t)
	host, pool, _ := ocitest.TLSRegistry(t, ca, backend)
	client := ocitest.ClientCertificate(t, ca)
	ocitest.Reroute(t, map[string]string{blobHost: backend})

	read := func(host string, plainHTTPHosts ...string) error {
		src, err := ociimage.KeychainSource(host + "/lab/node-metal:v1")
		if err != nil {
			t.Fatal(err)
		}
		src.Insecure, src.PlainHTTPHosts, src.RootCAs = false, plainHTTPHosts, pool
		src.Certificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return client, nil }
		downloads.Store(0)
		_, err = ociimage.Read(t.Context(), host+"/lab/node-metal:v1", []ociimage.Source{src})
		return err
	}
	err := read(host)
	if refused, ok := errors.AsType[*ociimage.PlainHTTPError](err); !ok || refused.Host != blobHost || downloads.Load() != 0 {
		t.Errorf("Read = %v after %d downloads over plain HTTP, want plain HTTP to %s refused", err, downloads.Load(), blobHost)
	}
	if err := read(host, blobHost); err != nil || downloads.Load() == 0 {
		t.Errorf("Read = %v after %d downloads over plain HTTP, want them from %s", err, downloads.Load(), blobHost)
	}
	if err := read(backend, blobHost); !errors.Is(err, ociimage.ErrPlainHTTP) || downloads.Load() != 0 {
		t.Errorf("a registry that serves plain HTTP: Read = %v after %d downloads, want ErrPlainHTTP", err, downloads.Load())
	}
}

// TestPlainHTTPToPort80OfAnHTTPSRegistry checks that an HTTPS registry's own host at port 80 counts as
// another host, which the error names and PlainHTTPHosts allows.
func TestPlainHTTPToPort80OfAnHTTPSRegistry(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	const host = "registry.example"
	backend := ocitest.Registry(t)
	ocitest.PushManifests(t, ocitest.DiskImage(t), backend+"/lab/node-metal:v1")
	transport := remote.DefaultTransport
	t.Cleanup(func() { remote.DefaultTransport = transport })
	remote.DefaultTransport = roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme == "https" && strings.Contains(r.URL.Path, "/blobs/") {
			header := http.Header{"Location": {"http://" + host + ":80" + r.URL.Path}}
			return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: header, Body: http.NoBody, Request: r}, nil
		}
		toBackend := r.Clone(r.Context())
		toBackend.URL.Scheme, toBackend.URL.Host = "http", backend
		resp, err := transport.RoundTrip(toBackend)
		if resp != nil {
			resp.Request = r
		}
		return resp, err
	})
	src, err := ociimage.KeychainSource(host + "/lab/node-metal:v1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ociimage.Read(t.Context(), host+"/lab/node-metal:v1", []ociimage.Source{src})
	if refused, ok := errors.AsType[*ociimage.PlainHTTPError](err); !ok || refused.Host != host+":80" {
		t.Errorf("Read = %v, want plain HTTP to %s:80 refused", err, host)
	}
	src.PlainHTTPHosts = []string{host + ":80"}
	if _, err = ociimage.Read(t.Context(), host+"/lab/node-metal:v1", []ociimage.Source{src}); err != nil {
		t.Errorf("Read with the port 80 allowed: %v", err)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestHTTPSMirrorOfARegistryOnThisMachine checks that a mirror with an https:// endpoint is only
// reached over HTTPS, although the registry it mirrors may be reached over plain HTTP.
func TestHTTPSMirrorOfARegistryOnThisMachine(t *testing.T) {
	const registry = "localhost:5000"
	mirror, credentials := ocitest.PrivateRegistry(t)
	ocitest.DockerLogin(t, registry, "ci-bot", "s3cret")
	src, err := ociimage.KeychainSource(registry + "/lab/node-metal:v1")
	if err != nil {
		t.Fatal(err)
	}
	src.Endpoint = "https://" + mirror
	if _, err := ociimage.Read(t.Context(), registry+"/lab/node-metal:v1", []ociimage.Source{src}); !errors.Is(err, ociimage.ErrPlainHTTP) || credentials.Load() != 0 {
		t.Errorf("Read = %v after %d requests with credentials, want plain HTTP to the mirror refused", err, credentials.Load())
	}
}

// TestPlainHTTPOnThisMachine checks that a registry on this machine may name a token service on
// another port of this machine over plain HTTP, but not one on another host. A registry on another
// host may not name one on this machine, even if plain HTTP is allowed to the registry.
func TestPlainHTTPOnThisMachine(t *testing.T) {
	const otherHost, otherRegistry = "auth.example:8080", "registry.example:5000"
	var asked atomic.Int64
	tokens := ocitest.RegistryWith(t, func(w http.ResponseWriter, _ *http.Request) bool {
		asked.Add(1)
		io.WriteString(w, `{"token": "t0ken"}`)
		return true
	})
	_, port, err := net.SplitHostPort(tokens)
	if err != nil {
		t.Fatal(err)
	}
	localHost := "localhost:" + port
	for name, tc := range map[string]struct {
		registry, tokenHost string
		allowed             bool
	}{
		"both on this machine":               {"", localHost, true},
		"the token service on another host":  {"", otherHost, false},
		"the registry alone on another host": {otherRegistry, localHost, false},
	} {
		t.Run(name, func(t *testing.T) {
			backend := ocitest.RegistryWith(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Header.Get("Authorization") == "Bearer t0ken" {
					return false
				}
				w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+tc.tokenHost+`/token",service="ocitest"`)
				w.WriteHeader(http.StatusUnauthorized)
				return true
			})
			ocitest.Reroute(t, map[string]string{otherHost: tokens, otherRegistry: backend})
			host := cmp.Or(tc.registry, backend)
			ocitest.DockerLogin(t, host, "ci-bot", "s3cret")
			src, err := ociimage.KeychainSource(host + "/lab/node-metal:v1")
			if err != nil {
				t.Fatal(err)
			}
			src.Insecure = true
			asked.Store(0)
			_, err = ociimage.Read(t.Context(), host+"/lab/node-metal:v1", []ociimage.Source{src})
			refused, _ := errors.AsType[*ociimage.PlainHTTPError](err)
			if tc.allowed && (refused != nil || asked.Load() == 0) {
				t.Errorf("Read = %v after %d requests to the token service, want it asked", err, asked.Load())
			}
			if !tc.allowed && (refused == nil || refused.Host != tc.tokenHost || asked.Load() != 0) {
				t.Errorf("Read = %v after %d requests to the token service, want plain HTTP to it refused", err, asked.Load())
			}
		})
	}
}
