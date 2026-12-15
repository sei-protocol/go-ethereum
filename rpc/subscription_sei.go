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

// Sei: teardown of server subscriptions whose activation failed, and the bound on
// notifications buffered before activation.

import "errors"

// maxNotifierBuffer is the most notifications a subscription buffers before it is
// activated.
const maxNotifierBuffer = 10000

// errNotifierBufferFull is returned by Notify and activate once a subscription buffered
// maxNotifierBuffer notifications before it was activated.
var errNotifierBufferFull = errors.New("subscription notification buffer full")

// notifierWriteError is a notification send that failed writing to the connection.
type notifierWriteError struct {
	err error
}

func (e *notifierWriteError) Error() string { return e.err.Error() }
func (e *notifierWriteError) Unwrap() error { return e.err }

// fail marks the notifier as unable to deliver notifications and releases its buffer.
// The caller must hold n.mu.
func (n *Notifier) fail(err error) {
	n.failed = err
	n.buffer = nil
}

// activateSubscriptions activates the subscriptions created by a call once its response
// has been written. writeErr is the error from writing that response; when it is set,
// the client never received the subscription IDs and every subscription fails. A
// subscription that fails to activate is removed, and the connection is closed unless
// the failure was a notification that could not be encoded.
func (h *handler) activateSubscriptions(nn []*Notifier, writeErr error) {
	if writeErr != nil {
		for _, n := range nn {
			n.mu.Lock()
			n.fail(&notifierWriteError{writeErr})
			n.mu.Unlock()
		}
	}
	for _, n := range nn {
		err := n.activate()
		if err == nil {
			continue
		}
		h.log.Warn("Subscription activation failed", "err", err)
		if n.sub != nil {
			h.removeServerSubscription(n.sub.ID, err)
		}
		if closesConnection(err) {
			h.closeConn()
		}
	}
}

// closesConnection reports whether an activation failure ends the connection: a failed
// write, or a full buffer, which the client would otherwise never learn of.
func closesConnection(err error) bool {
	var writeErr *notifierWriteError
	return errors.As(err, &writeErr) || errors.Is(err, errNotifierBufferFull)
}

// removeServerSubscription delivers err to the subscription with the given ID, closes
// its error channel and removes it. It does nothing if the subscription is not present.
func (h *handler) removeServerSubscription(id ID, err error) {
	h.subLock.Lock()
	defer h.subLock.Unlock()

	s := h.serverSubs[id]
	if s == nil {
		return
	}
	s.err <- err
	close(s.err)
	delete(h.serverSubs, id)
}

// closeConn closes the handler's connection when it supports closing.
func (h *handler) closeConn() {
	// A failed write leaves a stream connection unusable: a websocket keeps the write
	// error and fails every later write, and a timed-out raw write may have left a partial
	// message. Closing ends the read loop, which cancels the remaining subscriptions.
	if c, ok := h.conn.(interface{ close() }); ok {
		c.close()
	}
}
