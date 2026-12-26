package chalklab

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/chalkbuild"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// TestImagesFromAPrivateAddress checks that create reads an image at a private address over plain
// HTTP only if --insecure-registry names the registry, and that chalklab's error advises the flag
// otherwise.
func TestImagesFromAPrivateAddress(t *testing.T) {
	host, credentials := ocitest.PrivateRegistry(t)
	dir := t.TempDir()
	path := writeLabFiles(t, dir, testLab)
	fromRegistry(t, dir, "node-kvm", "kvm", host+"/lab/node-kvm:v1")
	credentials.Store(0)
	lf, err := readLabFile(path)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(reg chalkbuild.Registry) error {
		docs, err := loadDocuments(t.Context(), lf, reg)
		if err != nil {
			return err
		}
		_, _, err = labNodes(docs, lf)
		return err
	}

	var stderr bytes.Buffer
	root := &cobra.Command{Use: "chalklab", SilenceErrors: true, SilenceUsage: true, RunE: func(*cobra.Command, []string) error {
		return resolve(chalkbuild.Registry{})
	}}
	root.SetArgs([]string{})
	root.SetErr(&stderr)
	if status := Execute(t.Context(), root); status != 1 || !strings.Contains(stderr.String(), "--insecure-registry <host:port>") {
		t.Errorf("status %d, stderr %q; want advice to pass --insecure-registry", status, stderr.String())
	}
	if n := credentials.Load(); n != 0 {
		t.Errorf("%d requests sent the credentials over plain HTTP", n)
	}

	if err := resolve(chalkbuild.Registry{Insecure: []string{host}}); err != nil {
		t.Error(err)
	}
}
