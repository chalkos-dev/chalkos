// Package expr has the CEL environment of the expressions in an image's declarations of materials,
// and checks these expressions. An image's build runs the check. The SDK evaluates the expressions
// in the same environment when it cuts a node's materials.
package expr

import (
	"fmt"
	"maps"
	"slices"

	"cel.dev/cel-go/cel"

	"github.com/chalkos-dev/chalkos/pkg/materials"
)

// stringList is the type of a leaf's dnsNames and ipAddresses.
var stringList = cel.ListType(cel.StringType)

// Env returns the CEL environment for the expressions of shares and leaves. node has the node's
// name and static addresses. role is true for each of the node's roles, and for coordinator when
// the node is a coordinator. It is false for any other role the expression mentions.
func Env() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("node", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("role", cel.MapType(cel.StringType, cel.BoolType)),
	)
}

// Check compiles the expressions of d's shares and leaves and checks the types of their results. It
// returns all problems. Each starts with the option path of its expression, as in
// "chalkos.secrets.leaves.server.dnsNames: …". An expression whose type is only known when it is
// evaluated passes, as does a list whose elements have such a type.
func Check(d *materials.Declarations) ([]string, error) {
	env, err := Env()
	if err != nil {
		return nil, err
	}
	var problems []string
	check := func(path, expr string, want *cel.Type) {
		if problem := problemOf(env, expr, want); problem != "" {
			problems = append(problems, "chalkos.secrets."+path+": "+problem)
		}
	}
	for i, share := range d.Shares {
		check(fmt.Sprintf("shares[%d].to", i), share.To, cel.BoolType)
	}
	for _, name := range slices.Sorted(maps.Keys(d.Leaves)) {
		leaf := d.Leaves[name]
		check("leaves."+name+".subject.commonName", leaf.Subject.CommonName, cel.StringType)
		// A leaf may have no DNS names and no IP addresses.
		if leaf.DNSNames != "" {
			check("leaves."+name+".dnsNames", leaf.DNSNames, stringList)
		}
		if leaf.IPAddresses != "" {
			check("leaves."+name+".ipAddresses", leaf.IPAddresses, stringList)
		}
	}
	return problems, nil
}

// problemOf compiles expr, whose result must have the type want. It returns the problem, or "" if
// there is none.
func problemOf(env *cel.Env, expr string, want *cel.Type) string {
	checked, iss := env.Compile(expr)
	if iss.Err() != nil {
		return iss.Err().Error()
	}
	out := checked.OutputType()
	if out.IsExactType(want) || out.IsExactType(cel.DynType) ||
		want == stringList && out.IsExactType(cel.ListType(cel.DynType)) {
		return ""
	}
	return fmt.Sprintf("gives %s; it must give %s", out, want)
}
