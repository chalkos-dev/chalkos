package engine

import (
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// architectures returns the architecture of each node of obs. If one of the nodes runs a chalkd that
// does not report it, all are "". The nodes are then compared as if they had the same architecture,
// which is the stricter comparison.
func architectures(obs map[string]Observation) map[string]string {
	out := map[string]string{}
	known := true
	for name, o := range obs {
		out[name] = o.Info.GetArchitecture()
		known = known && out[name] != ""
	}
	if !known {
		for name := range out {
			out[name] = ""
		}
	}
	return out
}

// carrier is an orchestration bundle that the nodes of a flavor run or get.
type carrier struct {
	// bundle is nil if the image has no descriptor.
	bundle *orchestration.Bundle
	nodes  []string
	// name is the name of the image that carries it, or "".
	name string
	// architectures are those of the nodes, or of the images they get.
	architectures map[string]bool
}

// onePolicy reports whether a run can follow the bundles of all carriers as one policy. Within an
// architecture the bundles must be the same. Between architectures they may only differ in what
// PolicyDigest leaves out.
func onePolicy(carriers map[string]*carrier) bool {
	if len(carriers) < 2 {
		return true
	}
	seen := map[string]bool{}
	policy := ""
	for _, c := range carriers {
		if c.bundle == nil || policy != "" && c.bundle.PolicyDigest != policy {
			return false
		}
		policy = c.bundle.PolicyDigest
		for a := range c.architectures {
			if a == "" || seen[a] {
				return false
			}
			seen[a] = true
		}
	}
	return true
}

// selectionOf returns the selection for carriers that are one policy, and the bundle to follow.
func selectionOf(source string, carriers map[string]*carrier) (PolicySelection, *orchestration.Bundle) {
	byArchitecture := map[string]string{}
	var b *orchestration.Bundle
	for _, digest := range slices.Sorted(maps.Keys(carriers)) {
		c := carriers[digest]
		if c.bundle == nil {
			return PolicySelection{Source: source}, nil
		}
		if b == nil {
			b = c.bundle
		}
		for a := range c.architectures {
			byArchitecture[a] = digest
		}
	}
	s := PolicySelection{Source: source, APIVersion: b.Descriptor.APIVersion, Digest: b.Digest}
	if len(carriers) > 1 {
		s.Digest, s.Digests = b.PolicyDigest, joinPairs(byArchitecture)
	}
	return s, b
}

// joinPairs formats a map as "arm64=…,x86-64=…", sorted by key.
func joinPairs(m map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

// splitPairs parses the format of joinPairs.
func splitPairs(s string) map[string]string {
	m := map[string]string{}
	for part := range strings.SplitSeq(s, ",") {
		if k, v, ok := strings.Cut(part, "="); ok {
			m[k] = v
		}
	}
	return m
}

// samePerArchitecture compares what two plans of a run recorded per architecture. A plan with one
// architecture records only one value, and a resume may leave out the nodes of an architecture. So a
// single value must be one of the other plan's values, and architectures that both plans have must
// agree.
func samePerArchitecture(one string, many map[string]string, otherOne string, otherMany map[string]string) bool {
	switch {
	case len(many) == 0 && len(otherMany) == 0:
		return one == otherOne
	case len(many) == 0:
		return slices.Contains(slices.Collect(maps.Values(otherMany)), one)
	case len(otherMany) == 0:
		return slices.Contains(slices.Collect(maps.Values(many)), otherOne)
	}
	for a, v := range many {
		if w, ok := otherMany[a]; ok && v != w {
			return false
		}
	}
	return true
}

// imageLabels returns, for each node, the name that identifies its image in the record. This is the
// image's name. If the images of several architectures share the name, the architecture follows it.
func imageLabels(images map[string]Image) map[string]string {
	roots := map[string]map[string]bool{}
	for _, img := range images {
		if roots[img.Name()] == nil {
			roots[img.Name()] = map[string]bool{}
		}
		roots[img.Name()][string(img.Header().GetRootHash())] = true
	}
	out := map[string]string{}
	for node, img := range images {
		out[node] = img.Name()
		if len(roots[img.Name()]) > 1 {
			out[node] += " (" + img.Header().GetArchitecture() + ")"
		}
	}
	return out
}

// rollback is what a rollback boots: an image for each architecture of the run's nodes.
type rollback struct {
	// architectures has the architecture of each node, as returned by the function architectures.
	architectures map[string]string
	images        map[string]*nodev1.BootImage
}

// of returns the image that the rollback boots on the node.
func (r rollback) of(node string) *nodev1.BootImage { return r.images[r.architectures[node]] }

// String names the images for messages.
func (r rollback) String() string {
	var names []string
	for _, a := range slices.Sorted(maps.Keys(r.images)) {
		name := statusview.BootImageName(r.images[a])
		if len(r.images) > 1 {
			name += " (" + a + ")"
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

// record sets the rollback's images in the inputs of a record.
func (r rollback) record(in *Inputs) {
	for a, img := range r.images {
		root := hex.EncodeToString(img.GetRootHash())
		if len(r.images) == 1 {
			in.RollbackTo = root
			return
		}
		if in.RollbackImages == nil {
			in.RollbackImages = map[string]string{}
		}
		in.RollbackImages[a] = root
	}
}

// oneRelease refuses images of different releases. Images whose release is unknown pass.
func (r rollback) oneRelease() error {
	var first *nodev1.BootImage
	for _, a := range slices.Sorted(maps.Keys(r.images)) {
		img := r.images[a]
		if img.GetRevision() == "" && img.GetTag() == "" {
			continue
		}
		if first == nil {
			first = img
		} else if img.GetRevision() != first.GetRevision() || img.GetTag() != first.GetTag() {
			return fmt.Errorf("the architectures roll back to different releases: %s; roll them back separately by naming their nodes", r)
		}
	}
	return nil
}
