// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

var errTestWrite = errors.New("test write failure")

// failingConn is a jsonWriter whose writes always fail.
type failingConn struct {
	closeCalls atomic.Int32
}

func (c *failingConn) writeJSON(context.Context, *jsonrpcMessage, bool) error {
	return errTestWrite
}

func (c *failingConn) writeJSONBatch(context.Context, []*jsonrpcMessage, bool) error {
	return errTestWrite
}

func (c *failingConn) closed() <-chan interface{} { return nil }
func (c *failingConn) remoteAddr() string         { return "" }
func (c *failingConn) close()                     { c.closeCalls.Add(1) }
func (c *failingConn) closeCount() int32          { return c.closeCalls.Load() }

// newSubscriptionTestHandler returns a handler that serves subscriptions on conn.
func newSubscriptionTestHandler(conn jsonWriter) *handler {
	return &handler{
		conn:       conn,
		idgen:      sequentialIDGenerator(),
		log:        log.Root(),
		serverSubs: make(map[ID]*Subscription),
	}
}

func TestNotifierActivateReleasesBuffer(t *testing.T) {
	t.Parallel()

	out := new(bytes.Buffer)
	id := ID("test")
	n := &Notifier{h: &handler{conn: &mockConn{out}}, sub: &Subscription{ID: id}}
	for i := 0; i < 3; i++ {
		if err := n.Notify(id, i); err != nil {
			t.Fatalf("Notify before activation: %v", err)
		}
	}
	if err := n.activate(); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if n.buffer != nil {
		t.Errorf("buffer holds %d notifications after activation, want nil", len(n.buffer))
	}
	if have := strings.Count(out.String(), "\n"); have != 3 {
		t.Errorf("sent %d notifications, want 3", have)
	}
}

func TestNotifierActivateFailure(t *testing.T) {
	t.Parallel()

	id := ID("test")
	n := &Notifier{h: &handler{conn: &failingConn{}}, sub: &Subscription{ID: id}}
	for i := 0; i < 3; i++ {
		if err := n.Notify(id, i); err != nil {
			t.Fatalf("Notify before activation: %v", err)
		}
	}
	if err := n.activate(); !errors.Is(err, errTestWrite) {
		t.Fatalf("activate error: have %v, want %v", err, errTestWrite)
	}
	if n.buffer != nil {
		t.Errorf("buffer holds %d notifications after failed activation, want nil", len(n.buffer))
	}
	if err := n.Notify(id, 3); !errors.Is(err, errTestWrite) {
		t.Errorf("Notify after failed activation: have %v, want %v", err, errTestWrite)
	}
	if n.buffer != nil {
		t.Errorf("Notify after failed activation buffered %d notifications", len(n.buffer))
	}
}

func TestNotifierBufferLimit(t *testing.T) {
	t.Parallel()

	id := ID("test")
	n := &Notifier{h: &handler{conn: &mockConn{new(bytes.Buffer)}}, sub: &Subscription{ID: id}}
	for i := 0; i < maxNotifierBuffer; i++ {
		if err := n.Notify(id, i); err != nil {
			t.Fatalf("Notify %d: %v", i, err)
		}
	}
	if err := n.Notify(id, maxNotifierBuffer); !errors.Is(err, errNotifierBufferFull) {
		t.Fatalf("Notify past the limit: have %v, want %v", err, errNotifierBufferFull)
	}
	if n.buffer != nil {
		t.Errorf("buffer holds %d notifications after overflow, want nil", len(n.buffer))
	}
	if err := n.activate(); !errors.Is(err, errNotifierBufferFull) {
		t.Errorf("activate after overflow: have %v, want %v", err, errNotifierBufferFull)
	}
}

func TestActivateSubscriptionsRemovesFailedSubscription(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		conn      jsonWriter
		notify    int
		wantErr   error
		wantClose bool
	}{
		{"write failure", &failingConn{}, 1, errTestWrite, true},
		{"buffer full", &recordingConn{}, maxNotifierBuffer + 1, errNotifierBufferFull, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newSubscriptionTestHandler(tt.conn)
			n := &Notifier{h: h, namespace: "test"}
			sub := n.CreateSubscription()
			for i := 0; i < tt.notify; i++ {
				n.Notify(sub.ID, i)
			}
			h.addSubscriptions([]*Notifier{n})

			h.activateSubscriptions([]*Notifier{n}, nil)

			if _, ok := h.serverSubs[sub.ID]; ok {
				t.Error("subscription still registered after failed activation")
			}
			select {
			case err := <-sub.Err():
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("subscription error: have %v, want %v", err, tt.wantErr)
				}
			case <-time.After(time.Second):
				t.Fatal("subscription error channel not signalled")
			}
			if _, open := <-sub.Err(); open {
				t.Error("subscription error channel not closed")
			}
			closed := tt.conn.(interface{ closeCount() int32 }).closeCount() > 0
			if closed != tt.wantClose {
				t.Errorf("connection closed: have %v, want %v", closed, tt.wantClose)
			}
		})
	}
}

