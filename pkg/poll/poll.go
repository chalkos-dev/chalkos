// Package poll waits for a condition by checking it repeatedly.
package poll

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Until runs check every interval until it passes or timeout is over. A timeout of 0 or less checks
// once.
//
// Each check gets a context that ends at the timeout, so a blocked call cannot exceed it. The
// single check of a timeout of 0 or less gets ctx itself. A Permanent error ends the wait at once.
//
// A failed wait returns the error of the last check. If the timeout cut that check off, it returns
// the error of the one before. If ctx ended the wait, the error includes its cause. If what is not
// empty, the error starts with "waiting for <what>: ".
func Until(ctx context.Context, what string, timeout, interval time.Duration, check func(context.Context) error) error {
	return wait(ctx, what, time.Now().Add(timeout), interval, check)
}

// UntilDone is Until without a timeout. It checks until a check passes or ctx ends.
func UntilDone(ctx context.Context, what string, interval time.Duration, check func(context.Context) error) error {
	return wait(ctx, what, time.Time{}, interval, check)
}

// wait checks until deadline. If deadline is zero, it checks until ctx ends.
func wait(ctx context.Context, what string, deadline time.Time, interval time.Duration, check func(context.Context) error) error {
	checkCtx := ctx
	if !deadline.IsZero() && time.Until(deadline) > 0 {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	var prev error
	for {
		err := check(checkCtx)
		if err == nil {
			return nil
		}
		p, permanent := errors.AsType[Permanent](err)
		// If the timeout cut this check off, the previous error says more. A Permanent error that
		// came before the timeout is still the answer.
		if prev != nil && CutOff(checkCtx) && !CutOff(ctx) && !(permanent && checkCtx.Err() == nil) {
			return named(what, prev)
		}
		if permanent {
			return p.Err
		}
		pause := interval
		l, later := errors.AsType[Later](err)
		if later {
			pause = l.After
		}
		// If the check wants to be retried only after the deadline, there is no further check.
		last := false
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				return named(what, err)
			}
			prev = err
			last = later && pause > left
			pause = min(pause, left)
		}
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(err, cause) {
				err = fmt.Errorf("%w: %w", err, cause)
			}
			return named(what, err)
		case <-time.After(pause):
			if last {
				return named(what, err)
			}
		}
	}
}

func named(what string, err error) error {
	if what == "" {
		return err
	}
	return fmt.Errorf("waiting for %s: %w", what, err)
}

// CutOff reports whether the end of ctx cut off a check that has just returned. ctx is the check's
// context. The error of such a check says nothing about what it looked at. A node gets the deadline
// rounded down to whole milliseconds, so its own deadline_exceeded can arrive just before ctx ends.
func CutOff(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && time.Until(deadline) < time.Millisecond
}

// Permanent wraps a check's error that waiting will not fix.
type Permanent struct{ Err error }

func (p Permanent) Error() string { return p.Err.Error() }

func (p Permanent) Unwrap() error { return p.Err }

// Later wraps a check's error and asks for the next check after After, not after the wait's
// interval. A hook that answers RETRY with a delay does this.
type Later struct {
	Err   error
	After time.Duration
}

func (l Later) Error() string { return l.Err.Error() }

func (l Later) Unwrap() error { return l.Err }

// Sustained tracks a condition over repeated checks. The condition counts once every check during
// Window has found it.
type Sustained struct {
	Window time.Duration
	since  time.Time
}

// Holds records that a check found the condition. It reports whether the condition has held for the
// window since it was first found.
func (s *Sustained) Holds() bool {
	now := time.Now()
	if s.since.IsZero() {
		s.since = now
	}
	return now.Sub(s.since) >= s.Window
}

// Reset records that a check no longer found the condition.
func (s *Sustained) Reset() { s.since = time.Time{} }
