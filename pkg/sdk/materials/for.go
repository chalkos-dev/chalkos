package materials

import (
	"crypto/x509"
	"maps"
	"slices"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// For is the cut of the node of the cluster of s with the documents: its role as the first flavor of
// flavors with roles declares it, else as the roles of the image's descriptor, compiled, declare
// it (no role without either), its static addresses, then Cut. Nil, without an error, for an image
// that declares nothing.
func For(flavors sdkflavor.Set, descriptor *orchestration.Compiled, s clustersecrets.Secrets, d *materials.Declarations, node string, docs []config.Document, now time.Time) (*nodev1.Materials, error) {
	if d == nil {
		return nil, nil
	}
	n := Node{Name: node, Addresses: config.StaticAddresses(docs)}
	if roles := sdkflavor.Hooks[sdkflavor.Roles](flavors); len(roles) > 0 {
		var err error
		if n.Role, err = roles[0].DeclaredRole(oneNode{cluster: s.Cluster, node: node, docs: docs}, node); err != nil {
			return nil, err
		}
	} else if descriptor != nil {
		n.Role = DescriptorRole(descriptor, node, docs)
	}
	return Cut(s, d, n, now)
}

// DescriptorRole is the role of the node with the documents as the descriptor's roles declare it,
// with its flags at their defaults: the names of the roles it holds, and coordinator among them
// when it is one.
func DescriptorRole(descriptor *orchestration.Compiled, node string, docs []config.Document) sdkflavor.Role {
	declared := descriptor.DeclaredRoles(orchestration.DeclaredNode(descriptor.Bundle.Descriptor.Flavor, node, docs))
	var r sdkflavor.Role
	for _, name := range slices.Sorted(maps.Keys(declared)) {
		if declared[name] == true {
			r.Names = append(r.Names, name)
			r.Coordinator = r.Coordinator || name == "coordinator"
		}
	}
	return r
}

// oneNode is the cluster of a node as far as its own documents tell.
type oneNode struct {
	cluster, node string
	docs          []config.Document
}

func (o oneNode) Name() string                                { return o.cluster }
func (o oneNode) Partial() bool                               { return false }
func (o oneNode) NodeNames() []string                         { return []string{o.node} }
func (o oneNode) Documents(string) ([]config.Document, error) { return o.docs, nil }

// Held reports whether the node's materials, as its status gives them, are those the cut gives:
// the same cluster, the same digest of every material but leaves, and every leaf present. Leaves
// are issued afresh with each cut, so their digests never match. A node that holds no materials
// holds a cut that gives it none.
func Held(st *nodev1.MaterialsStatus, cut *nodev1.Materials) bool {
	if cut == nil {
		return true
	}
	if st == nil {
		return len(cut.GetMaterials()) == 0
	}
	if st.GetCluster() != cut.GetCluster() {
		return false
	}
	held := map[string]string{}
	for _, m := range st.GetMaterials() {
		held[m.GetName()] = m.GetDigest()
	}
	if len(held) != len(cut.GetMaterials()) {
		return false
	}
	for _, m := range cut.GetMaterials() {
		digest, ok := held[m.GetName()]
		if !ok || (m.GetType() != string(materials.Leaf) && digest != materials.Digest(m)) {
			return false
		}
	}
	return true
}

// Current reports whether the node holds the cut, as Held has it, and none of its leaves is due at
// now, so a delivery need not send them again. The declarations d give each leaf's renewBefore.
func Current(st *nodev1.MaterialsStatus, cut *nodev1.Materials, d *materials.Declarations, now time.Time) bool {
	if !Held(st, cut) {
		return false
	}
	held := map[string]*nodev1.MaterialDigest{}
	for _, m := range st.GetMaterials() {
		held[m.GetName()] = m
	}
	for _, m := range cut.GetMaterials() {
		if m.GetType() == string(materials.Leaf) && leafDue(held[m.GetName()], m, d, now) {
			return false
		}
	}
	return true
}

// leafDue reports whether the leaf the node holds is due at now: renewBefore before it expires,
// or, without renewBefore, once two thirds of its lifetime passed, as pki.RenewAt has it. A leaf
// is not due while the leaf the cut issued expires no later, as under a CA that caps its expiry.
func leafDue(held *nodev1.MaterialDigest, issued *nodev1.Material, d *materials.Declarations, now time.Time) bool {
	notAfter := held.GetNotAfter().AsTime()
	renewAt := pki.RenewAt(&x509.Certificate{NotBefore: held.GetNotBefore().AsTime(), NotAfter: notAfter})
	if d != nil {
		if before, err := materials.ParseLifetime(d.Leaves[held.GetName()].RenewBefore); err == nil {
			renewAt = notAfter.Add(-before)
		}
	}
	if now.Before(renewAt) {
		return false
	}
	e, err := materials.Describe(issued)
	return err != nil || e.NotAfter == nil || e.NotAfter.After(notAfter)
}
