package chalkbuild

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

func inspectCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "inspect <layout dir>",
		Short:   "Report the image of an OCI image layout through its format",
		Long:    inspectLong,
		Example: inspectExample,
		Args:    cli.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return inspect(cmd.Context(), cmd.OutOrStdout(), args[0], asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the report as one JSON object")
	return cmd
}

// layoutReport is what inspect reports of a layout's image.
type layoutReport struct {
	Format     string           `json:"format"`
	Manifest   string           `json:"manifest"`
	Referrers  []referrerReport `json:"referrers"`
	SecureBoot bool             `json:"secureBoot"`
}

type referrerReport struct {
	Digest       string `json:"digest"`
	ArtifactType string `json:"artifactType"`
}

// inspect reads the image of the layout dir through its format and prints its format, its root
// manifest's digest, its referrers and whether chalkbuild sign signs it.
func inspect(ctx context.Context, stdout io.Writer, dir string, asJSON bool) error {
	ms, err := ociimage.ReadLayout(ctx, dir)
	if err != nil {
		return err
	}
	descs, err := ms.Descriptors()
	if err != nil {
		return err
	}
	r := layoutReport{Format: ms.Format.Name(), Manifest: descs[0].Digest.String(), Referrers: []referrerReport{}, SecureBoot: ms.Format.SecureBoot()}
	for _, d := range descs[1:] {
		r.Referrers = append(r.Referrers, referrerReport{Digest: d.Digest.String(), ArtifactType: d.ArtifactType})
	}
	if asJSON {
		return json.NewEncoder(stdout).Encode(r)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: an image of the %s format, manifest %s\n", dir, r.Format, r.Manifest)
	for _, ref := range r.Referrers {
		fmt.Fprintf(&b, "  referrer %s, %s\n", ref.Digest, ref.ArtifactType)
	}
	if r.SecureBoot {
		b.WriteString("  boots under Secure Boot: chalkbuild sign signs it\n")
	} else {
		b.WriteString("  boots under no Secure Boot: chalkbuild sign refuses it\n")
	}
	_, err = io.WriteString(stdout, b.String())
	return err
}
