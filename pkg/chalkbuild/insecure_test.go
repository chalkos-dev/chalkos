package chalkbuild

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// TestPlainHTTPToAPrivateAddressOnlyWhenAsked checks that the commands send the credentials to a
// registry at a private address over plain HTTP only if --insecure-registry names its host and
// port, and that their error advises the flag otherwise. --ca and --client-file do not allow it.
func TestPlainHTTPToAPrivateAddressOnlyWhenAsked(t *testing.T) {
	host, credentials := ocitest.PrivateRegistry(t)
	dir := t.TempDir()
	_, caFile, clientFile := ocitest.ClusterCAFiles(t, dir)
	layout := filepath.Join(dir, "oci")
	ocitest.Layout(t, builtImage(t), layout)
	ref := host + "/example/test-metal:v1"
	insecure := []string{"--insecure-registry", host}

	// allowed runs the command with the flag, which must succeed, and returns its stdout.
	allowed := func(command string, args ...string) string {
		t.Helper()
		status, stdout, stderr := run(append(append([]string{command}, insecure...), args...)...)
		if status != 0 {
			t.Fatalf("%s with the flag = %d, stderr %q", command, status, stderr)
		}
		return stdout
	}
	// refused runs the command, which must fail with the advice and send no credentials.
	refused := func(t *testing.T, args ...string) {
		t.Helper()
		credentials.Store(0)
		status, _, stderr := run(args...)
		if status != 1 || !strings.Contains(stderr, "--insecure-registry <host:port>") {
			t.Errorf("%s = %d, stderr %q; want advice to pass --insecure-registry", args[0], status, stderr)
		}
		if strings.Contains(stderr, "Registry of the host") {
			t.Errorf("%s: stderr %q advises a Registry document, which chalkbuild does not read", args[0], stderr)
		}
		if n := credentials.Load(); n != 0 {
			t.Errorf("%s sent the credentials over plain HTTP in %d requests", args[0], n)
		}
	}

	for name, flags := range map[string][]string{
		"no flags":              nil,
		"a CA":                  {"--ca", caFile},
		"a client file":         {"--client-file", clientFile},
		"the host without port": {"--insecure-registry", "192.168.1.10"},
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, append(append([]string{"push"}, flags...), layout, ref)...)
		})
	}

	pinned := strings.TrimSpace(allowed("push", layout, ref))
	images := filepath.Join(dir, "images")
	refused(t, "copy", "--to", images, pinned)
	allowed("copy", "--to", images, pinned)
	// A reference below another registry must not have a port. The directory finds it by its digest.
	portless := strings.Replace(pinned, host, "ghcr.io", 1)
	refused(t, "copy", "--from", images, "--to", host, portless)
	allowed("copy", "--from", images, "--to", host, portless)
	refused(t, "pull", ref, filepath.Join(dir, "pulled"))
	allowed("pull", ref, filepath.Join(dir, "pulled"))
	refused(t, "index", host+"/example/test-metal:all", pinned)
	allowed("index", host+"/example/test-metal:all", pinned)
}

