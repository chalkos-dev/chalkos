package chalkbuild

import (
	"bytes"
	"context"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/cli/clitest"
	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

func TestMain(m *testing.M) {
	ocitest.RunStream()
	os.Exit(m.Run())
}

// run runs chalkbuild with the arguments and returns its exit status and output.
func run(args ...string) (status int, stdout, stderr string) {
	root := NewCommand()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	status = Execute(context.Background(), root)
	return status, out.String(), errOut.String()
}

// Every command is described for its help and the reference pages.
func TestCommandsDescribed(t *testing.T) {
	clitest.CheckDescribed(t, NewCommand())
}

// TestSign signs a copy of an image directory, also into a directory whose parent does not exist
// yet, and names each disk image it signed.
func TestSign(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in := filepath.Join(dir, "in")
	imagetest.Write(t, in, imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"})
	out := filepath.Join(dir, "signed", "node-metal")
	status, stdout, stderr := run("sign", "--key", key, "--cert", cert, in, out)
	if status != 0 || stdout != "signed "+filepath.Join(out, "chalkos.raw")+"\n" {
		t.Errorf("sign = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
}

// TestSignNeedsCert refuses a sign without --cert as a usage error.
func TestSignNeedsCert(t *testing.T) {
	if status, _, stderr := run("sign", "--key", "db.key", "in", "out"); status != 2 || !strings.Contains(stderr, `required flag(s) "cert" not set`) {
		t.Errorf("sign without --cert = %d, %q", status, stderr)
	}
}

// TestOCISignAndPush writes an image directory's layout, signs it into a new layout and pushes
// that, printing the pushed manifest by digest.
func TestOCISignAndPush(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in := filepath.Join(dir, "in")
	img := imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"}
	imagetest.WriteDir(t, in, img)
	layout := filepath.Join(dir, "oci", "node-metal")
	if status, stdout, stderr := run("oci", in, layout); status != 0 || !strings.HasPrefix(stdout, "wrote "+layout+", manifest sha256:") {
		t.Fatalf("oci = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	signed := filepath.Join(dir, "signed", "node-metal")
	if status, stdout, stderr := run("sign", "--key", key, "--cert", cert, layout, signed); status != 0 || !strings.HasPrefix(stdout, "signed "+signed+", manifest sha256:") {
		t.Fatalf("sign = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	signedImg := ocitest.ReadLayout(t, signed).Root
	// The manifest carries metadata.json's annotations, and signing keeps them.
	want := map[string]string{"org.opencontainers.image.revision": "abc123", "org.opencontainers.image.version": "v1"}
	for name, dir := range map[string]string{"oci": layout, "sign": signed} {
		img := ocitest.ReadLayout(t, dir).Root
		m, err := img.Manifest()
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(m.Annotations, want) {
			t.Errorf("the annotations of %s's manifest = %v, want %v", name, m.Annotations, want)
		}
	}
	d, _ := signedImg.Digest()
	host := ocitest.Registry(t)
	if status, stdout, stderr := run("push", signed, host+"/chalkos/node-metal:v1"); status != 0 || stdout != host+"/chalkos/node-metal@"+d.String()+"\n" {
		t.Errorf("push = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
}

// A pull of a container image whose registry lacks its contract tells how to push it.
func TestPullHintsAtTheContract(t *testing.T) {
	ms := ocitest.ContainerImage(t, strings.Repeat("cd", 32))
	ref := ocitest.Registry(t) + "/x/lab-container:v1"
	ocitest.PushImages(t, ref, ms.Root)
	var stderr bytes.Buffer
	root := NewCommand()
	root.SetArgs([]string{"pull", ref, filepath.Join(t.TempDir(), "lab-container")})
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	if status := Execute(context.Background(), root); status != 1 || !strings.Contains(stderr.String(), "no chalkos referrer") ||
		!strings.HasSuffix(stderr.String(), "chalkbuild: push the container image's OCI layout with chalkbuild push, which pushes its contract with it\n") {
		t.Errorf("pull = %d, stderr %q", status, stderr.String())
	}
}

// chalkbuild oci of a container build writes its layout and prints the runnable's and the
// contract's digests; without --stream it says what is missing and how to pass it.
func TestOCIOfAContainerBuild(t *testing.T) {
	b := ocitest.ContainerBuild(t, strings.Repeat("ab", 32))
	out := filepath.Join(t.TempDir(), "oci")
	status, stdout, stderr := run("oci", "--stream", ocitest.Stream(b), b.Dir, out)
	if status != 0 || !strings.HasPrefix(stdout, "wrote "+out+", manifest sha256:") || !strings.Contains(stdout, ", referrer sha256:") {
		t.Fatalf("oci = %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	ms := ocitest.ReadLayout(t, out)
	descs, err := ms.Descriptors()
	if err != nil {
		t.Fatal(err)
	}
	if want := "wrote " + out + ", manifest " + descs[0].Digest.String() + ", referrer " + descs[1].Digest.String() + "\n"; stdout != want {
		t.Errorf("oci printed %q, want %q", stdout, want)
	}
	status, _, stderr = run("oci", b.Dir, filepath.Join(t.TempDir(), "oci"))
	if status != 1 || !strings.Contains(stderr, "the container format's build needs its stream") ||
		!strings.HasSuffix(stderr, "chalkbuild: pass the build's stream, the file stream of its output, with --stream\n") {
		t.Errorf("oci without --stream = %d, %q", status, stderr)
	}
}
