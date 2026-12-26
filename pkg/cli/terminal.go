package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

var (
	// ErrNoTerminal means there is no terminal to ask on.
	ErrNoTerminal = errors.New("there is no terminal")
	// ErrInterrupted means the context ended before the user answered.
	ErrInterrupted = errors.New("interrupted")
)

// ReadSecret asks for a secret on the terminal without echoing it. It returns ErrNoTerminal without
// a terminal and ErrInterrupted once ctx ends. It does not ask when ctx has already ended.
func ReadSecret(ctx context.Context, prompt string) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ErrInterrupted
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, ErrNoTerminal
	}
	defer tty.Close()
	fd := int(tty.Fd())
	before, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, ErrNoTerminal
	}
	silent := *before
	silent.Lflag &^= unix.ECHO
	silent.Lflag |= unix.ICANON | unix.ISIG
	silent.Iflag |= unix.ICRNL
	// term.ReadPassword would turn the echo off in the goroutine of the read. An abandoned read could
	// then do so after the echo is back on.
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &silent); err != nil {
		return nil, fmt.Errorf("turn off the terminal's echo: %w", err)
	}
	defer unix.IoctlSetTermios(fd, unix.TCSETS, before)
	fmt.Fprint(tty, prompt)
	secret, err := ReadInterruptible(ctx, func() ([]byte, error) { return readSecretLine(tty) })
	fmt.Fprintln(tty)
	return secret, err
}

// readSecretLine reads a line and returns it without its line break. The end of the input ends a
// line too. A backspace that reaches the program, because the terminal erases with another key,
// removes the byte before it. A carriage return is left out, because input that was typed while the
// shell had the terminal in raw mode still ends its lines with one.
func readSecretLine(terminal io.Reader) ([]byte, error) {
	input := bufio.NewReader(terminal)
	var line []byte
	for {
		key, err := input.ReadByte()
		switch {
		case errors.Is(err, io.EOF) && len(line) > 0:
			return line, nil
		case err != nil:
			return nil, err
		case key == '\n':
			return line, nil
		case key == '\r':
		case key == '\b':
			line = line[:max(len(line)-1, 0)]
		default:
			line = append(line, key)
		}
	}
}

// ReadInterruptible returns the result of read, or ErrInterrupted once ctx ends. A program that
// handles SIGINT itself does not end at Ctrl-C, and a read of the terminal cannot be cancelled. The
// read is therefore abandoned. It must not change the terminal, because nothing would undo that.
func ReadInterruptible(ctx context.Context, read func() ([]byte, error)) ([]byte, error) {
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
		return nil, ErrInterrupted
	}
}
