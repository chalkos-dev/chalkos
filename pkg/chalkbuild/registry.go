package chalkbuild

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/clientfile"
	"github.com/chalkos-dev/chalkos/pkg/imagepull"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Registry says how chalkbuild and chalklab reach a registry from the operator's machine. They use
// the credentials and credential helpers of docker's config, and plain HTTP only for a registry on
// this machine or one the flags name. The flags also add a CA and a client certificate. A cluster's
// Mirror and Registry documents are not read, because they describe how the nodes pull.
type Registry struct {
	// CA is a PEM file of the CA certificates that verify the registry. When set, it replaces the
	// system's roots and the cluster CA of the client file.
	CA string
	// ClientFile is an optional client file, as written by chalkctl client new. Its certificate is
	// presented when the registry asks for one. Its cluster CA is trusted in addition to the
	// system's roots, which allows access to a cluster's own registry.
	ClientFile string
	// Insecure are the registries that may be reached over plain HTTP, each as the host and port in
	// its references. A registry on this machine needs no entry. If such a registry has its token
	// service at another host that serves plain HTTP, that host needs an entry of its own. So does a
	// host that serves plain HTTP and to which any registry redirects a download.
	Insecure []string
}

// AddFlags adds --ca, --client-file and --insecure-registry to fs.
func (r *Registry) AddFlags(fs *pflag.FlagSet) {
	fs.StringVar(&r.CA, "ca", "", "PEM file of the CA certificates that verify the registry, in place of the system's roots and the client file's cluster CA")
	fs.StringVar(&r.ClientFile, "client-file", "", "client file, as chalkctl client new writes it, whose certificate is presented to a registry that asks for one and whose cluster CA verifies the registry beside the system's roots")
	fs.StringArrayVar(&r.Insecure, "insecure-registry", nil, "<host:port>, as in the reference, of a registry that may be reached over plain HTTP, which sends the credentials unencrypted; may be repeated")
}

// keychainSource is ociimage.KeychainSource, which also allows plain HTTP to the registries in
// r.Insecure.
func (r Registry) keychainSource(ref string) (ociimage.Source, error) {
	src, err := ociimage.KeychainSource(ref)
	if err != nil {
		return ociimage.Source{}, err
	}
	parsed, err := ociimage.ParseReference(ref)
	if err != nil {
		return ociimage.Source{}, err
	}
	for _, host := range r.Insecure {
		reg, err := name.NewRegistry(host, name.StrictValidation)
		if err != nil {
			return ociimage.Source{}, fmt.Errorf("--insecure-registry %q is no registry host: %w", host, err)
		}
		src.Insecure = src.Insecure || reg.RegistryStr() == parsed.Context().RegistryStr()
		src.PlainHTTPHosts = append(src.PlainHTTPHosts, reg.RegistryStr())
	}
	return src, nil
}

// Source returns the source for ref with r's client certificate and CA. Without a CA in r, the
// registry is verified by the system's roots and the client file's cluster CA.
func (r Registry) Source(ref string) (ociimage.Source, error) {
	src, err := r.keychainSource(ref)
	if err != nil {
		return ociimage.Source{}, err
	}
	if r.ClientFile != "" {
		c, err := clientfile.Read(r.ClientFile)
		if err != nil {
			return ociimage.Source{}, fmt.Errorf("--client-file: %w", err)
		}
		cert, err := c.TLSCertificate()
		if err != nil {
			return ociimage.Source{}, fmt.Errorf("--client-file %s: %w", r.ClientFile, err)
		}
		src.Certificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
		if src.RootCAs, err = withClusterCA(c.ClusterCA); err != nil {
			return ociimage.Source{}, fmt.Errorf("--client-file %s: %w", r.ClientFile, err)
		}
	}
	if r.CA != "" {
		data, err := os.ReadFile(r.CA)
		if err != nil {
			return ociimage.Source{}, fmt.Errorf("--ca: %w", err)
		}
		if src.RootCAs, err = pki.BundlePool(string(data)); err != nil {
			return ociimage.Source{}, fmt.Errorf("--ca %s: %w", r.CA, err)
		}
	}
	return src, nil
}

// RegistryHint returns advice about err, the error of a command with AddFlags' flags, or nothing. A
// registry that plain HTTP was allowed to gets none, because its error has another cause, unless it
// names a further host that plain HTTP is not allowed to.
func RegistryHint(err error) string {
	if errors.Is(err, ociimage.ErrPlainHTTP) {
		return "the registry serves plain HTTP; --insecure-registry <host:port> allows that"
	}
	if refused, ok := errors.AsType[*ociimage.PlainHTTPError](err); ok {
		return fmt.Sprintf("--insecure-registry %s allows plain HTTP to that host, which can send it the credentials unencrypted", refused.Host)
	}
	return ""
}

// withClusterCA returns the system's roots plus the cluster CA bundle of a client file.
func withClusterCA(bundle string) (*x509.CertPool, error) {
	certs, err := pki.ParseBundle(bundle)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	return pool, nil
}

// Sources returns Source's result as a list of one, for fleet.Options.Sources.
func (r Registry) Sources(ref string) ([]ociimage.Source, error) {
	src, err := r.Source(ref)
	if err != nil {
		return nil, err
	}
	return []ociimage.Source{src}, nil
}

// Pull pulls the image ref, given by tag or digest, into dir. If ref is an index, it pulls the image
// for architecture. It writes an image directory with imagepull.Directory, or with layout the
// registry's OCI layout with imagepull.Layout.
func (r Registry) Pull(ctx context.Context, ref, architecture, dir string, layout bool) (imagepull.Pulled, error) {
	src, err := r.Source(ref)
	if err != nil {
		return imagepull.Pulled{}, err
	}
	if layout {
		return imagepull.Layout(ctx, ref, architecture, dir, src)
	}
	return imagepull.Directory(ctx, ref, architecture, dir, src)
}

// Push pushes the image's manifests to ref and returns the root manifest's reference by digest.
func (r Registry) Push(ctx context.Context, ms *ociimage.Manifests, ref string) (string, error) {
	src, err := r.Source(ref)
	if err != nil {
		return "", err
	}
	return ociimage.Push(ctx, ms, ref, src)
}
