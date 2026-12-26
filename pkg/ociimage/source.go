package ociimage

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/chalkos-dev/chalkos/pkg/config"
)

// retryBackoff controls how often and after what delay a fetch is retried after a temporary error
// or a 429 or 5xx answer, before the source is skipped. It is go-containerregistry's default.
var retryBackoff = remote.Backoff{Duration: time.Second, Factor: 3, Jitter: 0.1, Steps: 3}

// Source is a place from which a Pull fetches an image, and how to access it.
type Source struct {
	// Endpoint is the http:// or https:// URL of a mirror's endpoint. Empty means the registry in
	// the reference. The URL has a path if the registry API is not at /v2. A path with a v2 segment
	// is the root of the API as written, as with containerd's override_path. Any other path is a
	// prefix, with the API at <path>/v2. config.EndpointRoot applies these rules.
	Endpoint string
	// Auth authenticates to the source. Use authn.Anonymous to pull without credentials.
	Auth authn.Authenticator
	// Insecure allows plain HTTP. Without it, the registry in the reference is only contacted over
	// HTTPS, and an http:// endpoint is refused. In a source of KeychainSource, it allows plain HTTP
	// to the registry itself, but to no other host. If the registry is on this machine, it allows
	// plain HTTP to every port of this machine.
	Insecure bool
	// PlainHTTPHosts are the hosts, each with its port unless that is 80, that a source of
	// KeychainSource may contact over plain HTTP, whether Insecure is set or not. The registry can
	// send a client to them, for example to download a layer. A registry that is itself reached over
	// plain HTTP can also name one as its token service, which receives the credentials.
	PlainHTTPHosts []string
	// RootCAs verify the source's certificate. If nil, the system's roots are used.
	RootCAs *x509.CertPool
	// Certificate returns the certificate to present if the source asks for one. If nil, none is
	// presented.
	Certificate func(*tls.CertificateRequestInfo) (*tls.Certificate, error)

	// keychain is set in a source of KeychainSource. No Registry document applies to it, so
	// keychainHTTP decides about plain HTTP.
	keychain bool
}

// source is a Source prepared for fetching: the reference on its host, its puller, and the puller's
// options, which a push uses too.
type source struct {
	name   string
	ref    name.Reference
	puller *remote.Puller
	opts   []remote.Option
}

// newSource prepares s for fetching the image ref. For an endpoint, this is the same repository and
// tag or digest on the endpoint's host, below its API root.
func newSource(ref name.Reference, s Source) (source, error) {
	host, root, override := ref.Context().RegistryStr(), "/v2", false
	https := !s.Insecure
	label := "the registry " + host
	if s.Endpoint != "" {
		u, err := url.Parse(s.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return source{}, fmt.Errorf("the mirror %q is no http:// or https:// URL", s.Endpoint)
		}
		if u.Scheme == "http" && !s.Insecure {
			return source{}, fmt.Errorf("the mirror %s is plain HTTP; set insecure: true in the Registry of %s to allow it", s.Endpoint, u.Host)
		}
		host, https, label = u.Host, u.Scheme == "https", "the mirror "+s.Endpoint
		root, override = config.EndpointRoot(u.Path)
	}
	opts := []name.Option{name.StrictValidation}
	if !https {
		opts = append(opts, name.Insecure)
	}
	sep := ":"
	if _, ok := ref.(name.Digest); ok {
		sep = "@"
	}
	d, err := name.ParseReference(host+"/"+ref.Context().RepositoryStr()+sep+ref.Identifier(), opts...)
	if err != nil {
		return source{}, fmt.Errorf("%s: %w", label, err)
	}
	t := remote.DefaultTransport
	if s.RootCAs != nil || s.Certificate != nil {
		// Use a separate transport with the HTTP/2 settings and timeouts of the default one. A
		// source that needs neither setting shares the default transport and its connections.
		tr := remote.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: s.RootCAs, GetClientCertificate: s.Certificate}
		t = tr
	}
	if root != "/v2" {
		t = rooted{next: t, host: host, root: root, override: override}
	}
	if s.keychain {
		t = keychainHTTP{next: t, registry: host, insecure: !https, hosts: s.PlainHTTPHosts}
	} else if https {
		t = httpsOnly{next: t}
	}
	ropts := []remote.Option{remote.WithAuth(s.Auth), remote.WithTransport(t), remote.WithRetryBackoff(retryBackoff)}
	pl, err := remote.NewPuller(ropts...)
	if err != nil {
		return source{}, err
	}
	return source{name: label, ref: d, puller: pl, opts: ropts}, nil
}

// rooted moves requests to host's registry API from /v2 to root, for a mirror endpoint with a path.
// The API version check, /v2 and /v2/, is moved too if root ends in /v2. If override is set, root
// is a namespace of repositories, where a registry has no version check. The check then stays at
// the host's own /v2/. Other requests, such as to a token service, do not change.
type rooted struct {
	next       http.RoundTripper
	host, root string
	override   bool
}

func (t rooted) RoundTrip(r *http.Request) (*http.Response, error) {
	p := r.URL.Path
	check := p == "/v2" || p == "/v2/"
	if strings.EqualFold(r.URL.Host, t.host) && (check && !t.override || !check && strings.HasPrefix(p, "/v2/")) {
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = t.root+strings.TrimPrefix(p, "/v2"), ""
	}
	return t.next.RoundTrip(r)
}

