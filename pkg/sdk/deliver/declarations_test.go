package deliver_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver/delivertest"
)

// TestClusterDeclarationsOfAnUnflavoredImage proves that an unflavored image without secrets.json
// declares nothing.
func TestClusterDeclarationsOfAnUnflavoredImage(t *testing.T) {
	fc := delivertest.Load(t, delivertest.Lab(t, "n1"))
	cd, unread, err := deliver.ClusterDeclarations(fc, false)
	if err != nil || unread != nil {
		t.Fatalf("ClusterDeclarations = %+v, %v", unread, err)
	}
	if cd == nil || cd.Flavor != "" || len(cd.Materials) != 0 {
		t.Errorf("declarations = %+v", cd)
	}
}

// TestClusterDeclarationsOfAnImageNotBuilt proves that an image whose directory does not exist yet
// is returned as unread, without an error.
func TestClusterDeclarationsOfAnImageNotBuilt(t *testing.T) {
	path := delivertest.Lab(t, "n1")
	if err := os.RemoveAll(filepath.Join(filepath.Dir(path), "images", "test-metal")); err != nil {
		t.Fatal(err)
	}
	fc := delivertest.Load(t, path)
	cd, unread, err := deliver.ClusterDeclarations(fc, false)
	if err != nil {
		t.Fatal(err)
	}
	if unread == nil || unread.Cluster != "lab" || unread.Image != "test-metal" || unread.Err != nil || cd != nil {
		t.Errorf("unread = %+v, declarations = %+v", unread, cd)
	}
}

// TestClusterDeclarationsOfAnUnreadableRegistry proves that an image in a registry that does not
// answer is returned as unread when lenient, and is an error otherwise.
func TestClusterDeclarationsOfAnUnreadableRegistry(t *testing.T) {
	path := delivertest.Lab(t, "n1")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(data), "{directory: images/test-metal}", `{oci: "127.0.0.1:1/lab/test-metal:v1"}`, 1)
	delivertest.WriteFile(t, path, text)
	fc := delivertest.Load(t, path)
	_, unread, err := deliver.ClusterDeclarations(fc, true)
	if err != nil || unread == nil || unread.Image != "test-metal" || unread.Err == nil {
		t.Fatalf("lenient: unread = %+v, err = %v", unread, err)
	}
	if _, _, err := deliver.ClusterDeclarations(fc, false); err == nil || !strings.Contains(err.Error(), "MachinePool lab: the image test-metal") {
		t.Errorf("strict: err = %v", err)
	}
}

// TestClusterDeclarationsOfTwoArchitectures reads the image of each architecture that the machines
// of a pool have, and refuses images that declare different materials.
func TestClusterDeclarationsOfTwoArchitectures(t *testing.T) {
	declarations := func(names ...string) []byte {
		var ms []string
		for _, n := range names {
			ms = append(ms, `"`+n+`": {"type": "random", "bytes": 32}`)
		}
		return []byte(`{"apiVersion": "secrets.chalkos.dev/v1alpha1", "flavor": "acmedb", "materials": {` + strings.Join(ms, ", ") + `}}`)
	}
	for name, tc := range map[string]struct {
		arm64   []byte
		refused bool
	}{
		"same":      {declarations("token"), false},
		"different": {declarations("token", "extra"), true},
	} {
		t.Run(name, func(t *testing.T) {
			host := ocitest.Registry(t)
			ref := host + "/lab/test-metal:v1"
			var images []string
			for a, secrets := range map[string][]byte{"x86-64": declarations("token"), "arm64": tc.arm64} {
				h, c := ocitest.Header(), ocitest.Contract()
				h.Architecture = a
				c.Metadata = []byte(strings.Replace(string(ocitest.Metadata("test-metal", h)), "{", `{"flavor": "acmedb", `, 1))
				c.Secrets = secrets
				images = append(images, ocitest.Push(t, ocitest.Image(t, h, c), ref+"-"+a))
			}
			if _, err := ociimage.PushIndex(t.Context(), ref, images, ocitest.Source(t, ref)); err != nil {
				t.Fatal(err)
			}
			path := delivertest.Lab(t, "n1", "n2")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Replace(string(data), "{directory: images/test-metal}", `{oci: "`+ref+`"}`, 1)
			text = strings.Replace(text, "spec:\n  images:", "spec:\n  flavor: acmedb\n  images:", 1)
			text = strings.Replace(text, "n2: {", "n2: {architecture: arm64, ", 1)
			delivertest.WriteFile(t, path, text)
			shared := filepath.Join(filepath.Dir(path), "cluster.yaml")
			if data, err = os.ReadFile(shared); err != nil {
				t.Fatal(err)
			}
			delivertest.WriteFile(t, shared, string(data)+"---\napiVersion: oci.chalkos.dev/v1alpha1\nkind: Registry\nmetadata: {name: lab}\nspec: {host: \""+host+"\", insecure: true}\n")
			d, unread, err := deliver.ClusterDeclarations(delivertest.Load(t, path), false)
			switch {
			case tc.refused:
				if err == nil || !strings.Contains(err.Error(), "declare different materials: lab test-metal (arm64) sha256:") || !strings.Contains(err.Error(), ", lab test-metal (x86-64) sha256:") {
					t.Errorf("err = %v", err)
				}
			case err != nil || unread != nil || len(d.Materials) != 1:
				t.Errorf("ClusterDeclarations = %+v, %+v, %v", d, unread, err)
			}
		})
	}
}
