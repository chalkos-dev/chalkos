package expr_test

import (
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/materials/expr"
)

// declarations returns declarations with a leaf server and a share that holds it. The expressions
// are those of the arguments.
func declarations(to, commonName, dnsNames, ipAddresses string) *materials.Declarations {
	return &materials.Declarations{
		Leaves: map[string]materials.LeafSpec{"server": {
			From: "ca", Subject: materials.Subject{CommonName: commonName}, DNSNames: dnsNames, IPAddresses: ipAddresses,
		}},
		Shares: []materials.Share{{To: to, Leaves: []string{"server"}}},
	}
}

func TestCheckAccepts(t *testing.T) {
	for name, d := range map[string]*materials.Declarations{
		"typed expressions":        declarations("role.voter && !role.coordinator", "'node:' + node.name", "['a.example', 'b.example']", "['192.0.2.1']"),
		"an unknown type":          declarations("node.addresses.size() > 0", "node.name", "node.addresses", "node.addresses"),
		"a list of unknown types":  declarations("true", "node.name", "[node.name]", "[node.name, '192.0.2.1']"),
		"empty lists":              declarations("true", "node.name", "[]", "[]"),
		"a list or an empty one":   declarations("true", "node.name", "role.voter ? ['a.example'] : []", "role.voter ? node.addresses : []"),
		"no dnsNames, ipAddresses": declarations("true", "node.name", "", ""),
		"no declarations":          {},
	} {
		if problems, err := expr.Check(d); err != nil || len(problems) > 0 {
			t.Errorf("%s: %q, %v", name, problems, err)
		}
	}
}

func TestCheckRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		declarations *materials.Declarations
		want         string
	}{
		"a syntax error":            {declarations("role.voter &&", "node.name", "", ""), "chalkos.secrets.shares[0].to: ERROR: <input>:1:14: Syntax error"},
		"an unknown variable":       {declarations("true", "nod.name", "", ""), "chalkos.secrets.leaves.server.subject.commonName: ERROR: <input>:1:1: undeclared reference to 'nod'"},
		"an unknown function":       {declarations("true", "node.name", "names(node)", ""), "chalkos.secrets.leaves.server.dnsNames: ERROR: <input>:1:6: undeclared reference to 'names'"},
		"to of a string":            {declarations("'voter'", "node.name", "", ""), "chalkos.secrets.shares[0].to: gives string; it must give bool"},
		"commonName of a role":      {declarations("true", "role.voter", "", ""), "chalkos.secrets.leaves.server.subject.commonName: gives bool; it must give string"},
		"dnsNames of a string":      {declarations("true", "node.name", "'a.example'", ""), "chalkos.secrets.leaves.server.dnsNames: gives string; it must give list(string)"},
		"ipAddresses of int values": {declarations("true", "node.name", "", "[1, 2]"), "chalkos.secrets.leaves.server.ipAddresses: gives list(int); it must give list(string)"},
	} {
		problems, err := expr.Check(tc.declarations)
		if err != nil || len(problems) != 1 || !strings.HasPrefix(problems[0], tc.want) {
			t.Errorf("%s: %q, %v, want one that starts with %q", name, problems, err, tc.want)
		}
	}
}

// Check returns the problems of all expressions, the shares in order and then the leaves by name.
func TestCheckReturnsEveryProblem(t *testing.T) {
	d := declarations("1", "2", "3", "4")
	d.Shares = append(d.Shares, materials.Share{To: "true"}, materials.Share{To: "rol.voter"})
	d.Leaves["client"] = materials.LeafSpec{Subject: materials.Subject{CommonName: "5"}}
	problems, err := expr.Check(d)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"shares[0].to", "shares[2].to", "leaves.client.subject.commonName",
		"leaves.server.subject.commonName", "leaves.server.dnsNames", "leaves.server.ipAddresses"}
	if len(problems) != len(want) {
		t.Fatalf("%d problems, want %d: %q", len(problems), len(want), problems)
	}
	for i, path := range want {
		if !strings.HasPrefix(problems[i], "chalkos.secrets."+path+": ") {
			t.Errorf("problem %d = %q, want one of %s", i, problems[i], path)
		}
	}
}
