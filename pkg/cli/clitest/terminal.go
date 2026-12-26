package clitest

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// Session is a run of a program on a pseudoterminal.
type Session struct {
	Cmd *exec.Cmd
	// Terminal is the side the program reads and writes.
	Terminal *os.File
	// keyboard writes what the user types.
	keyboard *os.File
	screen   *screen
	exited   chan struct{}
}

// screen holds all that the terminal has shown.
type screen struct {
	mutex sync.Mutex
	shown bytes.Buffer
}

func (s *screen) Write(output []byte) (int, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.shown.Write(output)
}

func (s *screen) String() string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.shown.String()
}

// StartOnTerminal runs cmd on a new pseudoterminal and kills it when the test ends. The terminal is
// the controlling terminal of cmd, unless cmd.SysProcAttr says otherwise.
func StartOnTerminal(t *testing.T, cmd *exec.Cmd) *Session {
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

	cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, terminal
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	}
	// A script runs the tests with SIGINT ignored when it starts them with &, and the program would
	// inherit that. A signal the tests catch gets its default action in the program.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	err = cmd.Start()
	signal.Stop(interrupts)
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{Cmd: cmd, Terminal: terminal, keyboard: controller, screen: &screen{}, exited: make(chan struct{})}
	go io.Copy(s.screen, controller)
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

// Type types the keys on the terminal.
func (s *Session) Type(t *testing.T, keys string) {
	t.Helper()
	if _, err := s.keyboard.WriteString(keys); err != nil {
		t.Fatal(err)
	}
}

// Screen returns all that the terminal has shown.
func (s *Session) Screen() string { return s.screen.String() }

// WaitFor waits until the terminal has shown the text.
func (s *Session) WaitFor(t *testing.T, text string) {
	t.Helper()
	testwait.Eventually(t, fmt.Sprintf("the terminal to show %q", text), func() bool { return strings.Contains(s.Screen(), text) })
}

// Exited reports whether the program has ended.
func (s *Session) Exited() bool {
	select {
	case <-s.exited:
		return true
	default:
		return false
	}
}

// Echoes reports whether the terminal shows what the user types.
func (s *Session) Echoes(t *testing.T) bool {
	t.Helper()
	state, err := unix.IoctlGetTermios(int(s.Terminal.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return state.Lflag&unix.ECHO != 0
}

// CheckEnd waits until the program has ended and checks that it exits with the status and leaves the
// terminal echoing.
func (s *Session) CheckEnd(t *testing.T, status int) {
	t.Helper()
	testwait.Eventually(t, "the program to end", s.Exited)
	if got := s.Cmd.ProcessState.ExitCode(); got != status {
		t.Errorf("exit status %d, want %d; the terminal shows:\n%s", got, status, s.Screen())
	}
	if !s.Echoes(t) {
		t.Error("the terminal does not echo after the program has ended")
	}
}
