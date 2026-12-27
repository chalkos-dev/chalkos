package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
	"filippo.io/age/plugin"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	"github.com/chalkos-dev/chalkos/pkg/cli/clitest"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
)

// mainEnv makes the test binary run chalkctl with its arguments.
const mainEnv = "CHALKCTL_TEST_MAIN"

// pluginProgram is the name under which the test binary runs as the age plugin "demo".
const pluginProgram = "age-plugin-demo"

func TestMain(m *testing.M) {
	switch {
	case filepath.Base(os.Args[0]) == pluginProgram:
		os.Exit(runPlugin())
	case os.Getenv(mainEnv) != "":
		main()
	}
	os.Exit(m.Run())
}

// runPlugin runs the age plugin "demo", which asks for a PIN before it encrypts or decrypts. The data
// of its recipients and identities is a post-quantum age key.
func runPlugin() int {
	demo, err := plugin.New("demo")
	if err != nil {
		panic(err)
	}
	demo.HandleRecipient(func(key []byte) (age.Recipient, error) {
		recipient, err := age.ParseHybridRecipient(string(key))
		return pluginRecipient{demo, recipient}, err
	})
	demo.HandleIdentity(func(key []byte) (age.Identity, error) {
		identity, err := age.ParseHybridIdentity(string(key))
		return pluginIdentity{demo, identity}, err
	})
	return demo.Main()
}

type pluginRecipient struct {
	demo *plugin.Plugin
	key  age.Recipient
}

func (r pluginRecipient) Wrap(fileKey []byte) ([]*age.Stanza, error) {
	if err := askPIN(r.demo); err != nil {
		return nil, err
	}
	return r.key.Wrap(fileKey)
}

type pluginIdentity struct {
	demo *plugin.Plugin
	key  age.Identity
}

func (i pluginIdentity) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	if err := askPIN(i.demo); err != nil {
		return nil, err
	}
	return i.key.Unwrap(stanzas)
}

func askPIN(demo *plugin.Plugin) error {
	pin, err := demo.RequestValue("PIN of the demo key:", true)
	if err == nil && pin != "1234" {
		err = errors.New("wrong PIN")
	}
	return err
}

// command returns chalkctl with the arguments. It has no contexts and an empty working directory, and
// finds the plugin "demo".
func command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	programs := t.TempDir()
	if err := os.Symlink(program, filepath.Join(programs, pluginProgram)); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cmd := exec.Command(program, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), mainEnv+"=1", "HOME="+home, "XDG_CONFIG_HOME="+home, contexts.Env+"=",
		"PATH="+programs+string(filepath.ListSeparator)+os.Getenv("PATH"))
	return cmd
}

// TestContextUsePrompt picks a context at the prompt of context use. It also presses Ctrl-C there
// instead: chalkctl ends and keeps the current context.
func TestContextUsePrompt(t *testing.T) {
	for _, tc := range []struct {
		name, keys, current string
		status              int
	}{
		{"answered", "2\n", "site", 0},
		{"interrupted", "\x03", "lab", 130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := command(t, "context", "use")
			configDir := filepath.Join(t.TempDir(), "chalkos")
			cmd.Env = append(cmd.Env, "XDG_CONFIG_HOME="+filepath.Dir(configDir))
			config, err := contexts.Load(configDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"lab", "site"} {
				if err := config.Set(name, contexts.Context{File: "/srv/" + name + "/chalkos.yaml", Cluster: name}); err != nil {
					t.Fatal(err)
				}
			}
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			s := clitest.StartOnTerminal(t, cmd)
			s.WaitFor(t, "context: ")
			s.Type(t, tc.keys)
			s.CheckEnd(t, tc.status)
			if config, err = contexts.Load(configDir); err != nil {
				t.Fatal(err)
			}
			if config.Current != tc.current {
				t.Errorf("the current context is %s, want %s", config.Current, tc.current)
			}
		})
	}
}

// TestPluginPrompt answers the prompt of an age plugin for a PIN, when chalkctl decrypts the secrets
// file and when it encrypts it. It also presses Ctrl-C there instead: chalkctl ends and writes no
// file. The echo is off while the prompt waits, and on again in the end. Without a controlling
// terminal age asks on standard input.
func TestPluginPrompt(t *testing.T) {
	key, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	secretsFile, identity := filepath.Join(dir, "lab.age"), filepath.Join(dir, "identity")
	secrets := secretstest.Cluster(t, "lab", time.Now())
	encrypted, err := secrets.Encrypt(key.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{secretsFile: encrypted, identity: []byte(plugin.EncodeIdentity("demo", []byte(key.String())))} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	decrypt := []string{"client", "new", "--name", "alice", "--role", "reader", "--secrets", secretsFile, "--identity", identity, "--out", "alice.json"}
	encrypt := []string{"gen", "secrets", "--cluster", "db", "--recipient", plugin.EncodeRecipient("demo", []byte(key.Recipient().String()))}
	for _, tc := range []struct {
		name string
		args []string
		// file is the file the command writes to its working directory.
		file, keys string
		status     int
		// noControl is set if the terminal is only the standard input and output of chalkctl.
		noControl bool
	}{
		{name: "decrypt, answered", args: decrypt, file: "alice.json", keys: "1234\n"},
		{name: "decrypt, interrupted", args: decrypt, file: "alice.json", keys: "\x03", status: 130},
		{name: "decrypt, answered on standard input", args: decrypt, file: "alice.json", keys: "1234\n", noControl: true},
		{name: "encrypt, answered", args: encrypt, file: "db.age", keys: "1234\n"},
		{name: "encrypt, interrupted", args: encrypt, file: "db.age", keys: "\x03", status: 130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := command(t, tc.args...)
			if tc.noControl {
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			}
			s := clitest.StartOnTerminal(t, cmd)
			s.WaitFor(t, "PIN of the demo key: ")
			if !tc.noControl && s.Echoes(t) {
				t.Error("the terminal echoes at the prompt")
			}
			s.Type(t, tc.keys)
			s.CheckEnd(t, tc.status)
			if _, err := os.Stat(filepath.Join(cmd.Dir, tc.file)); (err == nil) != (tc.status == 0) {
				t.Errorf("exit status %d and %s: %v", tc.status, tc.file, err)
			}
		})
	}
}
