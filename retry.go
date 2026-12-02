package tabula

import (
	"context"
	"errors"
	"time"
)

type RetryConfig struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	ShouldRetry func(error) bool
	Sleep       func(context.Context, time.Duration) error
}

func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrSerialization) || errors.Is(err, ErrDeadlock) {
		return true
	}
	switch SQLState(err) {
	case "40001", "40P01":
		return true
	}
	return false
}

func Retry(ctx context.Context, cfg RetryConfig, fn func(context.Context) error) error {
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	delay := cfg.BaseDelay
	if delay <= 0 {
		delay = 25 * time.Millisecond
	}
	maxDelay := cfg.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 500 * time.Millisecond
	}
	shouldRetry := cfg.ShouldRetry
	if shouldRetry == nil {
		shouldRetry = IsRetryable
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == maxAttempts || !shouldRetry(err) {
			return err
		}
		wait := min(delay, maxDelay)
		if sleepErr := sleepFn(ctx, wait); sleepErr != nil {
			return sleepErr
		}
		delay = wait + min(wait, maxDelay-wait)
	}
	return lastErr
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