func TestActivateSubscriptionsEncodingFailureKeepsConnection(t *testing.T) {
	t.Parallel()

	conn := &recordingConn{}
	h := newSubscriptionTestHandler(conn)
	n := &Notifier{h: h, namespace: "test"}
	sub := n.CreateSubscription()
	n.Notify(sub.ID, make(chan int)) // channels cannot be JSON-encoded
	h.addSubscriptions([]*Notifier{n})

	h.activateSubscriptions([]*Notifier{n}, nil)

	if _, ok := h.serverSubs[sub.ID]; ok {
		t.Error("subscription still registered after failed activation")
	}
	var encErr *json.UnsupportedTypeError
	if err := <-sub.Err(); !errors.As(err, &encErr) {
		t.Errorf("subscription error: have %v, want *json.UnsupportedTypeError", err)
	}
	if conn.closeCount() != 0 {
		t.Error("connection closed after an encoding failure")
	}
}

func TestActivateSubscriptionsKeepsActivatedSubscription(t *testing.T) {
	t.Parallel()

	conn := &recordingConn{}
	h := newSubscriptionTestHandler(conn)
	n := &Notifier{h: h, namespace: "test"}
	sub := n.CreateSubscription()
	n.Notify(sub.ID, 1)
	h.addSubscriptions([]*Notifier{n})

	h.activateSubscriptions([]*Notifier{n}, nil)

	if _, ok := h.serverSubs[sub.ID]; !ok {
		t.Error("activated subscription was removed")
	}
	if conn.closeCount() != 0 {
		t.Error("connection closed after successful activation")
	}
}

// recordingConn is a jsonWriter whose writes succeed and which records being closed.
type recordingConn struct {
	mockConn
	closeCalls atomic.Int32
}

func (c *recordingConn) writeJSON(ctx context.Context, msg *jsonrpcMessage, isError bool) error {
	return nil
}

func (c *recordingConn) close()            { c.closeCalls.Add(1) }
func (c *recordingConn) closeCount() int32 { return c.closeCalls.Load() }

// silentSubscriptionService creates subscriptions that send no notifications.
type silentSubscriptionService struct{}

func (silentSubscriptionService) Silent(ctx context.Context) (*Subscription, error) {
	notifier, supported := NotifierFromContext(ctx)
	if !supported {
		return nil, ErrNotificationsUnsupported
	}
	return notifier.CreateSubscription(), nil
}

// newSilentSubscriptionHandler returns a handler that serves silentSubscriptionService
// under the "test" namespace on conn.
func newSilentSubscriptionHandler(t *testing.T, conn jsonWriter) *handler {
	t.Helper()
	reg := new(serviceRegistry)
	if err := reg.registerName("test", silentSubscriptionService{}); err != nil {
		t.Fatal(err)
	}
	h := newHandler(context.Background(), conn, sequentialIDGenerator(), reg, 0, 0, nil, handlerSeiConfig{})
	h.allowSubscribe = true
	return h
}

// TestResponseWriteFailureRemovesSubscription checks that a subscription whose
// subscribe response could not be written is removed and the connection closed, even
// when no notification was buffered.
func TestResponseWriteFailureRemovesSubscription(t *testing.T) {
	t.Parallel()

	subscribe := func(id int) *jsonrpcMessage {
		return &jsonrpcMessage{
			Version: vsn,
			ID:      json.RawMessage(strconv.Itoa(id)),
			Method:  "test" + subscribeMethodSuffix,
			Params:  json.RawMessage(`["silent"]`),
		}
	}
	tests := []struct {
		name   string
		handle func(h *handler)
	}{
		{"single call", func(h *handler) { h.handleMsg(subscribe(1), func() {}) }},
		{"batch", func(h *handler) {
			h.handleBatch([]*jsonrpcMessage{subscribe(1), subscribe(2)}, func() {})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &failingConn{}
			h := newSilentSubscriptionHandler(t, conn)

			tt.handle(h)
			h.callWG.Wait()

			h.subLock.Lock()
			remaining := len(h.serverSubs)
			h.subLock.Unlock()
			if remaining != 0 {
				t.Errorf("%d subscriptions still registered after the response write failed", remaining)
			}
			if conn.closeCount() == 0 {
				t.Error("connection not closed after the response write failed")
			}
		})
	}
}

// TestResponseWrittenKeepsSubscription checks that a subscription whose subscribe
// response was written stays registered.
func TestResponseWrittenKeepsSubscription(t *testing.T) {
	t.Parallel()

	conn := &recordingConn{}
	h := newSilentSubscriptionHandler(t, conn)
	h.handleMsg(&jsonrpcMessage{
		Version: vsn,
		ID:      json.RawMessage("1"),
		Method:  "test" + subscribeMethodSuffix,
		Params:  json.RawMessage(`["silent"]`),
	}, func() {})
	h.callWG.Wait()

	h.subLock.Lock()
	remaining := len(h.serverSubs)
	h.subLock.Unlock()
	if remaining != 1 {
		t.Errorf("%d subscriptions registered, want 1", remaining)
	}
	if conn.closeCount() != 0 {
		t.Error("connection closed after a successful response write")
	}
}
