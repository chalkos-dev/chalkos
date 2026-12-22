package chalkbuild

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

// The annotations of an image's entry in a copy directory's index.json: the name it was copied
// by, as containerd's image import reads it, and the tag alone, as the OCI image layout defines
// it.
const (
	nameAnnotation = "io.containerd.image.name"
	tagAnnotation  = "org.opencontainers.image.ref.name"
)

// copier copies images from a directory or their registries to directories and registries.
type copier struct {
	reg       Registry
	from      string
	to        []string
	allowTags bool
	stdout    io.Writer
	stderr    io.Writer
}

func copyCommand() *cobra.Command {
	var c copier
	var refsFile string
	cmd := &cobra.Command{
		Use:     "copy --to <dir or registry> [--from <dir>] [<reference>...]",
		Short:   "Copy container images by digest between registries and a directory",
		Long:    copyLong,
		Example: copyExample,
		RunE: func(cmd *cobra.Command, args []string) error {
			refs, err := readRefs(cmd.InOrStdin(), refsFile, args)
			if err != nil {
				return err
			}
			c.stdout, c.stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
			return c.run(cmd.Context(), refs)
		},
	}
	cmd.Flags().StringArrayVar(&c.to, "to", nil, "directory or registry host to copy to; repeat it for several")
	cmd.Flags().StringVar(&c.from, "from", "", "directory to copy from, as copy writes it, in place of the references' registries")
	cmd.Flags().StringVar(&refsFile, "refs", "", "file of references to copy, one per line, or - for standard input")
	cmd.Flags().BoolVar(&c.allowTags, "allow-tags", false, "copy a reference without a digest, as the digest its tag names now")
	c.reg.AddFlags(cmd.Flags())
	_ = cmd.MarkFlagRequired("to")
	return cmd
}

// readRefs is the references of the file, or of stdin for -, one per line, skipping blank lines
// and comments, followed by args.
func readRefs(stdin io.Reader, file string, args []string) ([]string, error) {
	var refs []string
	if file != "" {
		r := stdin
		if file != "-" {
			f, err := os.Open(file)
			if err != nil {
				return nil, fmt.Errorf("--refs: %w", err)
			}
			defer f.Close()
			r = f
		}
		s := bufio.NewScanner(r)
		for s.Scan() {
			if line := strings.TrimSpace(s.Text()); line != "" && !strings.HasPrefix(line, "#") {
				refs = append(refs, line)
			}
		}
		if err := s.Err(); err != nil {
			return nil, fmt.Errorf("--refs: %w", err)
		}
	}
	refs = append(refs, args...)
	if len(refs) == 0 {
		return nil, cli.Usagef("no reference to copy: name one, or a file of them with --refs")
	}
	return refs, nil
}

// imageRef is a reference as copy takes it: a repository with a tag, a digest or both.
type imageRef struct {
	repo   name.Repository
	tag    string
	digest string
}

func parseImageRef(s string) (imageRef, error) {
	base, digest, _ := strings.Cut(s, "@")
	var tag string
	if i := strings.LastIndex(base, ":"); i > strings.LastIndex(base, "/") {
		base, tag = base[:i], base[i+1:]
	}
	repo, err := name.NewRepository(base, name.StrictValidation)
	if err == nil && tag != "" {
		_, err = name.NewTag(base+":"+tag, name.StrictValidation)
	}
	if err == nil && digest != "" {
		_, err = name.NewDigest(base+"@"+digest, name.StrictValidation)
	}
	if err == nil && tag == "" && digest == "" {
		err = errors.New("it names no tag or digest")
	}
	if err != nil {
		return imageRef{}, fmt.Errorf("%q is no image reference: %w", s, err)
	}
	return imageRef{repo: repo, tag: tag, digest: digest}, nil
}

// path is the registry and repository, with Docker Hub as docker.io, as a cluster registry and
// containerd name it.
func (r imageRef) path() string {
	reg := r.repo.RegistryStr()
	if reg == name.DefaultRegistry {
		reg = "docker.io"
	}
	return reg + "/" + r.repo.RepositoryStr()
}

