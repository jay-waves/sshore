package main

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestCancelDuringForwardBackoffPreventsReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		service := resourceService{log: io.Discard}
		attempts := 0
		done := make(chan error, 1)
		go func() {
			done <- service.retryForward(ctx, 1, func(bool) (bool, error) {
				attempts++
				return true, io.EOF // An established forward lost its connection.
			})
		}()

		// The first retry is due in one second. Cancel halfway through its delay.
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if attempts != 1 {
			t.Fatalf("attempts before cancellation = %d, want 1", attempts)
		}
		select {
		case err := <-done:
			t.Fatalf("forward exited before cancellation: %v", err)
		default:
		}
		before := time.Now()
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if attempts != 1 || time.Since(before) != 0 {
			t.Fatalf("stopping took %v and made %d total attempts", time.Since(before), attempts)
		}
	})
}
