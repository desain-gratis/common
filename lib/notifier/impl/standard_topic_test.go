package impl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

const testTimeout = 2 * time.Second

// mustFinish runs fn and fails the test if it does not return within testTimeout.
func mustFinish(t *testing.T, name string, fn func()) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()

	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatalf("%s: stuck, did not return within %v", name, testTimeout)
	}
}

// waitClosed waits until ch is closed, discarding any buffered message.
func waitClosed(t *testing.T, name string, ch <-chan any) {
	t.Helper()

	timeout := time.After(testTimeout)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatalf("%s: listen channel not closed within %v", name, testTimeout)
		}
	}
}

// TestBroadcast_ClosedSubscriberNotStuck:
//  1. a started subscription receives some messages that nobody reads yet,
//     so they sit in its listen channel buffer;
//  2. another subscriber is created and already closed;
//  3. publishing / broadcasting must not get stuck because of the closed subscriber,
//     and the buffered subscription still gets every message.
func TestBroadcast_ClosedSubscriberNotStuck(t *testing.T) {
	ctx := context.Background()
	topic := NewStandardTopic()

	// 1. active subscription, nobody reads Listen() yet
	active, err := topic.Subscribe(NewStandardSubscriber(nil))
	if err != nil {
		t.Fatalf("subscribe active: %v", err)
	}
	active.Start()

	const nBuffered = 10 // well below listenQueueSize, so it only fills the buffer
	for i := 0; i < nBuffered; i++ {
		msg := fmt.Sprintf("msg-%d", i)
		mustFinish(t, "broadcast "+msg, func() {
			if err := topic.Broadcast(ctx, msg); err != nil {
				t.Errorf("broadcast %s: %v", msg, err)
			}
		})
	}

	// 2. already closed subscriber
	closed, err := topic.Subscribe(NewStandardSubscriber(nil))
	if err != nil {
		t.Fatalf("subscribe closed: %v", err)
	}
	closed.Start()
	if err := closed.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// closing twice must be safe too
	if err := closed.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	select {
	case <-closed.Done():
	default:
		t.Fatal("Done() should be closed after Close()")
	}
	// its listener goroutine has fully exited once Listen() is closed
	waitClosed(t, "closed subscriber", closed.Listen())

	// 3a. publishing directly to the closed subscriber returns ErrClosed instead of blocking
	mustFinish(t, "publish to closed subscriber", func() {
		if err := closed.Publish("to-closed"); !errors.Is(err, ErrClosed) {
			t.Errorf("publish to closed subscriber: got %v, want %v", err, ErrClosed)
		}
	})

	// 3b. broadcasting with a closed subscriber around is not stuck
	const lastMsg = "after-close"
	mustFinish(t, "broadcast after close", func() {
		if err := topic.Broadcast(ctx, lastMsg); err != nil {
			t.Errorf("broadcast after close: %v", err)
		}
	})

	// 3c. the active subscription still has every message, in order
	want := make([]string, 0, nBuffered+1)
	for i := 0; i < nBuffered; i++ {
		want = append(want, fmt.Sprintf("msg-%d", i))
	}
	want = append(want, lastMsg)

	for i, w := range want {
		select {
		case got, ok := <-active.Listen():
			if !ok {
				t.Fatalf("message %d: active listen channel closed early", i)
			}
			if got != w {
				t.Fatalf("message %d: got %v, want %v", i, got, w)
			}
		case <-time.After(testTimeout):
			t.Fatalf("message %d: timed out waiting for %q", i, w)
		}
	}

	// closing the active subscription also releases its listener
	if err := active.Close(); err != nil {
		t.Fatalf("close active: %v", err)
	}
	waitClosed(t, "active subscriber", active.Listen())
}

// Same scenario, but the closed subscriber was never started: also must not get stuck.
func TestBroadcast_ClosedNotStartedSubscriberNotStuck(t *testing.T) {
	ctx := context.Background()
	topic := NewStandardTopic()

	closed, err := topic.Subscribe(NewStandardSubscriber(nil))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := closed.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	waitClosed(t, "closed subscriber", closed.Listen())

	mustFinish(t, "publish to closed, not started subscriber", func() {
		if err := closed.Publish("x"); !errors.Is(err, ErrNotStarted) {
			t.Errorf("got %v, want %v", err, ErrNotStarted)
		}
	})

	mustFinish(t, "broadcast", func() {
		if err := topic.Broadcast(ctx, "x"); err != nil {
			t.Errorf("broadcast: %v", err)
		}
	})
}
