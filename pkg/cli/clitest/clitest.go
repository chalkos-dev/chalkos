// Package clitest helps to test the chalkos programs. It checks their cobra command trees and runs
// them on a pseudoterminal, to answer their prompts and to press Ctrl-C.
package clitest

import (
	"testing"

	"github.com/spf13/cobra"
)

// CheckDescribed fails the test for each command in the tree of root that has no short or long
// description or no examples. The help and the reference pages show them. Hidden commands are
// skipped.
func CheckDescribed(t testing.TB, root *cobra.Command) {
	t.Helper()
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		if !cmd.Hidden && (cmd.Short == "" || cmd.Long == "" || cmd.Example == "") {
			t.Errorf("%s lacks a short or long description or examples", cmd.CommandPath())
		}
		for _, c := range cmd.Commands() {
			walk(c)
		}
	}
	walk(root)
}
