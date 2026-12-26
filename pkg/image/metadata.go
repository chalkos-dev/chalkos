package image

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Provenance returns the revision and tag from the metadata.json in dir, which must describe the
// image with the root hash and platform. A raw image may be next to the metadata of another image,
// for example if it and its repart-output.json were copied into the directory of an older build. For
// an image without metadata, such as one built by hand, it returns empty values and no error.
func Provenance(dir string, rootHash []byte, platform string) (revision, tag string, err error) {
	path := filepath.Join(dir, "metadata.json")
	// Lstat tells an image without metadata from a link whose target is gone, which is an error.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	md, err := schema.ParseMetadata(data)
	if err != nil {
		return "", "", err
	}
	if err := md.Describes(hex.EncodeToString(rootHash), platform); err != nil {
		return "", "", fmt.Errorf("%w; rebuild the image or link its directory again", err)
	}
	return md.Revision, md.Tag, nil
}
