package kinddiff

import (
	"maps"
	"slices"
)

// WalkSchema visits an anyOf before its alternatives, including nested
// unions. A path may also contain several independent schemas when two
// object alternatives define the same property. Keep those ambiguous.
func singleSchema(nodes []map[string]any) bool {
	pending := 1
	for _, node := range nodes {
		if pending == 0 {
			return false
		}
		branches, _ := node["anyOf"].(int)
		pending += branches - 1
	}
	return pending == 0
}

// Normalize from leaves to root. Each completed subtree occupies one
// stack entry, so siblings stay separate even when their depths differ.
func normalizeUnion(nodes []map[string]any) {
	if len(nodes) < 2 || !singleSchema(nodes) {
		return
	}
	var stack []map[string]any
	for i := len(nodes) - 1; i >= 0; i-- {
		node := nodes[i]
		n, _ := node["anyOf"].(int)
		if n > 0 {
			children := stack[len(stack)-n:]
			projectUnion(node, children)
			stack = stack[:len(stack)-n]
		}
		stack = append(stack, node)
	}
}

// A type must satisfy the parent and at least one branch. A restriction
// from the only branch accepting that type applies to the whole field.
// Never promote a restriction from one of several overlapping branches.
func projectUnion(parent map[string]any, children []map[string]any) {
	allowed := types(parent["type"])
	byType := map[string][]map[string]any{}
	for _, child := range children {
		if child["forbidden"] == true {
			continue
		}
		for name := range types(child["type"]) {
			if allowed[name] {
				byType[name] = append(byType[name], child)
			}
		}
	}
	var names []any
	for _, name := range slices.Sorted(maps.Keys(byType)) {
		if name == "integer" && len(byType["number"]) > 0 {
			continue
		}
		names = append(names, name)
	}
	parent["type"] = names
	if branches := byType["string"]; len(branches) == 1 {
		child := branches[0]
		for _, key := range []string{"pattern", "format"} {
			if value, ok := child[key]; ok && parent[key] == nil {
				parent[key] = value
				delete(child, key)
			}
		}
	}
	if branches := byType["object"]; len(branches) == 1 {
		child := branches[0]
		if required, ok := child["required"].([]any); ok {
			existing, _ := parent["required"].([]any)
			parent["required"] = append(slices.Clone(existing), difference(required, existing)...)
			delete(child, "required")
		}
	}
}
