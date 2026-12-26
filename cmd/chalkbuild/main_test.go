package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"filippo.io/age/agessh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/agefile"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// mainEnv makes the test binary run chalkbuild with its arguments.
const mainEnv = "CHALKBUILD_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(mainEnv) != "" {
		main()
	}
	os.Exit(m.Run())
}

// session is a run of chalkbuild that has a pseudoterminal as its controlling terminal.
type session struct {
	cmd *exec.Cmd
	// keyboard writes what the user types.
	keyboard *os.File
	// screen reads what the terminal shows.
	screen *bufio.Reader
	// terminal is the side chalkbuild reads and writes.
	terminal *os.File
	exited   chan struct{}
}

// start runs chalkbuild with the arguments on a new pseudoterminal and kills it when the test ends.
func start(t *testing.T, args ...string) *session {
	t.Helper()
	controller, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { controller.Close() })
	if err := unix.IoctlSetPointerInt(int(controller.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetUint32(int(controller.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close() })

	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), mainEnv+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, terminal
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &session{cmd: cmd, keyboard: controller, screen: bufio.NewReader(controller), terminal: terminal, exited: make(chan struct{})}
	go func() {
		cmd.Wait()
		close(s.exited)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-s.exited
	})
	return s
}

// typeKeys types the keys on the terminal.
func (s *session) typeKeys(t *testing.T, keys string) {
	t.Helper()
	if _, err := s.keyboard.WriteString(keys); err != nil {
		t.Fatal(err)
	}
}

func (s *session) hasExited() bool {
	select {
	case <-s.exited:
		return true
	default:
		return false
	}
}

// echoes reports whether the terminal shows what the user types.
func (s *session) echoes(t *testing.T) bool {
	t.Helper()
	state, err := unix.IoctlGetTermios(int(s.terminal.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return state.Lflag&unix.ECHO != 0
}

// TestInterruptAtThePassphrasePrompt presses Ctrl-C while chalkbuild asks for the passphrase of an
// SSH identity. chalkbuild ends, writes no client file and leaves the terminal echoing.
func TestInterruptAtThePassphrasePrompt(t *testing.T) {
	dir := t.TempDir()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	sshPublic, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	//lint:ignore SA1019 the test encrypts to the SSH key whose passphrase chalkbuild asks for
	recipient, err := agessh.NewEd25519Recipient(sshPublic)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA("test bootstrap", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, err := agefile.Encrypt([]byte(ca.Key), recipient)
	if err != nil {
		t.Fatal(err)
	}
	identity, caFile, keyFile, out := filepath.Join(dir, "id"), filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key.age"), filepath.Join(dir, "client.pem")
	for name, data := range map[string][]byte{identity: pem.EncodeToMemory(block), caFile: []byte(ca.Certificate), keyFile: key} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	s := start(t, "bootstrap-ca", "client", "--ca", caFile, "--ca-key", keyFile, "--identity", identity, "--name", "installer", "--out", out)
	prompt, err := s.screen.ReadString(':')
	if err != nil || !strings.Contains(prompt, "Passphrase for "+identity) {
		t.Fatalf("chalkbuild printed %q, %v; want the prompt", prompt, err)
	}
	testwait.Eventually(t, "the terminal to stop echoing", func() bool { return !s.echoes(t) })
	go io.Copy(io.Discard, s.screen)
	s.typeKeys(t, "\x03")
	testwait.Eventually(t, "chalkbuild to end at Ctrl-C", s.hasExited)
	if status := s.cmd.ProcessState.ExitCode(); status != 1 {
		t.Errorf("exit status %d, want 1", status)
	}
	if !s.echoes(t) {
		t.Error("the terminal does not echo after Ctrl-C")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("%s: %v; want no file", out, err)
	}
}

// TestSecondInterruptKills presses Ctrl-C at a command that reads standard input, which does not
// end with the context. The first press ends the context, and a later one kills chalkbuild.
func TestSecondInterruptKills(t *testing.T) {
	s := start(t, "copy", "--refs", "-", "--to", filepath.Join(t.TempDir(), "images"))
	// The terminal shows the line once it can be read. When it has been read, chalkbuild handles
	// signals.
	s.typeKeys(t, "ghcr.io/example/node-metal:v1\n")
	if _, err := s.screen.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, s.screen)
	testwait.Eventually(t, "chalkbuild to read standard input", func() bool {
		waiting, err := unix.IoctlGetInt(int(s.terminal.Fd()), unix.TIOCINQ)
		if err != nil {
			t.Fatal(err)
		}
		return waiting == 0
	})
	testwait.Eventually(t, "chalkbuild to end at a later Ctrl-C", func() bool {
		s.typeKeys(t, "\x03")
		return s.hasExited()
	})
	if status := s.cmd.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() || status.Signal() != syscall.SIGINT {
		t.Errorf("chalkbuild ended with %v, want SIGINT to kill it", s.cmd.ProcessState)
	}
}
