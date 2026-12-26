package agefile

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// PluginUI asks for a secret and for Enter through readSecret, with the context it was given and
// without the control characters of the plugin's prompt. A failed prompt gives a warning that begins
// with the program's name.
func TestPluginUI(t *testing.T) {
	errNoTerminal, errInterrupted := errors.New("no terminal"), errors.New("interrupted")
	ctx, cancel := context.WithCancel(t.Context())
	var stderr strings.Builder
	var prompts []string
	ui := PluginUI(ctx, "chalktest", &stderr, func(ctx context.Context, prompt string) ([]byte, error) {
		if ctx.Err() != nil {
			return nil, errInterrupted
		}
		prompts = append(prompts, prompt)
		return []byte("1234"), nil
	}, errNoTerminal)

	if pin, err := ui.RequestValue("demo", "PIN of the\x1bkey:", true); err != nil || pin != "1234" {
		t.Errorf("RequestValue = %q, %v", pin, err)
	}
	if yes, err := ui.Confirm("demo", "touch the key", "touched", ""); err != nil || !yes {
		t.Errorf("Confirm = %v, %v", yes, err)
	}
	if got, want := strings.Join(prompts, "|"), "PIN of the\uFFFDkey: |touch the key (press enter for \"touched\") "; got != want {
		t.Errorf("prompts = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", &stderr)
	}

	cancel()
	if _, err := ui.RequestValue("demo", "PIN:", true); !errors.Is(err, errInterrupted) {
		t.Errorf("RequestValue after the context ended = %v, want %v", err, errInterrupted)
	}
	if yes, err := ui.Confirm("demo", "touch the key", "touched", ""); yes || !errors.Is(err, errInterrupted) {
		t.Errorf("Confirm after the context ended = %v, %v, want %v", yes, err, errInterrupted)
	}
	warning := "chalktest: warning: could not read value for age-plugin-demo: interrupted\n"
	if got := stderr.String(); got != warning+warning {
		t.Errorf("stderr = %q, want %q twice", got, warning)
	}
}
