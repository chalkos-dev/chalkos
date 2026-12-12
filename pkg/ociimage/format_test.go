package ociimage_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
)

// Every supported format has a row in ocitest.FormatImages, which the tests every format must
// pass iterate; a format added to ociimage.Formats without one fails here.
func TestFormatImagesCoverFormats(t *testing.T) {
	rows := map[ociimage.Format]bool{}
	for _, fi := range ocitest.FormatImages(t) {
		rows[fi.Format] = true
	}
	for _, f := range ociimage.Formats {
		if !rows[f] {
			t.Errorf("ocitest.FormatImages has no image of the %s format", f.Name())
		}
	}
	if len(rows) != len(ociimage.Formats) {
		t.Errorf("ocitest.FormatImages has images of %d formats; ociimage.Formats lists %d", len(rows), len(ociimage.Formats))
	}
}

// Exactly one format stores each platform: the format that names it, and the disk format each
// platform no format names, a flavor's own platform included.
func TestEveryPlatformHasOneFormat(t *testing.T) {
	want := map[string]ociimage.Format{"metal": ociimage.DiskFormat, "kvm": ociimage.DiskFormat, "a-flavors-own": ociimage.DiskFormat}
	for _, f := range ociimage.Formats {
		for _, platform := range f.Platforms() {
			if other, ok := want[platform]; ok && other != ociimage.DiskFormat {
				t.Errorf("the %s and %s formats both name the platform %s", other.Name(), f.Name(), platform)
			}
			want[platform] = f
		}
	}
	for platform, f := range want {
		if got, err := ociimage.FormatOfPlatform(platform); err != nil || got != f {
			t.Errorf("FormatOfPlatform(%s) = %v, %v; want the %s format", platform, got, err, f.Name())
		}
	}
	if f, err := ociimage.FormatOfPlatform(""); err == nil {
		t.Errorf("FormatOfPlatform of no platform = the %s format", f.Name())
	}
}

// Each format owns its images' root manifests and no other format owns them; NewManifests
// resolves each image through its format.
func TestFormatOf(t *testing.T) {
	images := ocitest.FormatImages(t)
	for _, fi := range images {
		t.Run(fi.Format.Name(), func(t *testing.T) {
			m, err := fi.Image.Root.Manifest()
			if err != nil {
				t.Fatal(err)
			}
			if f, err := ociimage.FormatOf(m); err != nil || f != fi.Format {
				t.Errorf("FormatOf = %v, %v; want the %s format", f, err, fi.Format.Name())
			}
			for _, other := range images {
				if other.Format != fi.Format && other.Format.Owns(m) {
					t.Errorf("the %s format owns an image of the %s format", other.Format.Name(), fi.Format.Name())
				}
			}
			if fi.Image.Format != fi.Format || fi.Image.Header.Platform != fi.Platform {
				t.Errorf("NewManifests = an image of the %s format on %s", fi.Image.Format.Name(), fi.Image.Header.Platform)
			}
		})
	}
}

// FormatOf refuses a plain image with ErrNotChalkos and a chalkos manifest of no format without
// it, and both errors name every supported format.
func TestFormatOfRefuses(t *testing.T) {
	plain, err := random.Image(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	pm, err := plain.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	future := &v1.Manifest{SchemaVersion: 2, ArtifactType: "application/vnd.chalkos.image.v2"}
	for name, c := range map[string]struct {
		m          *v1.Manifest
		notChalkos bool
		want       string
	}{
		"plain":  {pm, true, "it is no chalkos image: its manifest names no chalkos artifact type or annotation"},
		"future": {future, false, `of the artifact type "application/vnd.chalkos.image.v2"`},
	} {
		_, err := ociimage.FormatOf(c.m)
		if err == nil || errors.Is(err, ociimage.ErrNotChalkos) != c.notChalkos || !strings.Contains(err.Error(), c.want) {
			t.Errorf("FormatOf(%s) = %v, want %q", name, err, c.want)
			continue
		}
		for _, f := range ociimage.Formats {
			if !strings.Contains(err.Error(), f.Name()+" ("+f.Describe()+")") {
				t.Errorf("FormatOf(%s) = %v, which does not name the %s format", name, err, f.Name())
			}
		}
	}
}

// Read of each format's image, pushed by tag, on registries with and without the referrers API,
// resolves it through its format: the root's reference, the contract's, the header.
func TestReadEveryFormat(t *testing.T) {
	for kind, host := range ocitest.Registries(t) {
		for _, fi := range ocitest.FormatImages(t) {
			t.Run(kind+"/"+fi.Format.Name(), func(t *testing.T) {
				ref := host + "/x/" + fi.Format.Name() + ":v1"
				pinned := ocitest.PushManifests(t, fi.Image, ref)
				a, err := ociimage.Read(context.Background(), ref, nil)
				if err != nil {
					t.Fatal(err)
				}
				wantContract := ""
				if len(pinned) > 1 {
					wantContract = pinned[1]
				}
				if a.Format != fi.Format || a.Reference != pinned[0] || a.ContractReference != wantContract || a.Header != fi.Image.Header {
					t.Errorf("Read = the %s format, %s, %q, %+v", a.Format.Name(), a.Reference, a.ContractReference, a.Header)
				}
			})
		}
	}
}
