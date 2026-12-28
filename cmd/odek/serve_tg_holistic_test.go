//go:build linux || darwin

package main

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	golangws "golang.org/x/net/websocket"
)

func TestWriteWSJSONErrReturnsErrorOnDeadConn(t *testing.T) {
	srv := httptest.NewServer(golangws.Handler(func(conn *golangws.Conn) {
		_ = connWriter(conn)
		releaseConnWriter(conn)
		err := writeWSJSONErr(conn, map[string]any{"type": "approval_request"})
		if err == nil {
			t.Error("expected error from writeWSJSONErr on dead connection, got nil")
		}
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	c, err := golangws.Dial(wsURL, "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var buf [1]byte
	_, _ = c.Read(buf[:])
}

func TestTelegramWakeControllerFireRechecksDoneAfterIdle(t *testing.T) {
	var dispatched atomic.Int32
	const chatID int64 = 999999
	ctl := newTGWakeController(chatID, 5*time.Millisecond, 10, 200*time.Millisecond, func(int64, string) {
		dispatched.Add(1)
	})
	// Hold the chat busy while fire() enters chatIsIdle, stop the controller
	// mid-wait, then release the chat lock so chatIsIdle returns true.
	slot := pinChat(chatID)
	slot.mu.Lock()
	ctl.mu.Lock()
	ctl.pending = 1
	ctl.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ctl.fire()
	}()
	time.Sleep(25 * time.Millisecond)
	ctl.stop()
	unpinChat(chatID, slot)
	<-done

	if dispatched.Load() != 0 {
		t.Fatalf("wake controller dispatched %d turn(s) after stop()", dispatched.Load())
	}
}
