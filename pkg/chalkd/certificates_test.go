package chalkd

import (
	"crypto/x509"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

func TestCertificateProblems(t *testing.T) {
	now := time.Now()
	cert := func(from, until time.Duration) *x509.Certificate {
		return &x509.Certificate{NotBefore: now.Add(from), NotAfter: now.Add(until)}
	}
	ca := cert(-time.Hour, 20*24*time.Hour)
	ca.Subject.CommonName = "lab-store"
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{"leaf early", leafProblem(cert(-time.Hour, 300*24*time.Hour), now), ""},
		{"leaf in its last third", leafProblem(cert(-250*24*time.Hour, 100*24*time.Hour), now), "less than a third of its lifetime remains"},
		{"leaf expired", leafProblem(cert(-400*24*time.Hour, -time.Hour), now), "expired"},
		{"leaf before renewBefore", materialLeafProblem(cert(-90*24*time.Hour, 40*24*time.Hour), nil, materials.LeafSpec{RenewBefore: "30d"}, now), ""},
		{"leaf within renewBefore", materialLeafProblem(cert(-time.Hour, 20*24*time.Hour), nil, materials.LeafSpec{RenewBefore: "30d"}, now), "less than 30d of its lifetime remains"},
		{"leaf expired with renewBefore", materialLeafProblem(cert(-90*24*time.Hour, -time.Hour), nil, materials.LeafSpec{RenewBefore: "30d"}, now), "expired"},
		{"leaf its CA caps", materialLeafProblem(cert(-300*24*time.Hour, 20*24*time.Hour), ca, materials.LeafSpec{}, now), "less than a third of its lifetime remains; its CA lab-store expires no later"},
		{"leaf its CA outlasts", materialLeafProblem(cert(-300*24*time.Hour, 20*24*time.Hour), cert(-time.Hour, 2*pki.CAWarning), materials.LeafSpec{}, now), "less than a third of its lifetime remains"},
		{"CA with years left", caProblem(cert(0, 2*pki.CAWarning), now, pki.CAWarning), ""},
		{"CA within its warning", caProblem(cert(0, pki.CAWarning-time.Hour), now, pki.CAWarning), "expires " + now.Add(pki.CAWarning-time.Hour).UTC().Format(time.DateOnly)},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}
