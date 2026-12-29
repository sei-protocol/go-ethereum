// Copyright 2025 The go-ethereum Authors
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
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

// repeatedResponseBytes is what a test_repeat response of length holds: the string and its quotes.
func repeatedResponseBytes(length int) int64 {
	return int64(length) + 2
}

// budgetedServer serves test_repeat over HTTP under a response-byte budget.
func budgetedServer(t *testing.T, budget int64) *Client {
	t.Helper()
	srv := newTestServer()
	srv.SetConcurrentResponseBytes(budget)
	t.Cleanup(srv.Stop)
	httpsrv := httptest.NewServer(srv)
	t.Cleanup(httpsrv.Close)
	client, err := DialHTTP(httpsrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func requireResponseBudgetError(t *testing.T, err error) {
	t.Helper()
	var rpcErr Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != errcodeResponseTooLarge {
		t.Fatalf("want the response-budget error, got %v", err)
	}
}

// A response the budget cannot admit is refused rather than held, and refusing it spends nothing.
func TestServerConcurrentResponseBytesRefusesAResponseOverTheBudget(t *testing.T) {
	t.Parallel()

	const small = 8
	client := budgetedServer(t, repeatedResponseBytes(small))

	var got string
	requireResponseBudgetError(t, client.Call(&got, "test_repeat", "x", small*4))

	if err := client.Call(&got, "test_repeat", "x", small); err != nil {
		t.Fatalf("a response within the budget was refused: %v", err)
	}
	if got != strings.Repeat("x", small) {
		t.Fatalf("got %q", got)
	}
}

// What a call charged is released once it has answered, so calls that each fit are all served.
func TestServerConcurrentResponseBytesReleasesWhenTheCallEnds(t *testing.T) {
	t.Parallel()

	const length = 1024
	client := budgetedServer(t, repeatedResponseBytes(length))

	for i := range 5 {
		var got string
		if err := client.Call(&got, "test_repeat", "x", length); err != nil {
			t.Fatalf("call %d was refused: %v", i, err)
		}
	}
}

// Responses of one batch are held together until the batch answers, so the budget bounds them as a
// whole: those that fit are served, and the rest are refused.
func TestServerConcurrentResponseBytesBoundsABatchHeldTogether(t *testing.T) {
	t.Parallel()

	const length = 1024
	client := budgetedServer(t, 2*repeatedResponseBytes(length))

	batch := make([]BatchElem, 3)
	for i := range batch {
		batch[i] = BatchElem{Method: "test_repeat", Args: []any{"x", length}, Result: new(string)}
	}
	if err := client.BatchCall(batch); err != nil {
		t.Fatalf("batch failed: %v", err)
	}

	for i, elem := range batch[:2] {
		if elem.Error != nil {
			t.Fatalf("response %d of the batch was refused: %v", i, elem.Error)
		}
	}
	requireResponseBudgetError(t, batch[2].Error)
}

// A subscribe answer is never refused: the server has registered the subscription by the time the
// answer exists, so a client refused its ID would be streamed to without knowing it.
func TestServerConcurrentResponseBytesAlwaysAnswersSubscribe(t *testing.T) {
	t.Parallel()

	srv := newTestServer()
	// One byte admits nothing, so a charged subscribe answer would be refused.
	srv.SetConcurrentResponseBytes(1)
	defer srv.Stop()
	httpsrv := httptest.NewServer(srv.WebsocketHandler([]string{"*"}))
	defer httpsrv.Close()

	client, err := DialWebsocket(context.Background(), "ws"+strings.TrimPrefix(httpsrv.URL, "http"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	notifications := make(chan int, 1)
	sub, err := client.Subscribe(context.Background(), "nftest", notifications, "someSubscription", 1, 7)
	if err != nil {
		t.Fatalf("subscribe was refused: %v", err)
	}
	defer sub.Unsubscribe()

	select {
	case got := <-notifications:
		if got != 7 {
			t.Fatalf("got notification %d", got)
		}
	case err := <-sub.Err():
		t.Fatalf("subscription failed: %v", err)
	}
}

// Zero leaves responses unbounded.
func TestServerConcurrentResponseBytesZeroDisablesTheBudget(t *testing.T) {
	t.Parallel()

	client := budgetedServer(t, 0)

	var got string
	if err := client.Call(&got, "test_repeat", "x", 1<<20); err != nil {
		t.Fatalf("a response was refused with the budget disabled: %v", err)
	}
	if len(got) != 1<<20 {
		t.Fatalf("got %d bytes", len(got))
	}
}