// name is the path and the tag, if r has one.
func (r imageRef) name() string {
	if r.tag == "" {
		return r.path()
	}
	return r.path() + ":" + r.tag
}

func (r imageRef) String() string {
	if r.digest == "" {
		return r.name()
	}
	return r.name() + "@" + r.digest
}

// ref is r on its own registry, by tag where it has one, else by digest.
func (r imageRef) ref() name.Reference {
	if r.tag != "" {
		return r.repo.Tag(r.tag)
	}
	return r.repo.Digest(r.digest)
}

// on is r below the registry host, by tag where it has one, else by digest.
func (r imageRef) on(host string) (name.Reference, error) {
	if strings.Contains(r.repo.RegistryStr(), ":") {
		return nil, fmt.Errorf("%s names its registry with a port, which no repository below another registry may", r)
	}
	if r.tag != "" {
		return name.NewTag(host+"/"+r.path()+":"+r.tag, name.StrictValidation)
	}
	return name.NewDigest(host+"/"+r.path()+"@"+r.digest, name.StrictValidation)
}

// image is an image or an index, as copy reads it from a registry or a directory.
type image struct {
	desc  v1.Descriptor
	index v1.ImageIndex
	img   v1.Image
	// chalkos is the chalkos image whose root manifest img is, with every manifest of its format,
	// which copy copies together; nil for an index or an image of no chalkos format, which copy
	// copies as it is.
	chalkos *ociimage.Manifests
	// children are the chalkos images of an index, which copy copies with every manifest of their
	// formats before the index itself.
	children []*ociimage.Manifests
}

// readError is the error of reading the image a reference names, from its registry or from the
// --from directory dir.
type readError struct {
	ref imageRef
	dir string
	err error
}

func (e *readError) Error() string {
	if e.dir == "" {
		return fmt.Sprintf("read %s: %v", e.ref, e.err)
	}
	return fmt.Sprintf("read %s from %s: %v", e.ref, e.dir, e.err)
}

func (e *readError) Unwrap() error { return e.err }

// chalkosOf is the chalkos image whose root manifest is img, resolved through its format from s,
// where img was read; nil for an image that names no chalkos format. A chalkos image that does not
// resolve, such as a container image without its contract, fails.
func chalkosOf(ctx context.Context, s ociimage.Store, img v1.Image) (*ociimage.Manifests, error) {
	ms, err := ociimage.Resolve(ctx, s, img)
	if errors.Is(err, ociimage.ErrNotChalkos) {
		return nil, nil
	}
	return ms, err
}

// chalkosIn returns the chalkos images of the index idx and of the indexes in it, each once, resolved
// from s, where idx was read. A chalkos image that does not resolve fails.
func chalkosIn(ctx context.Context, s ociimage.Store, idx v1.ImageIndex) ([]*ociimage.Manifests, error) {
	var found []*ociimage.Manifests
	checked := map[v1.Hash]bool{}
	var walk func(v1.ImageIndex) error
	walk = func(idx v1.ImageIndex) error {
		im, err := idx.IndexManifest()
		if err != nil {
			return err
		}
		for _, d := range im.Manifests {
			if checked[d.Digest] {
				continue
			}
			checked[d.Digest] = true
			switch {
			case d.MediaType.IsIndex():
				child, err := idx.ImageIndex(d.Digest)
				if err == nil {
					err = walk(child)
				}
				if err != nil {
					return err
				}
			case d.MediaType.IsImage():
				img, err := idx.Image(d.Digest)
				if err != nil {
					return err
				}
				ms, err := chalkosOf(ctx, s, img)
				if err != nil {
					return fmt.Errorf("the index holds %s: %w", d.Digest, err)
				}
				if ms != nil {
					found = append(found, ms)
				}
			}
		}
		return nil
	}
	return found, walk(idx)
}

