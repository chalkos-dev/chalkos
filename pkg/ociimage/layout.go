package ociimage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// IsLayout tells whether dir is an OCI image layout: whether it holds an oci-layout file.
func IsLayout(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "oci-layout"))
	return err == nil
}

// WriteLayout writes a chalkos image as an OCI image layout into the new directory out: every
// manifest of its format, the root first, each named in index.json with its artifact type. It
// returns the root manifest's digest. It writes out as atomicfile.NewDir does; ctx ending stops
// the copy of a layer.
func WriteLayout(ctx context.Context, ms *Manifests, out string) (v1.Hash, error) {
	var digest v1.Hash
	err := atomicfile.NewDir(out, func(tmp string) (err error) {
		digest, err = FillLayout(ctx, ms, tmp)
		return err
	})
	return digest, err
}

// FillLayout writes the layout WriteLayout writes into the empty directory tmp, in place, for a
// caller that checks the layout before it renames it, within an atomicfile.NewDir of its own.
func FillLayout(ctx context.Context, ms *Manifests, tmp string) (v1.Hash, error) {
	if _, err := layout.Write(tmp, empty.Index); err != nil {
		return v1.Hash{}, err
	}
	if _, err := AppendLayout(ctx, ms, tmp, nil); err != nil {
		return v1.Hash{}, err
	}
	root, err := ms.Root.Digest()
	if err != nil {
		return v1.Hash{}, err
	}
	return root, finishLayout(tmp)
}

// AppendLayout adds the chalkos image ms to the OCI image layout dir. It writes each blob of every
// manifest that the layout lacks, then adds the index.json entries the layout lacks as
// AddIndexEntries does, in the order of Descriptors: the root's, with rootAnnotations, then each
// referrer's, of its artifact type and without annotations. It reports whether it added anything:
// a layout whose index.json names the root with rootAnnotations and every referrer with its
// artifact type, and which holds each of their manifests, configs and layers, holds the image
// already.
//
// A layout of one image, as WriteLayout writes it, names in index.json the root first, the
// referrers after it, and nothing else; ReadLayout reads such a layout and refuses any other. A
// layout of many images, such as the directory chalkbuild copy writes, names each image's entries
// in the same order among the other images' entries; LayoutStore reads it, and finds an image's
// referrers by their artifact type and subject wherever their entries are.
func AppendLayout(ctx context.Context, ms *Manifests, dir string, rootAnnotations map[string]string) (bool, error) {
	descs, err := ms.Descriptors()
	if err != nil {
		return false, err
	}
	descs[0].Annotations = rootAnnotations
	im, err := readIndex(dir)
	if err != nil {
		return false, err
	}
	held := !merge(im, descs)
	for _, img := range ms.All() {
		if !held {
			break
		}
		if held, err = HasImageBlobs(dir, img); err != nil {
			return false, err
		}
	}
	if held {
		return false, nil
	}
	for _, img := range ms.All() {
		if err := WriteImage(ctx, dir, img); err != nil {
			return false, err
		}
	}
	return true, AddIndexEntries(dir, descs...)
}

// AddIndexEntries adds the entries to the index.json of the OCI image layout dir that it lacks: an
// entry it names, by its digest and every annotation of it, without the entry's artifact type
// gets it; any other entry is appended. It holds an exclusive flock on dir while it reads
// index.json and replaces it, through a temporary file it renames, with the mode 0644, so that
// two writers who add entries to one layout at once both keep theirs. A writer writes the blobs
// the entries name first, without the lock.
func AddIndexEntries(dir string, entries ...v1.Descriptor) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := atomicfile.Flock(f, true); err != nil {
		return fmt.Errorf("lock %s: %w", dir, err)
	}
	im, err := readIndex(dir)
	if err != nil {
		return err
	}
	if !merge(im, entries) {
		return nil
	}
	data, err := json.Marshal(im)
	if err != nil {
		return err
	}
	return atomicfile.Replace(filepath.Join(dir, "index.json"), data, 0o644)
}

