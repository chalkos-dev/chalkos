package cli

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadInterruptible(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	defer close(release)
	done := make(chan error)
	go func() {
		_, err := ReadInterruptible(ctx, func() ([]byte, error) { <-release; return []byte("late"), nil })
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, ErrInterrupted) {
		t.Errorf("err = %v, want an interruption", err)
	}

	got, err := ReadInterruptible(context.Background(), func() ([]byte, error) { return []byte("pw"), nil })
	if err != nil || string(got) != "pw" {
		t.Errorf("read = %q, %v", got, err)
	}
}

func TestReadSecretLine(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		err               error
	}{
		{"a line", "hunter2\nnext\n", "hunter2", nil},
		{"an empty line", "\n", "", nil},
		{"the end of the input after a secret", "hunter2", "hunter2", nil},
		{"the end of the input", "", "", io.EOF},
		{"a carriage return", "hunter2\r\n", "hunter2", nil},
		{"backspaces", "\bhunted\b\b\bter2\n", "hunter2", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readSecretLine(strings.NewReader(tc.input))
			if string(got) != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("readSecretLine(%q) = %q, %v; want %q, %v", tc.input, got, err, tc.want, tc.err)
			}
		})
	}
}
