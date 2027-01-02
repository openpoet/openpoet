package notifications

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// A push service that accepts the connection and never answers must not hold
// the sender: without a limit per attempt, Send only returned when the kernel
// gave the connection up, minutes later.
func TestSendGivesUpOnServerThatNeverAnswers(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var conns atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			defer conn.Close()
		}
	}()

	service := newTestPushService(t)
	service.delivery.attemptTimeout = 300 * time.Millisecond
	sub := testSubscription(t, "http://"+listener.Addr().String()+"/send/a")
	done := make(chan error, 1)
	go func() {
		done <- service.Send(context.Background(), sub, "title", "body", nil, nil)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Send reported success without an answer")
		}
		if got := conns.Load(); got != 3 {
			t.Errorf("%d attempts, want 3", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send is still waiting for a server that never answers")
	}
}
