package cli

import (
	"context"
	"errors"
	"testing"
)

func TestReadInterruptible(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	defer close(release)
	restored := false
	done := make(chan error)
	go func() {
		_, err := ReadInterruptible(ctx, func() ([]byte, error) { <-release; return []byte("late"), nil }, func() { restored = true })
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, ErrInterrupted) || !restored {
		t.Errorf("err = %v, restored = %v, want an interruption that restores the terminal", err, restored)
	}

	got, err := ReadInterruptible(context.Background(), func() ([]byte, error) { return []byte("pw"), nil }, func() { t.Error("restored after a completed read") })
	if err != nil || string(got) != "pw" {
		t.Errorf("read = %q, %v", got, err)
	}
}
