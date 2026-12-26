package chalkctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestOpenImageForInstall proves that an image for an install is read with its boot loader, and one
// for an upgrade without.
func TestOpenImageForInstall(t *testing.T) {
	path := testUpgradeImage(t, "w-metal", "0.2.0")

	img, err := openImage(context.Background(), nil, path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	loader, err := os.ReadFile(img.BootLoader)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(loader)
	if b := img.header.BootLoader; b == nil || b.Size != uint64(len(loader)) || !bytes.Equal(b.Sha256, sum[:]) {
		t.Errorf("the header names the boot loader %v, want %d bytes", b, len(loader))
	}
	if img.header.Architecture != "x86-64" {
		t.Errorf("the header names the architecture %q, want x86-64", img.header.Architecture)
	}
	parts, done, err := img.Stream()
	if err != nil {
		t.Fatal(err)
	}
	var sent bytes.Buffer
	if _, err := sent.ReadFrom(parts); err != nil {
		t.Fatal(err)
	}
	done()
	if uint64(sent.Len()) != img.Size() || !bytes.HasSuffix(sent.Bytes(), loader) {
		t.Errorf("sent %d bytes, want %d ending in the boot loader", sent.Len(), img.Size())
	}

	upgrade, err := openImage(context.Background(), nil, path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer upgrade.Close()
	if upgrade.header.BootLoader != nil || upgrade.BootLoader != "" {
		t.Error("an upgrade's image brings a boot loader")
	}
}

// TestOpenImageRefusesAnotherBuildsDirectory proves that an image is opened only from its own
// directory: a metadata.json of another root hash or platform, or one chalkctl cannot read, is an
// error that names the directory, because the schemas and the orchestration descriptor beside it
// are of that other build. The error says to rebuild the image or link its directory again only when
// that helps. An image without a metadata.json opens without a revision and tag.
func TestOpenImageRefusesAnotherBuildsDirectory(t *testing.T) {
	path := testUpgradeImage(t, "w-metal", "0.2.0")
	root := hex.EncodeToString(rootOf(t, path))
	metadata := func(rootHash, platform string) string {
		return `{"schemaVersion": 0, "rootHash": "` + rootHash + `", "platform": "` + platform + `", "revision": "a1b2c3", "tag": "v1.5.0"}`
	}
	for _, tc := range []struct {
		name, metadata, want string
		advice               bool
	}{
		{"its own", metadata(root, "metal"), "", false},
		{"another root hash", metadata(strings.Repeat("ab", 32), "metal"), "metadata.json names the root hash", true},
		{"another platform", metadata(root, "kvm"), `metadata.json names the platform "kvm"`, true},
		{"no root hash", `{"schemaVersion": 0, "platform": "metal"}`, "metadata.json names the root hash", true},
		{"another schema version", `{"schemaVersion": 9}`, "schemaVersion 9 is not supported", false},
		{"no JSON", `revision=a1b2c3`, "parse metadata.json", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, filepath.Join(path, "metadata.json"), tc.metadata)
			img, err := openImage(context.Background(), nil, path, false)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				defer img.Close()
				if img.header.Revision != "a1b2c3" || img.header.Tag != "v1.5.0" {
					t.Errorf("revision %q and tag %q, want those of metadata.json", img.header.Revision, img.header.Tag)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), path) {
				t.Fatalf("openImage = %v, want an error that names %s and %q", err, path, tc.want)
			}
			if strings.HasSuffix(err.Error(), "; rebuild the image or link its directory again") != tc.advice {
				t.Errorf("openImage = %v; want the advice to rebuild or link again: %v", err, tc.advice)
			}
		})
	}
	if err := os.Remove(filepath.Join(path, "metadata.json")); err != nil {
		t.Fatal(err)
	}
	img, err := openImage(context.Background(), nil, path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	if img.header.Revision != "" || img.header.Tag != "" {
		t.Errorf("without metadata.json: revision %q and tag %q", img.header.Revision, img.header.Tag)
	}
}

func TestImageContractNeedsSchemas(t *testing.T) {
	dir := t.TempDir()
	if _, err := imageContract(nil, dir); err == nil || !strings.Contains(err.Error(), dir+" has no schemas/") {
		t.Errorf("err = %v", err)
	}
}

// An image's size is shown in MiB below 1 GiB and in GiB from there on.
func TestBinarySize(t *testing.T) {
	for n, want := range map[uint64]string{0: "0.0 MiB", 312 << 20: "312.0 MiB", 1536 << 20: "1.5 GiB", 1<<30 - 1: "1024.0 MiB"} {
		if got := binarySize(n); got != want {
			t.Errorf("binarySize(%d) = %q, want %q", n, got, want)
		}
	}
}

// Sending prints one line for each tenth that is passed, but none for the last.
func TestTenths(t *testing.T) {
	var lines []string
	progress := tenths(func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }, "w1", 100<<20)
	for _, sent := range []uint64{5 << 20, 10 << 20, 11 << 20, 35 << 20, 99 << 20, 100 << 20} {
		progress(sent)
	}
	want := []string{"w1: sent 10%, 10.0 MiB of 100.0 MiB", "w1: sent 30%, 35.0 MiB of 100.0 MiB", "w1: sent 90%, 99.0 MiB of 100.0 MiB"}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}

// TestSameBuildAfterRelink proves that chalkctl refuses a node's image directory that was linked to
// another build after chalkctl read the cluster files. The new directory is consistent in itself,
// so openImage takes it.
func TestSameBuildAfterRelink(t *testing.T) {
	ta := newTestApp(t)
	link := filepath.Join(ta.dir, "images", "node")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(testUpgradeImage(t, "test-metal", "0.1.0"), link); err != nil {
		t.Fatal(err)
	}
	path := writeFleet(t, ta.dir)
	writeFile(t, path, strings.Replace(testFleetYAML, "directory: images/test-metal", "directory: images/node", 1))
	c, err := ta.loadAt(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Image("n1"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(testUpgradeImage(t, "test-metal", "0.2.0"), link); err != nil {
		t.Fatal(err)
	}
	img, err := openImage(context.Background(), nil, link, false)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	if err := c.sameBuild("n1", img); err == nil || !strings.Contains(err.Error(), "link its directory again") {
		t.Errorf("sameBuild = %v, want a refusal of the new build", err)
	}
}
