package chalkbuild

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompare(t *testing.T) {
	image := func(value string) string {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "schemas"), 0755); err != nil {
			t.Fatal(err)
		}
		data := `{"x-chalkos-kind":{"group":"app.example.org","version":"v1","kind":"App","withheld":true},"properties":{"spec":{"type":"object","properties":{"key":{"type":"string","default":"` + value + `"}}}}}`
		if err := os.WriteFile(filepath.Join(dir, "schemas", "app.example.org_v1_App.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	old, next := image("sensitive-old"), image("sensitive-new")
	saved := filepath.Join(t.TempDir(), "saved.yaml")
	const header = "apiVersion: app.example.org/v1\nkind: App\nmetadata: {name: demo}\nspec: "
	write := func(content string) {
		if err := os.WriteFile(saved, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(header + "{}\n---\n" + header + "{key: sensitive-value}\n")
	status, out, stderr := run("compare", "--check", "--json", old, next, saved)
	if status != 1 || !json.Valid([]byte(out)) || strings.Contains(out+stderr, "sensitive") || !strings.Contains(out, `"changed":["spec.key"]`) || !strings.Contains(out, `"changed":[]`) {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
	status, out, stderr = run("compare", "--check", old, old, saved)
	if status != 0 || !strings.Contains(out, "Contract changes 0, saved documents 2") {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
	write(header + "{key: [sensitive-value]}\n")
	status, out, stderr = run("compare", "--check", old, next, saved)
	if status != 1 || !strings.Contains(out, "previousValid=false") || strings.Contains(out+stderr, "sensitive") {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
	write("sensitive: [")
	status, out, stderr = run("compare", old, next, saved)
	if status != 1 || strings.Contains(out+stderr, "sensitive") {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
}

// A passing example cannot establish that a changed pattern accepts all old strings.
func TestComparePattern(t *testing.T) {
	image := func(pattern string) string {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "schemas"), 0755); err != nil {
			t.Fatal(err)
		}
		data := `{"x-chalkos-kind":{"group":"app.example.org","version":"v1","kind":"App"},"properties":{"spec":{"properties":{"key":{"type":"string","pattern":"` + pattern + `"}}}}}`
		if err := os.WriteFile(filepath.Join(dir, "schemas", "app.example.org_v1_App.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	old, next := image("^[a-z]+$"), image("^[a-c]+$")
	saved := filepath.Join(t.TempDir(), "saved.yaml")
	if err := os.WriteFile(saved, []byte("apiVersion: app.example.org/v1\nkind: App\nmetadata: {name: demo}\nspec: {key: abc}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{old, next}, {old, next, saved}} {
		status, out, stderr := run(append([]string{"compare", "--check"}, args...)...)
		if status != 1 || !strings.Contains(out, "unverified app.example.org/App spec.key") || !strings.Contains(stderr, "cannot establish compatibility") {
			t.Fatalf("%d %s %s", status, out, stderr)
		}
	}
}
