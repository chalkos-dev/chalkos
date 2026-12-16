// Package kinddiff compares two images' single-version config contracts.
package kinddiff

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Change describes a potential migration without disclosing values or rule text.
type Change struct {
	Kind     string `json:"kind"`
	Path     string `json:"path"`
	Severity string `json:"severity"`
	Change   string `json:"change"`
	Guidance string `json:"guidance"`
}

const (
	// Breaking marks changes that require migration.
	Breaking = "breaking"
	review   = "review"
	migrate  = "Migrate affected documents explicitly and keep the original for fallback."
	inspect  = "Review affected documents and test the transition on both images."
)

// Compare matches kinds by group and name. Each image must supply a single version per kind.
func Compare(previous, candidate *schema.Schemas) ([]Change, error) {
	before, err := index(previous)
	if err != nil {
		return nil, fmt.Errorf("previous: %w", err)
	}
	after, err := index(candidate)
	if err != nil {
		return nil, fmt.Errorf("candidate: %w", err)
	}
	changes := []Change{}
	for _, id := range keys(before, after) {
		a, had := before[id]
		b, has := after[id]
		emit := func(path, severity, what, guide string) {
			if path == "" {
				path = "$"
			}
			changes = append(changes, Change{id, path, severity, what, guide})
		}
		switch {
		case !has:
			emit("", Breaking, "kind removed", migrate)
		case !had:
			emit("", review, "kind added", "Check for a rename and update references.")
		default:
			if a.APIVersion != b.APIVersion {
				emit("", Breaking, a.APIVersion+" -> "+b.APIVersion, migrate)
			}
			if a.Withheld != b.Withheld {
				emit("", review, "withheld changed", "Check credential access and exposure in world-readable config.")
			}
			if !a.Multiple && b.Multiple {
				emit("", review, "multiple documents allowed", inspect)
			}
			if a.Multiple && !b.Multiple {
				emit("", Breaking, "multiple documents no longer allowed", migrate)
			}
			old, newFields := fields(previous, a), fields(candidate, b)
			for _, path := range keys(old, newFields) {
				compareField(path, old[path], newFields[path], emit)
			}
		}
	}
	return changes, nil
}

func index(s *schema.Schemas) (map[string]schema.Kind, error) {
	out := map[string]schema.Kind{}
	for _, k := range s.Kinds() {
		id := k.Group() + "/" + k.Kind
		if _, ok := out[id]; ok {
			return nil, fmt.Errorf("multiple versions of %s", id)
		}
		out[id] = k
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty schema set")
	}
	return out, nil
}

func keys[T any](a, b map[string]T) []string {
	names := make(map[string]T, len(a)+len(b))
	maps.Copy(names, a)
	maps.Copy(names, b)
	return slices.Sorted(maps.Keys(names))
}

// Keep all branches at a shared anyOf path. Compare child schemas at their own paths.
func fields(s *schema.Schemas, k schema.Kind) map[string][]map[string]any {
	result := map[string][]map[string]any{}
	s.WalkSchema(k.APIVersion, k.Kind, func(n schema.Node) bool {
		kw := map[string]any{}
		maps.Copy(kw, n.Keywords())
		for _, key := range []string{"properties", "$defs", "definitions", "$id", "$schema", "title", "description", "examples", "$comment", "x-chalkos-kind"} {
			delete(kw, key)
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if _, ok := kw[key].(map[string]any); ok {
				delete(kw, key)
			}
		}
		if branches, ok := kw["anyOf"].([]any); ok {
			kw["anyOf"] = len(branches)
		}
		if rules := n.Annotations().KindRules; len(rules) > 0 {
			kw["kind rules"] = rules
		}
		result[n.Path] = append(result[n.Path], kw)
		return true
	})
	return result
}

func compareField(path string, old, next []map[string]any, emit func(string, string, string, string)) {
	if len(next) == 0 {
		emit(path, Breaking, "field removed", migrate)
		return
	}
	if len(old) == 0 {
		emit(path, review, "field added", inspect)
	}
	for i, b := range next {
		a := map[string]any{}
		if i < len(old) {
			a = old[i]
		}
		for _, key := range keys(a, b) {
			x, had := a[key]
			y, has := b[key]
			if had == has && reflect.DeepEqual(x, y) {
				continue
			}
			switch key {
			case "enum":
				if had && has && len(difference(x, y)) == 0 && len(difference(y, x)) == 0 {
					continue
				}
				if len(old) == 0 {
					continue
				}
				if len(old) == 1 && len(next) == 1 && has && (!had || len(difference(x, y)) > 0) {
					emit(path, Breaking, "enum tightened", migrate)
				} else {
					emit(path, review, "enum changed", inspect)
				}
			case "default":
				emit(path, review, "default changed", "Set an explicit value to preserve previous behavior.")
			case "kind rules", "x-chalkos-rules":
				emit(path, review, key+" changed", "Test CEL with previous and proposed config, including oldSelf and node facts.")
			case "x-chalkos-ref":
				emit(path, review, "reference changed", "Check target documents and secret keys.")
			case "x-chalkos-embedded-object":
				emit(path, review, "embedded object handling changed", "Check secret redaction and credential access.")
			default:
				if len(old) == 0 && !strings.HasPrefix(key, "x-chalkos-") {
					continue
				}
				// Branches can move or overlap. Their individual restrictions need review.
				ambiguous := len(old) > 1 || len(next) > 1
				if key == "required" && !ambiguous {
					for _, name := range difference(y, x) {
						emit(schema.PropertyPath(path, name.(string)), Breaking, "field now required", migrate)
					}
					continue
				}
				if !ambiguous && has && tightens(key, x, y) {
					emit(path, Breaking, key+" tightened", migrate)
				} else {
					emit(path, review, key+" changed", inspect)
				}
			}
		}
	}
}

// difference returns members of a missing from b, independent of array order.
func difference(a, b any) []any {
	left, _ := a.([]any)
	right, _ := b.([]any)
	var out []any
	for _, v := range left {
		if !slices.ContainsFunc(right, func(w any) bool { return reflect.DeepEqual(v, w) }) {
			out = append(out, v)
		}
	}
	return out
}

func tightens(key string, x, y any) bool {
	switch key {
	case "type":
		before, wasSingle := x.(string)
		after, isSingle := y.(string)
		return isSingle && (x == nil || wasSingle && !(before == "integer" && after == "number"))
	case "const":
		return true
	case "additionalProperties", "items":
		return y == false
	case "uniqueItems":
		return y == true
	case "minimum", "exclusiveMinimum", "minLength", "minItems", "minProperties", "maximum", "exclusiveMaximum", "maxLength", "maxItems", "maxProperties":
		if x == nil {
			return true
		}
		old, ok := x.(json.Number)
		next, valid := y.(json.Number)
		if !ok || !valid {
			return false
		}
		a, ok := new(big.Rat).SetString(old.String())
		b, valid := new(big.Rat).SetString(next.String())
		if !ok || !valid {
			return false
		}
		if strings.HasPrefix(key, "max") || key == "exclusiveMaximum" {
			return b.Cmp(a) < 0
		}
		return b.Cmp(a) > 0
	}
	return false
}
