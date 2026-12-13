// Helpers for the certificates chalkd reports in Status.

package chalkd

import (
	"crypto/x509"
	"os"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// certificateStatus describes a certificate with its fingerprint and, when known, its issuer's.
func certificateStatus(name string, cert, issuer *x509.Certificate, problem string) *nodev1.CertificateStatus {
	st := &nodev1.CertificateStatus{
		Name: name, NotAfter: timestamppb.New(cert.NotAfter), Problem: problem, Fingerprint: pki.Fingerprint(cert.Raw),
		NotBefore: timestamppb.New(cert.NotBefore), IssuedAt: timestamppb.New(pki.IssuedAt(cert)),
	}
	if issuer != nil {
		st.Issuer = pki.Fingerprint(issuer.Raw)
	}
	return st
}

// issuerIn returns the certificate of cas that signed cert; nil when none did.
func issuerIn(cert *x509.Certificate, cas []*x509.Certificate) *x509.Certificate {
	for _, ca := range cas {
		if cert.CheckSignatureFrom(ca) == nil {
			return ca
		}
	}
	return nil
}

// leafProblem warns once less than a third of a certificate's lifetime remains, when it is due
// for renewal.
func leafProblem(cert *x509.Certificate, now time.Time) string {
	return materialLeafProblem(cert, nil, materials.LeafSpec{}, now)
}

// materialLeafProblem warns once a leaf of the spec is due, when a delivery issues it anew:
// renewBefore before it expires, or in the last third of its lifetime without renewBefore. A due
// leaf whose issuer expires no later names it: a leaf issued from it lasts no longer.
func materialLeafProblem(cert, issuer *x509.Certificate, spec materials.LeafSpec, now time.Time) string {
	var problem string
	switch {
	case !now.Before(cert.NotAfter):
		return "expired"
	case now.Before(spec.RenewAt(cert.NotBefore, cert.NotAfter)):
		return ""
	case spec.RenewBefore != "":
		problem = "less than " + spec.RenewBefore + " of its lifetime remains"
	default:
		problem = "less than a third of its lifetime remains"
	}
	if issuer != nil && !issuer.NotAfter.After(cert.NotAfter) {
		name := issuer.Subject.CommonName
		if name == "" {
			name = pki.Fingerprint(issuer.Raw)[:16]
		}
		problem += "; its CA " + name + " expires no later"
	}
	return problem
}

// caProblem warns when a CA has less than warning left.
func caProblem(cert *x509.Certificate, now time.Time, warning time.Duration) string {
	switch {
	case !now.Before(cert.NotAfter):
		return "expired " + cert.NotAfter.UTC().Format(time.DateOnly)
	case cert.NotAfter.Sub(now) < warning:
		return "expires " + cert.NotAfter.UTC().Format(time.DateOnly)
	}
	return ""
}

// readPEMCertificate reads the first certificate of a PEM file, such as one that holds its
// key too.
func readPEMCertificate(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return pki.FirstCertificate(data)
}
