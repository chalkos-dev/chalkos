package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/term"
)

var (
	// ErrNoTerminal means there is no terminal to ask on.
	ErrNoTerminal = errors.New("there is no terminal")
	// ErrInterrupted means the context ended before the user answered.
	ErrInterrupted = errors.New("interrupted")
)

// ReadSecret asks for a secret on the terminal without echoing it. It returns ErrNoTerminal without
// a terminal and ErrInterrupted once ctx ends.
func ReadSecret(ctx context.Context, prompt string) ([]byte, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, ErrNoTerminal
	}
	defer tty.Close()
	fd := int(tty.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return nil, ErrNoTerminal
	}
	fmt.Fprint(tty, prompt)
	secret, err := ReadInterruptible(ctx, func() ([]byte, error) { return term.ReadPassword(fd) }, func() { term.Restore(fd, state) })
	fmt.Fprintln(tty)
	return secret, err
}

// ReadInterruptible returns the result of read, or ErrInterrupted once ctx ends. A program that
// handles SIGINT itself does not end at Ctrl-C, and a read of the terminal cannot be cancelled. The
// read is therefore abandoned, and restore undoes what it changed on the terminal.
func ReadInterruptible(ctx context.Context, read func() ([]byte, error), restore func()) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := read()
		done <- result{data, err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-ctx.Done():
		restore()
		return nil, ErrInterrupted
	}
}