// describe is how copy's output names a chalkos image's format and referrers, or the architectures
// of an index of chalkos images; empty for anything else.
func describe(m image) (string, error) {
	if len(m.children) > 0 {
		var names []string
		for _, ms := range m.children {
			names = append(names, ms.Header.Architecture)
		}
		return fmt.Sprintf(" (index of chalkos images for %s)", strings.Join(names, ", ")), nil
	}
	if m.chalkos == nil || len(m.chalkos.Referrers) == 0 {
		return "", nil
	}
	descs, err := m.chalkos.Descriptors()
	if err != nil {
		return "", err
	}
	word := "referrer"
	if len(descs) > 2 {
		word = "referrers"
	}
	var ds []string
	for _, d := range descs[1:] {
		ds = append(ds, d.Digest.String())
	}
	return fmt.Sprintf(" (%s format, %s %s)", m.chalkos.Format.Name(), word, strings.Join(ds, ", ")), nil
}

func (c copier) run(ctx context.Context, refs []string) error {
	var src v1.ImageIndex
	if c.from != "" {
		p, err := layout.FromPath(c.from)
		if err == nil {
			src, err = p.ImageIndex()
		}
		if err != nil {
			return fmt.Errorf("--from %s is no directory copy wrote: %w", c.from, err)
		}
	}
	failed := 0
	// fail counts the copies err fails and prints it, with what to do about it, as chalkbuild
	// prints a command's error.
	fail := func(copies int, err error) {
		failed += copies
		fmt.Fprintln(c.stderr, err)
		if h := hint(err); h != "" {
			fmt.Fprintf(c.stderr, "chalkbuild: %s\n", h)
		}
	}
	for _, s := range refs {
		r, err := parseImageRef(s)
		if err != nil {
			fail(len(c.to), err)
			continue
		}
		if r.digest == "" && !c.allowTags {
			fail(len(c.to), fmt.Errorf("%s names no digest; pin it as %s@sha256:<digest>, or give --allow-tags to copy what the tag names now", s, s))
			continue
		}
		var m image
		if src != nil {
			m, err = fromDir(ctx, src, r)
		} else {
			m, err = fromRegistry(ctx, r)
		}
		var what string
		if err == nil {
			what, err = describe(m)
		}
		if err != nil {
			fail(len(c.to), &readError{ref: r, dir: c.from, err: err})
			continue
		}
		if r.digest == "" {
			r.digest = m.desc.Digest.String()
			fmt.Fprintf(c.stdout, "resolved %s to %s\n", s, r)
		}
		for _, to := range c.to {
			present, err := c.copyTo(ctx, to, r, m)
			switch {
			case err != nil:
				fail(1, err)
			case present:
				fmt.Fprintf(c.stdout, "%s holds %s already\n", to, r)
			default:
				fmt.Fprintf(c.stdout, "copied %s%s to %s\n", r, what, to)
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d copies failed", failed, len(refs)*len(c.to))
	}
	return nil
}

// fromRegistry reads the image or index r names from its registry, with the credentials of
// docker's config, and a chalkos image with every manifest of its format.
func fromRegistry(ctx context.Context, r imageRef) (image, error) {
	// A reference with a tag and a digest is read by its digest.
	ref := r.ref()
	if r.digest != "" {
		ref = r.repo.Digest(r.digest)
	}
	s, err := ociimage.KeychainSource(ref.String())
	if err != nil {
		return image{}, err
	}
	ref, opts, err := ociimage.Remote(ref, s)
	if err != nil {
		return image{}, err
	}
	desc, err := remote.Get(ref, append(opts, remote.WithContext(ctx))...)
	if err != nil {
		return image{}, err
	}
	m := image{desc: desc.Descriptor}
	switch {
	case desc.MediaType.IsIndex():
		if m.index, err = desc.ImageIndex(); err == nil {
			m.children, err = chalkosIn(ctx, ociimage.RemoteStore(ref.Context(), opts), m.index)
		}
	case desc.MediaType.IsImage():
		if m.img, err = desc.Image(); err == nil {
			m.chalkos, err = chalkosOf(ctx, ociimage.RemoteStore(ref.Context(), opts), m.img)
		}
	default:
		err = fmt.Errorf("it is a %s, neither an image nor an index", desc.MediaType)
	}
	return m, err
}

// fromDir finds the image or index r names in the index of a copy directory: by its digest, or by
// its name for a reference by tag alone. It finds a chalkos image's other manifests by their
// entries in the index.
func fromDir(ctx context.Context, src v1.ImageIndex, r imageRef) (image, error) {
	im, err := src.IndexManifest()
	if err != nil {
		return image{}, err
	}
	for _, d := range im.Manifests {
		if r.digest != "" && d.Digest.String() != r.digest || r.digest == "" && d.Annotations[nameAnnotation] != r.name() {
			continue
		}
		m := image{desc: d}
		switch {
		case d.MediaType.IsIndex():
			if m.index, err = src.ImageIndex(d.Digest); err == nil {
				m.children, err = chalkosIn(ctx, ociimage.LayoutStore(src), m.index)
			}
		case d.MediaType.IsImage():
			if m.img, err = src.Image(d.Digest); err == nil {
				m.chalkos, err = chalkosOf(ctx, ociimage.LayoutStore(src), m.img)
			}
		default:
			err = fmt.Errorf("it is a %s, neither an image nor an index", d.MediaType)
		}
		return m, err
	}
	return image{}, errors.New("the directory does not hold it")
}

// copyTo copies m, which r names, to the directory or registry to, and reports whether it was
// there already. A chalkos image goes to a registry as chalkbuild push pushes it, every manifest
// of its format with the tag last, and into a directory as ociimage.AppendLayout adds it.
func (c copier) copyTo(ctx context.Context, to string, r imageRef, m image) (bool, error) {
	wrap := func(err error) error { return fmt.Errorf("copy %s to %s: %w", r, to, err) }
	if !isRegistry(to) {
		present, err := toDir(ctx, to, r, m)
		if err != nil {
			return false, wrap(err)
		}
		return present, nil
	}
	target, err := r.on(to)
	if err != nil {
		return false, wrap(err)
	}
	s, err := c.reg.Source(target.String())
	if err != nil {
		return false, wrap(err)
	}
	dest, opts, err := ociimage.Remote(target, s)
	if err != nil {
		return false, wrap(err)
	}
	opts = append(opts, remote.WithContext(ctx))
	if present, err := holds(ctx, dest, opts, m); err != nil || present {
		if err != nil {
			err = wrap(err)
		}
		return present, err
	}
	switch {
	case m.chalkos != nil:
		// Push's errors name the reference it pushes to.
		_, err := c.reg.Push(ctx, m.chalkos, target.String())
		return false, err
	case m.index != nil:
		// The images go first, each by its digest, so that the tag never names an incomplete one.
		for _, ms := range m.children {
			root, err := ms.Root.Digest()
			if err != nil {
				return false, wrap(err)
			}
			if _, err := c.reg.Push(ctx, ms, target.Context().Digest(root.String()).String()); err != nil {
				return false, err
			}
		}
		err = remote.WriteIndex(dest, m.index, opts...)
	default:
		err = remote.Write(dest, m.img, opts...)
	}
	if err != nil {
		return false, wrap(err)
	}
	return false, nil
}

// holds reports whether the registry holds m as dest names it: dest names m's manifest, and
// the registry lists and serves the referrers of each chalkos image m is or holds.
func holds(ctx context.Context, dest name.Reference, opts []remote.Option, m image) (bool, error) {
	d, err := remote.Head(dest, opts...)
	if te, ok := errors.AsType[*transport.Error](err); ok && te.StatusCode == 404 {
		return false, nil
	}
	if err != nil || d.Digest != m.desc.Digest {
		return false, err
	}
	images := m.children
	if m.chalkos != nil {
		images = append(images, m.chalkos)
	}
	for _, ms := range images {
		if ok, err := ms.Referred(ctx, ociimage.RemoteStore(dest.Context(), opts)); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// isRegistry reports whether a --to names a registry host, with a port, a dot or as localhost,
// and no slash, rather than a directory.
func isRegistry(to string) bool {
	if strings.Contains(to, "/") {
		return false
	}
	if _, err := name.NewRegistry(to, name.StrictValidation); err != nil {
		return false
	}
	return strings.ContainsAny(to, ":.") || to == "localhost"
}

// toDir writes m into the OCI image layout dir, creating it, with its manifests as the source
// serves them and its blobs each checked against its digest, and names it in the layout's
// index.json by r, which it writes once. A chalkos image goes in as ociimage.AppendLayout adds
// it: its referrers' entries have their artifact type and no name, so containerd's image import
// leaves them out unless it imports unnamed entries too. It reports whether the layout held m
// already: the entry and its manifests.
func toDir(ctx context.Context, dir string, r imageRef, m image) (bool, error) {
	if _, err := layout.FromPath(dir); err != nil {
		if entries, rerr := os.ReadDir(dir); rerr == nil && len(entries) > 0 {
			return false, fmt.Errorf("%s holds files but no OCI image layout", dir)
		}
		if _, err := layout.Write(dir, empty.Index); err != nil {
			return false, err
		}
	}
	annotations := map[string]string{nameAnnotation: r.name()}
	if r.tag != "" {
		annotations[tagAnnotation] = r.tag
	}
	if m.chalkos != nil {
		added, err := ociimage.AppendLayout(ctx, m.chalkos, dir, annotations)
		return !added, err
	}
	added := false
	for _, ms := range m.children {
		// The entry has no name: it lets --from find the image's referrers.
		a, err := ociimage.AppendLayout(ctx, ms, dir, nil)
		if err != nil {
			return false, err
		}
		added = added || a
	}
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return false, err
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return false, err
	}
	held := slices.ContainsFunc(im.Manifests, func(d v1.Descriptor) bool {
		return d.Digest == m.desc.Digest && d.Annotations[nameAnnotation] == r.name()
	})
	switch {
	case !held:
	case m.index != nil:
		held = ociimage.HasBlob(dir, m.desc.Digest)
	default:
		if held, err = ociimage.HasImageBlobs(dir, m.img); err != nil {
			return false, err
		}
	}
	if held {
		return !added, nil
	}
	if m.index != nil {
		err = writeIndex(ctx, dir, m.index, map[v1.Hash]bool{})
	} else {
		err = ociimage.WriteImage(ctx, dir, m.img)
	}
	if err != nil {
		return false, err
	}
	return false, ociimage.AddIndexEntries(dir, v1.Descriptor{MediaType: m.desc.MediaType, Digest: m.desc.Digest, Size: m.desc.Size, Annotations: annotations})
}

// writeIndex writes an index's children, then the index's manifest, into the layout dir, each
// manifest once, passing over those of written, which it adds to.
func writeIndex(ctx context.Context, dir string, idx v1.ImageIndex, written map[v1.Hash]bool) error {
	im, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	for _, d := range im.Manifests {
		if written[d.Digest] {
			continue
		}
		written[d.Digest] = true
		switch {
		case d.MediaType.IsIndex():
			child, err := idx.ImageIndex(d.Digest)
			if err == nil {
				err = writeIndex(ctx, dir, child, written)
			}
			if err != nil {
				return err
			}
		case d.MediaType.IsImage():
			child, err := idx.Image(d.Digest)
			if err == nil {
				err = ociimage.WriteImage(ctx, dir, child)
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("the index holds a %s, neither an image nor an index", d.MediaType)
		}
	}
	raw, err := idx.RawManifest()
	if err != nil {
		return err
	}
	d, err := idx.Digest()
	if err != nil {
		return err
	}
	return ociimage.WriteBlob(ctx, dir, v1.Descriptor{Digest: d, Size: int64(len(raw))}, ociimage.BytesOpener(raw))
}