// TestPlainHTTPToAnotherHostOnlyWhenAsked checks that a registry named by --insecure-registry does not
// open plain HTTP to the other hosts it names. Its token service, which gets the credentials, and
// the host it redirects a download to each need the flag too, and the error names the host.
func TestPlainHTTPToAnotherHostOnlyWhenAsked(t *testing.T) {
	const tokenHost, blobHost = "auth.example:8080", "blobs.example"
	var credentials, blobs atomic.Int64
	tokens := ocitest.RegistryWith(t, func(w http.ResponseWriter, r *http.Request) bool {
		if _, _, ok := r.BasicAuth(); ok {
			credentials.Add(1)
		}
		io.WriteString(w, `{"token": "t0ken"}`)
		return true
	})
	backend := ocitest.RegistryWith(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Host == blobHost:
			blobs.Add(1)
		case r.Header.Get("Authorization") != "Bearer t0ken":
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+tokenHost+`/token",service="ocitest"`)
			w.WriteHeader(http.StatusUnauthorized)
			return true
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/"):
			http.Redirect(w, r, "http://"+blobHost+r.URL.Path, http.StatusTemporaryRedirect)
			return true
		}
		return false
	})
	const host = "registry.example:5000"
	ocitest.Reroute(t, map[string]string{host: backend, tokenHost: tokens, blobHost + ":80": backend})
	ocitest.DockerLogin(t, host, "ci-bot", "s3cret")
	dir := t.TempDir()
	layout := filepath.Join(dir, "oci")
	ocitest.Layout(t, builtImage(t), layout)
	ref := host + "/example/test-metal:v1"

	// refused runs the command, which must fail with the advice to name blocked.
	refused := func(blocked string, args ...string) {
		t.Helper()
		status, _, stderr := run(args...)
		if status != 1 || !strings.Contains(stderr, "plain HTTP to it is refused") || !strings.Contains(stderr, "--insecure-registry "+blocked+" allows") {
			t.Errorf("%s = %d, stderr %q; want advice to pass --insecure-registry %s", args[0], status, stderr, blocked)
		}
	}
	refused(tokenHost, "push", "--insecure-registry", host, layout, ref)
	if n := credentials.Load(); n != 0 {
		t.Errorf("the token service got the credentials over plain HTTP in %d requests", n)
	}
	both := []string{"--insecure-registry", host, "--insecure-registry", tokenHost}
	if status, _, stderr := run(append(append([]string{"push"}, both...), layout, ref)...); status != 0 || credentials.Load() == 0 {
		t.Fatalf("push with the token service = %d, stderr %q; the token service got the credentials %d times", status, stderr, credentials.Load())
	}

	pull := append(append([]string{"pull"}, both...), ref, filepath.Join(dir, "pulled"))
	refused(blobHost, pull...)
	if n := blobs.Load(); n != 0 {
		t.Errorf("%d downloads followed the redirect", n)
	}
	// The port 80 may be left out or written.
	if status, _, stderr := run(append(pull, "--insecure-registry", blobHost+":80")...); status != 0 || blobs.Load() == 0 {
		t.Errorf("pull with the redirect's host = %d, stderr %q; %d downloads", status, stderr, blobs.Load())
	}
}

// TestInsecureRegistryNamesHostAndPort checks that an entry of Insecure allows plain HTTP to the
// references with the same host and port alone, and that an entry with a scheme is refused.
func TestInsecureRegistryNamesHostAndPort(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	reg := Registry{Insecure: []string{"registry.lan:5000", "192.168.1.10"}}
	for host, want := range map[string]bool{
		"registry.lan:5000": true,
		"192.168.1.10":      true,
		"registry.lan":      false,
		"192.168.1.10:5000": false,
		"ghcr.io":           false,
	} {
		src, err := reg.Source(host + "/example/test-metal:v1")
		if err != nil {
			t.Fatal(err)
		}
		if src.Insecure != want {
			t.Errorf("%s: plain HTTP allowed = %v, want %v", host, src.Insecure, want)
		}
	}
	reg = Registry{Insecure: []string{"http://registry.lan:5000"}}
	if _, err := reg.Source("registry.lan:5000/example/test-metal:v1"); err == nil || !strings.Contains(err.Error(), `--insecure-registry "http://registry.lan:5000" is no registry host`) {
		t.Errorf("Source = %v, want an error naming the flag", err)
	}
}

// TestNoAdviceToAllowPlainHTTP checks that the error does not advise plain HTTP where it does not
// help: for an HTTPS registry whose certificate does not verify, and for a registry that was already
// reached over plain HTTP and refused the request.
func TestNoAdviceToAllowPlainHTTP(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	unverified, _, _ := ocitest.TLSRegistry(t, ocitest.CA(t), ocitest.Registry(t))
	forbidden := ocitest.RegistryWith(t, func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	private := func(host string) func(*testing.T) string {
		return func(t *testing.T) string { return ocitest.PrivateAddress(t, host) }
	}
	for name, tc := range map[string]struct {
		host  func(*testing.T) string
		flags []string
		want  string
	}{
		"an unverified certificate": {private(unverified), nil, "x509: "},
		"allowed to another host":   {private(unverified), []string{"--insecure-registry", "blobs.example"}, "x509: "},
		"allowed by the flag":       {private(forbidden), []string{"--insecure-registry", "192.168.1.10:5000"}, "403 Forbidden"},
		"allowed on this machine":   {func(*testing.T) string { return forbidden }, nil, "403 Forbidden"},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"pull"}, tc.flags...)
			status, _, stderr := run(append(args, tc.host(t)+"/example/test-metal:v1", filepath.Join(t.TempDir(), "pulled"))...)
			if status != 1 || !strings.Contains(stderr, tc.want) {
				t.Errorf("pull = %d, stderr %q; want %q", status, stderr, tc.want)
			}
			if strings.Contains(stderr, "--insecure-registry") || strings.Contains(stderr, "insecure: true") {
				t.Errorf("stderr %q advises plain HTTP", stderr)
			}
		})
	}
}
