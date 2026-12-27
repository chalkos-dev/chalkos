package daemon

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/materials/expr"
)

// materialsCommand returns the command chalkd materials check. An image's build runs it on the
// image's secrets.json. Without it, chalkctl would first find a wrong expression when it delivers
// materials to a node.
func materialsCommand() *cobra.Command {
	group := cli.Group(&cobra.Command{Use: "materials", Short: "Check a flavor's declarations of materials"})
	group.AddCommand(&cobra.Command{
		Use:   "check SECRETS.json",
		Short: "Check the CEL expressions of an image's secrets.json",
		Long: "Check that the CEL expressions of the shares and leaves in an image's secrets.json compile and\n" +
			"give the types a delivery needs, and print every problem with the path of its option.",
		Args: cli.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			declarations, err := materials.Decode(data)
			if err != nil {
				return err
			}
			problems, err := expr.Check(declarations)
			if err != nil {
				return err
			}
			for _, problem := range problems {
				fmt.Fprintln(cmd.ErrOrStderr(), problem)
			}
			if len(problems) > 0 {
				return cli.Status(1)
			}
			return nil
		},
	})
	return group
}
