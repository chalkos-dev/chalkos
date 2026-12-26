package daemon

import (
	"path/filepath"
	"strings"
	"testing"
)

// chalkd materials check prints every problem of the declarations' expressions with the path of its
// option. Declarations without problems pass, and a file that is no secrets.json fails.
func TestMaterialsCheck(t *testing.T) {
	declarations := func(to, dnsNames string) string {
		return `{"apiVersion": "secrets.chalkos.dev/v1alpha1", "flavor": "acmedb",
			"materials": {"ca": {"type": "x509-ca", "subject": {"commonName": "acmedb"}, "algorithm": "ecdsa-p256", "lifetime": "10y"}},
			"leaves": {"server": {"from": "ca", "subject": {"commonName": "node.name"}, "dnsNames": "` + dnsNames + `", "usages": ["server"], "lifetime": "90d"}},
			"shares": [{"to": "` + to + `", "leaves": ["server"]}]}`
	}
	for name, tc := range map[string]struct {
		content string
		status  int
		want    []string
	}{
		"no problem":      {declarations("role.voter", "[node.name]"), 0, nil},
		"a wrong type":    {declarations("true", "node.name == 'db-1'"), 1, []string{"chalkos.secrets.leaves.server.dnsNames: gives bool; it must give list(string)\n"}},
		"a typo":          {declarations("rol.voter", "[nodename]"), 1, []string{"chalkos.secrets.shares[0].to: ERROR: <input>:1:1: undeclared reference to 'rol'", "\nchalkos.secrets.leaves.server.dnsNames: ERROR: <input>:1:2: undeclared reference to 'nodename'"}},
		"no declarations": {`{"apiVersion": "secrets.chalkos.dev/v2"}`, 1, []string{"secrets.json is secrets.chalkos.dev/v2; this chalkos reads secrets.chalkos.dev/v1alpha1"}},
	} {
		path := filepath.Join(t.TempDir(), "secrets.json")
		writeFile(t, path, tc.content)
		status, _, errOut := runChalkd(t, "", "materials", "check", path)
		if status != tc.status || status == 0 && errOut != "" {
			t.Errorf("%s: exit %d, want %d: %s", name, status, tc.status, errOut)
		}
		for _, want := range tc.want {
			if !strings.Contains(errOut, want) {
				t.Errorf("%s: %q lacks %q", name, errOut, want)
			}
		}
	}
}
