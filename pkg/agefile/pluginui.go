package agefile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"filippo.io/age/plugin"
)

// PluginUI lets an age plugin talk to the user on the terminal. program is the name of the running
// program, which begins the messages on stderr.
//
// age's own UI turns the echo off to ask for a secret, such as the PIN of a hardware key, or for
// Enter, and then waits even when ctx has ended. readSecret asks for these two instead. It gets ctx
// and must return once that ends, as cli.ReadSecret does. If it returns the error noTerminal, because
// there is no /dev/tty, age asks on standard input. At age's other prompts Ctrl-C is a key, which ends
// them.
func PluginUI(ctx context.Context, program string, stderr io.Writer, readSecret func(ctx context.Context, prompt string) ([]byte, error), noTerminal error) *plugin.ClientUI {
	warn := func(format string, v ...any) {
		fmt.Fprintf(stderr, program+": warning: "+format+"\n", v...)
	}
	ui := plugin.NewTerminalUI(func(format string, v ...any) {
		fmt.Fprintf(stderr, program+": "+format+"\n", v...)
	}, warn)
	ask := func(name, prompt string) (string, error) {
		// The prompt comes from the plugin and must not control the terminal.
		printable := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return unicode.ReplacementChar
			}
			return r
		}, prompt)
		answer, err := readSecret(ctx, printable+" ")
		if err != nil && !errors.Is(err, noTerminal) {
			warn("could not read value for age-plugin-%s: %v", name, err)
		}
		return string(answer), err
	}
	requestValue, confirm := ui.RequestValue, ui.Confirm
	ui.RequestValue = func(name, prompt string, secret bool) (string, error) {
		if !secret {
			return requestValue(name, prompt, secret)
		}
		answer, err := ask(name, prompt)
		if errors.Is(err, noTerminal) {
			return requestValue(name, prompt, secret)
		}
		return answer, err
	}
	ui.Confirm = func(name, prompt, yes, no string) (choseYes bool, err error) {
		if no != "" {
			return confirm(name, prompt, yes, no)
		}
		_, err = ask(name, fmt.Sprintf("%s (press enter for %q)", prompt, yes))
		if errors.Is(err, noTerminal) {
			return confirm(name, prompt, yes, no)
		}
		return err == nil, err
	}
	return ui
}