// passable reports whether err means that a source cannot serve the image, so that the next source
// is tried. As in containerd, this is the case if the source could not be reached, if the
// connection failed before a response, or if it answered 401, 403, 404, 429 or 5xx. It is also the
// case if a source has a runnable image but not its chalkos referrer, like a pull-through cache
// that does not proxy referrers.
func passable(err error) bool {
	if errors.Is(err, ErrNoReferrer) {
		return true
	}
	if te, ok := errors.AsType[*transport.Error](err); ok {
		c := te.StatusCode
		return c == http.StatusUnauthorized || c == http.StatusForbidden || c == http.StatusNotFound ||
			c == http.StatusTooManyRequests || c >= http.StatusInternalServerError
	}
	// If a request got no response, the HTTP client wraps the error in a url.Error. The cause can
	// be a connection closed before or during the TLS handshake, a timeout, or a plain HTTP answer
	// to HTTPS. A body that is cut short is not a url.Error and fails the pull.
	if ue, ok := errors.AsType[*url.Error](err); ok && (ue.Timeout() || errors.Is(ue.Err, io.EOF) || errors.Is(ue.Err, io.ErrUnexpectedEOF)) {
		return true
	}
	var op *net.OpError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var alert tls.AlertError
	return errors.As(err, &op) || errors.As(err, &dns) || errors.As(err, &cert) || errors.As(err, &alert) ||
		errors.Is(err, http.ErrSchemeMismatch)
}

// after returns err, the error of the last source tried, extended with the sources skipped before
// it and why.
func after(err error, passed []string) error {
	if len(passed) == 0 {
		return err
	}
	return fmt.Errorf("%w, after %s", err, strings.Join(passed, "; "))
}

// passedOver describes a skipped source for after: its name and its error. The error is cut to 512
// bytes, because a source may answer with any text.
func passedOver(s source, err error) string {
	msg := err.Error()
	if len(msg) > 512 {
		msg = strings.ToValidUTF8(msg[:512], "") + "…"
	}
	return s.name + ": " + msg
}

// httpsOnly refuses every request that is not over HTTPS. It is needed because go-containerregistry
// also tries plain HTTP for a loopback or private registry host, and follows redirects to any
// scheme.
type httpsOnly struct{ next http.RoundTripper }

func (t httpsOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return nil, fmt.Errorf("plain HTTP to %s is refused: set insecure: true in the Registry of the host to allow it", r.URL.Host)
	}
	return t.next.RoundTrip(r)
}

// ErrPlainHTTP means that the registry of a KeychainSource answered an HTTPS request in plain HTTP,
// and that the source may only reach it over HTTPS. It wraps http.ErrSchemeMismatch and has its
// text. Another server that the registry names, such as its token service, gives
// http.ErrSchemeMismatch alone, because plain HTTP to the registry would not help there.
var ErrPlainHTTP = fmt.Errorf("%w", http.ErrSchemeMismatch)

// PlainHTTPError refuses a request over plain HTTP to Host, to which the registry of a
// KeychainSource sent the client.
type PlainHTTPError struct {
	Host string
}

func (e *PlainHTTPError) Error() string {
	return fmt.Sprintf("the registry names %s, and plain HTTP to it is refused", e.Host)
}

// keychainHTTP refuses plain HTTP to every host that is neither in hosts nor, if insecure is set,
// registry, the host of the registry or its mirror. go-containerregistry also tries plain HTTP for a loopback or private registry host.
// A registry can also name another host as its token service or in a redirect, and
// go-containerregistry would send the credentials to that token service over plain HTTP too. If
// insecure is set and the registry is on this machine, so may be the other hosts it names.
type keychainHTTP struct {
	next     http.RoundTripper
	registry string
	insecure bool
	hosts    []string
}

func (t keychainHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	toRegistry := strings.EqualFold(r.URL.Host, t.registry)
	allowed := t.insecure && (sameHTTPHost(r.URL.Host, t.registry) || loopback(t.registry) && loopback(r.URL.Host)) ||
		slices.ContainsFunc(t.hosts, func(host string) bool { return sameHTTPHost(r.URL.Host, host) })
	if r.URL.Scheme != "https" && !allowed {
		if toRegistry {
			return nil, fmt.Errorf("plain HTTP to %s is refused", r.URL.Host)
		}
		return nil, &PlainHTTPError{Host: r.URL.Host}
	}
	resp, err := t.next.RoundTrip(r)
	// http.Client recognizes a plain HTTP answer in the same way, but only after this returns.
	if re, ok := err.(tls.RecordHeaderError); ok && string(re.RecordHeader[:]) == "HTTP/" && toRegistry && !t.insecure {
		return nil, ErrPlainHTTP
	}
	return resp, err
}

// sameHTTPHost reports whether a and b are the same host and port in http:// URLs, where a missing
// port is 80.
func sameHTTPHost(a, b string) bool {
	withoutPort80 := func(host string) string { return strings.TrimSuffix(strings.ToLower(host), ":80") }
	return withoutPort80(a) == withoutPort80(b)
}
