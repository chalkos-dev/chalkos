package ociimage

import (
	"context"
	"errors"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// DiskFormat stores a node image, which a machine boots: one manifest of the artifact type
// application/vnd.chalkos.image.v1, whose config is the header and whose layers are the store,
// hash tree, UKI, boot loader and contract. It is the default format, which stores the images of
// every platform no other format names, a flavor's own platforms included.
var DiskFormat Format = diskFormat{}

type diskFormat struct{}

func (diskFormat) Name() string { return "disk" }

func (diskFormat) Describe() string {
	return "a node image: one manifest of the artifact type " + ArtifactType + " with the store, hash tree, UKI, boot loader and contract as layers"
}

// Platforms names none: the disk format is the default format (see FormatOfPlatform).
func (diskFormat) Platforms() []string { return nil }

func (diskFormat) Owns(m *v1.Manifest) bool { return m.ArtifactType == ArtifactType }

// Resolve reads the header and the contract of root, which holds both; nothing refers to it. It
// is the one place that requires a node image's repart definitions: FromDirectory and the node's
// Pull check an image through it.
func (diskFormat) Resolve(_ context.Context, _ Store, root v1.Image) (*Manifests, error) {
	h, err := ReadHeader(root)
	if err != nil {
		return nil, err
	}
	c, md, err := contractOf(root, h)
	if err != nil {
		return nil, err
	}
	// The disk format lays out a disk by the contract's repart definitions.
	if len(c.Definitions) == 0 {
		return nil, errors.New("the contract has no repart.d/*.conf, by which an image of the disk format lays out its disk")
	}
	m, err := root.Manifest()
	if err != nil {
		return nil, err
	}
	cd, err := find(m, ContractType)
	if err != nil {
		return nil, err
	}
	return &Manifests{Format: DiskFormat, Root: root, Header: h, Contract: c, Metadata: md, ContractManifest: root, ContractDigest: cd.Digest}, nil
}

// SecureBoot is true: a node image boots its UKI through its boot loader.
func (diskFormat) SecureBoot() bool { return true }

// BuildInputs are none: the image directory holds the whole image.
func (diskFormat) BuildInputs() []BuildInput { return nil }

// WriteBuild writes the layout of the image directory b.Dir, which holds the whole image.
func (diskFormat) WriteBuild(ctx context.Context, b Build, tmp string) error {
	img, closeImage, err := FromDirectory(ctx, b.Dir)
	if err != nil {
		return err
	}
	defer closeImage()
	ms, err := NewManifests(ctx, img)
	if err != nil {
		return err
	}
	_, err = FillLayout(ctx, ms, tmp)
	return err
}
