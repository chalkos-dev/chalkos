package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"filippo.io/age/plugin"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/agefile"
	"github.com/chalkos-dev/chalkos/pkg/cli/clitest"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// mainEnv makes the test binary run chalkbuild with its arguments.
const mainEnv = "CHALKBUILD_TEST_MAIN"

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

// runPlugin runs the age plugin "demo". Like the plugin of a hardware key, it asks for a PIN and
// for a touch before it decrypts. It then asks for a value that is not secret and for a choice
// between two answers.
func runPlugin() int {
	demo, err := plugin.New("demo")
	if err != nil {
		panic(err)
	}
	demo.HandleIdentity(func(key []byte) (age.Identity, error) {
		identity, err := age.ParseHybridIdentity(string(key))
		return pluginIdentity{demo, identity}, err
	})
	return demo.Main()
}

type pluginIdentity struct {
	demo *plugin.Plugin
	key  age.Identity
}

func (i pluginIdentity) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	pin, err := i.demo.RequestValue("PIN of the\x1bdemo key:", true)
	if err != nil {
		return nil, err
	}
	if pin != "1234" {
		return nil, errors.New("wrong PIN")
	}
	if _, err := i.demo.Confirm("touch the demo key", "touched", ""); err != nil {
		return nil, err
	}
	serial, err := i.demo.RequestValue("serial of the demo key:", false)
	if err != nil {
		return nil, err
	}
	if serial != "XK-73" {
		return nil, fmt.Errorf("wrong serial %q", serial)
	}
	skip, err := i.demo.Confirm("skip the demo key", "skip", "use")
	if err != nil {
		return nil, err
	}
	if skip {
		return nil, errors.New("the demo key was skipped")
	}
	return i.key.Unwrap(stanzas)
}

// start runs chalkbuild with the arguments on a new pseudoterminal.
func start(t *testing.T, args ...string) *clitest.Session {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), mainEnv+"=1")
	return clitest.StartOnTerminal(t, cmd)
}

// writeCA writes a Bootstrap CA whose key is encrypted to the recipient. It returns the arguments
// that issue a client of the CA, and the client's file.
func writeCA(t *testing.T, recipient age.Recipient) (clientArgs []string, client string) {
	t.Helper()
	ca, err := pki.NewCA("test bootstrap", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, err := agefile.Encrypt([]byte(ca.Key), recipient)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	caFile, keyFile, client := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key.age"), filepath.Join(dir, "client.pem")
	writeFile(t, caFile, []byte(ca.Certificate))
	writeFile(t, keyFile, key)
	return []string{"bootstrap-ca", "client", "--ca", caFile, "--ca-key", keyFile, "--name", "installer", "--out", client}, client
}

func writeFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// sshIdentity returns an SSH private key with the passphrase, and its recipient.
func sshIdentity(t *testing.T, passphrase string) ([]byte, age.Recipient) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	sshPublic, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	//lint:ignore SA1019 the tests encrypt to the SSH key whose passphrase chalkbuild asks for
	recipient, err := agessh.NewEd25519Recipient(sshPublic)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block), recipient
}