// readIndex reads the index.json of the OCI image layout dir.
func readIndex(dir string) (*v1.IndexManifest, error) {
	f, err := os.Open(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return v1.ParseIndexManifest(f)
}

// merge adds the entries to im as AddIndexEntries does and reports whether it changed im.
func merge(im *v1.IndexManifest, entries []v1.Descriptor) bool {
	changed := false
	for _, d := range entries {
		i := slices.IndexFunc(im.Manifests, func(e v1.Descriptor) bool { return names(e, d) })
		switch {
		case i < 0:
			im.Manifests = append(im.Manifests, d)
		case d.ArtifactType != "" && im.Manifests[i].ArtifactType != d.ArtifactType:
			im.Manifests[i].ArtifactType = d.ArtifactType
		default:
			continue
		}
		changed = true
	}
	return changed
}

// names reports whether the index entry e names the manifest d does, with every annotation of d.
func names(e, d v1.Descriptor) bool {
	if e.Digest != d.Digest {
		return false
	}
	for k, v := range d.Annotations {
		if e.Annotations[k] != v {
			return false
		}
	}
	return true
}

// HasBlob reports whether the OCI image layout dir holds the blob of the digest.
func HasBlob(dir string, d v1.Hash) bool {
	_, err := os.Stat(filepath.Join(dir, "blobs", d.Algorithm, d.Hex))
	return err == nil
}

// HasImageBlobs reports whether the OCI image layout dir holds img's manifest, config and every
// layer WriteImage writes, without checking their bytes.
func HasImageBlobs(dir string, img v1.Image) (bool, error) {
	d, err := img.Digest()
	if err != nil {
		return false, err
	}
	m, err := img.Manifest()
	if err != nil {
		return false, err
	}
	if !HasBlob(dir, d) || !HasBlob(dir, m.Config.Digest) {
		return false, nil
	}
	for _, l := range m.Layers {
		if l.MediaType.IsDistributable() && !HasBlob(dir, l.Digest) {
			return false, nil
		}
	}
	return true, nil
}

// WriteImage writes img's layers, its config and its manifest into the OCI image layout dir, each
// blob as WriteBlob writes it. It leaves out the layers a registry need not hold, such as the
// foreign layers of Windows images, as a push does, so it never fetches a layer from the URLs its
// descriptor names.
func WriteImage(ctx context.Context, dir string, img v1.Image) error {
	m, err := img.Manifest()
	if err != nil {
		return err
	}
	for _, d := range m.Layers {
		if !d.MediaType.IsDistributable() {
			continue
		}
		l, err := img.LayerByDigest(d.Digest)
		if err != nil {
			return err
		}
		if err := WriteBlob(ctx, dir, d, l.Compressed); err != nil {
			return fmt.Errorf("the layer %s: %w", d.Digest, err)
		}
	}
	config, err := img.RawConfigFile()
	if err != nil {
		return err
	}
	if err := WriteBlob(ctx, dir, m.Config, BytesOpener(config)); err != nil {
		return fmt.Errorf("the config %s: %w", m.Config.Digest, err)
	}
	desc, err := descriptorOf(img)
	if err != nil {
		return err
	}
	manifest, err := img.RawManifest()
	if err != nil {
		return err
	}
	return WriteBlob(ctx, dir, desc, BytesOpener(manifest))
}

// BytesOpener opens b, as WriteBlob takes a blob's content.
func BytesOpener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// WriteBlob writes the blob desc names, whose content open reads, into the OCI image layout dir,
// unless the layout holds it already. It writes a temporary file and renames it into place once
// its bytes match desc's digest and size, so the layout never holds a blob of other bytes than its
// name, and a blob it holds was checked when it was written. ctx ending stops the copy.
func WriteBlob(ctx context.Context, dir string, desc v1.Descriptor, open func() (io.ReadCloser, error)) error {
	d := desc.Digest
	if d.Algorithm != "sha256" {
		return fmt.Errorf("blob %s: a layout's blobs are checked by sha256 digests alone", d)
	}
	if HasBlob(dir, d) {
		return nil
	}
	path := filepath.Join(dir, "blobs", d.Algorithm, d.Hex)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+d.Hex)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), ctxReader{ctx, rc})
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("blob %s: %w", d, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != d.Hex || n != desc.Size {
		return fmt.Errorf("blob %s: read %d bytes of the digest sha256:%s, not the %d bytes its descriptor names", d, n, got, desc.Size)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// finishLayout narrows the modes of a layout written in tmp: layout.Write and AppendDescriptor
// write index.json and oci-layout world-writable, and a layout is read-only once written, so
// narrow them before the layout becomes visible.
func finishLayout(tmp string) error {
	for _, name := range []string{"oci-layout", "index.json"} {
		if err := os.Chmod(filepath.Join(tmp, name), 0o644); err != nil {
			return err
		}
	}
	return os.Chmod(tmp, 0o755)
}

// ctxReader fails once ctx ends, so that Ctrl-C stops the copy of a store of gigabytes.
type ctxReader struct {
	ctx context.Context
	io.ReadCloser
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadCloser.Read(p)
}

// VerifiedReader reads a layer's content and hashes every byte read through it. Verify then
// checks that it read exactly the bytes the layer's Digest and Size name. A layout's blob store
// does not check a blob against the digest its file name is, so a local layer needs this as much
// as a remote one. WriteBlob and io.Copy ignore the error of Close, so call Verify once the copy
// and closing its destination succeeded.
type VerifiedReader struct {
	io.ReadCloser
	hash hash.Hash
	n    int64
	want v1.Hash
	size int64
}

// NewVerifiedReader is a VerifiedReader of the layer l's content.
func NewVerifiedReader(l v1.Layer) (*VerifiedReader, error) {
	want, err := l.Digest()
	if err != nil {
		return nil, err
	}
	size, err := l.Size()
	if err != nil {
		return nil, err
	}
	rc, err := l.Compressed()
	if err != nil {
		return nil, err
	}
	return &VerifiedReader{ReadCloser: rc, hash: sha256.New(), want: want, size: size}, nil
}

func (v *VerifiedReader) Read(p []byte) (int, error) {
	n, err := v.ReadCloser.Read(p)
	v.hash.Write(p[:n])
	v.n += int64(n)
	return n, err
}

// Verify fails unless the VerifiedReader read exactly the bytes of its layer's Digest and Size.
func (v *VerifiedReader) Verify() error {
	if v.n != v.size {
		return fmt.Errorf("read %d bytes, not the %d its descriptor names", v.n, v.size)
	}
	got := v1.Hash{Algorithm: v.want.Algorithm, Hex: hex.EncodeToString(v.hash.Sum(nil))}
	if got != v.want {
		return fmt.Errorf("read a blob of digest %s, not %s", got, v.want)
	}
	return nil
}

// ReadLayout reads the chalkos image of the OCI image layout at dir, as WriteLayout writes it:
// index.json names the image's root manifest first and the manifests that refer to it after it,
// in its format's order, and nothing else. It checks each manifest and config against their
// digests; VerifiedReader checks the layers.
func ReadLayout(ctx context.Context, dir string) (*Manifests, error) {
	p, err := layout.FromPath(dir)
	if err != nil {
		return nil, err
	}
	index, err := p.ImageIndex()
	if err != nil {
		return nil, err
	}
	im, err := index.IndexManifest()
	if err != nil {
		return nil, err
	}
	if len(im.Manifests) == 0 {
		return nil, fmt.Errorf("%s names no manifest in its index.json", dir)
	}
	s := LayoutStore(index)
	root, err := s.Image(ctx, im.Manifests[0].Digest)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	ms, err := Resolve(ctx, s, root)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	want, err := ms.Descriptors()
	if err != nil {
		return nil, err
	}
	if !slices.EqualFunc(im.Manifests, want, func(a, b v1.Descriptor) bool { return a.Digest == b.Digest }) {
		return nil, fmt.Errorf("%s names %d manifests in its index.json, %s; an image of the %s format names %d, %s, in that order", dir, len(im.Manifests), digests(im.Manifests), ms.Format.Name(), len(want), digests(want))
	}
	return ms, nil
}

// digests lists the descriptors' digests, for an error.
func digests(descs []v1.Descriptor) string {
	var s []string
	for _, d := range descs {
		s = append(s, d.Digest.String())
	}
	return strings.Join(s, ", ")
}

// checkBlobDigest fails unless data is exactly size bytes whose digest is want.
func checkBlobDigest(data []byte, want v1.Hash, size int64) error {
	got, n, err := v1.SHA256(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("is %d bytes, not the %d its descriptor names", n, size)
	}
	if got != want {
		return fmt.Errorf("hashes to %s, not %s", got, want)
	}
	return nil
}