// TestPrompts answers the prompts for an SSH key's passphrase and those of an age plugin, for a PIN,
// for a touch, for a value that is not secret and for a choice. It also presses Ctrl-C at each of
// them instead: chalkbuild ends and writes no client file. The echo is off while a prompt waits, and
// on again in the end. age itself asks for the last two. It shows the value as it is typed.
func TestPrompts(t *testing.T) {
	programs := t.TempDir()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(program, filepath.Join(programs, pluginProgram)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", programs+string(filepath.ListSeparator)+os.Getenv("PATH"))

	sshKey, sshRecipient := sshIdentity(t, "hunter2")
	pluginKey, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	type prompt struct {
		question, answer string
		// byAge is set if age asks, which turns the echo off only after it has printed the question.
		byAge bool
	}
	for _, tc := range []struct {
		name      string
		identity  []byte
		recipient age.Recipient
		prompts   []prompt
	}{
		{"SSH key", sshKey, sshRecipient, []prompt{{question: "Passphrase for ", answer: "hunter2\n"}}},
		{"age plugin", []byte(plugin.EncodeIdentity("demo", []byte(pluginKey.String()))), pluginKey.Recipient(), []prompt{
			{question: "PIN of the\uFFFDdemo key: ", answer: "1234\n"},
			{question: `touch the demo key (press enter for "touched") `, answer: "\n"},
			{question: "serial of the demo key: ", answer: "XK-73\r", byAge: true},
			{question: `skip the demo key (press [1] for "skip" or [2] for "use") `, answer: "2", byAge: true},
		}},
	} {
		for answers := range len(tc.prompts) + 1 {
			name := tc.name + " answered"
			if answers < len(tc.prompts) {
				name = fmt.Sprintf("%s interrupted at prompt %d", tc.name, answers+1)
			}
			t.Run(name, func(t *testing.T) {
				clientArgs, client := writeCA(t, tc.recipient)
				identity := filepath.Join(t.TempDir(), "identity")
				writeFile(t, identity, tc.identity)
				s := start(t, append(clientArgs, "--identity", identity)...)
				for n, p := range tc.prompts {
					s.WaitFor(t, p.question)
					if p.byAge {
						testwait.Eventually(t, "the echo to go off", func() bool { return !s.Echoes(t) })
					} else if s.Echoes(t) {
						t.Errorf("the terminal echoes at the prompt %q", p.question)
					}
					if n == answers {
						s.Type(t, "\x03")
						s.CheckEnd(t, 1)
						if _, err := os.Stat(client); !os.IsNotExist(err) {
							t.Errorf("%s: %v; want no file", client, err)
						}
						return
					}
					s.Type(t, p.answer)
				}
				s.CheckEnd(t, 0)
				if _, err := os.Stat(client); err != nil {
					t.Error(err)
				}
				if tc.name == "age plugin" {
					s.WaitFor(t, "XK-73")
				}
			})
		}
	}
}

// TestInterruptBeforeThePrompt presses Ctrl-C while the command of SOPS_AGE_KEY_CMD runs. chalkbuild
// skips that source and goes on to the default SSH key, but does not ask for its passphrase. The
// command ignores Ctrl-C and ends only when chalkbuild kills it, so the context has ended by then.
func TestInterruptBeforeThePrompt(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	key, recipient := sshIdentity(t, "hunter2")
	writeFile(t, filepath.Join(home, ".ssh", "id_ed25519"), key)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	for _, source := range []string{agefile.KeyEnv, agefile.KeyFileEnv, agefile.SSHKeyFileEnv, agefile.SSHKeyCmdEnv} {
		t.Setenv(source, "")
	}
	t.Setenv(agefile.KeyCmdEnv, `sh -c "trap '' INT; echo waiting for a key >&2; exec sleep 60"`)

	clientArgs, _ := writeCA(t, recipient)
	s := start(t, clientArgs...)
	s.WaitFor(t, "waiting for a key")
	s.Type(t, "\x03")
	s.CheckEnd(t, 1)
	s.WaitFor(t, "failed to obtain passphrase: interrupted")
	if strings.Contains(s.Screen(), "Passphrase for ") {
		t.Errorf("chalkbuild asks for the passphrase after Ctrl-C:\n%s", s.Screen())
	}
}

// TestSecondInterruptKills presses Ctrl-C at a command that reads standard input, which does not
// end with the context. The first press ends the context, and a later one kills chalkbuild.
func TestSecondInterruptKills(t *testing.T) {
	s := start(t, "copy", "--refs", "-", "--to", filepath.Join(t.TempDir(), "images"))
	// The terminal shows the line once it can be read. When it has been read, chalkbuild handles
	// signals.
	s.Type(t, "ghcr.io/example/node-metal:v1\n")
	s.WaitFor(t, "ghcr.io/example/node-metal:v1\r\n")
	testwait.Eventually(t, "chalkbuild to read standard input", func() bool {
		waiting, err := unix.IoctlGetInt(int(s.Terminal.Fd()), unix.TIOCINQ)
		if err != nil {
			t.Fatal(err)
		}
		return waiting == 0
	})
	testwait.Eventually(t, "chalkbuild to end at a later Ctrl-C", func() bool {
		s.Type(t, "\x03")
		return s.Exited()
	})
	if status := s.Cmd.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() || status.Signal() != syscall.SIGINT {
		t.Errorf("chalkbuild ended with %v, want SIGINT to kill it", s.Cmd.ProcessState)
	}
}
