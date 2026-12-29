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

// Sei: a server-wide budget on the response bytes held in memory at once. handler.go calls into
// this file at its choke points (handleCallMsg, startCallProc).

// errMsgResponseBudget is reported under errcodeResponseTooLarge, which already names a response the
// server will not hand back; the budget is the other reason for that answer.
const errMsgResponseBudget = "response exceeds concurrent response-byte budget"

// responseBytes is what a response holds in memory: its result, or the error it carries instead.
func responseBytes(resp *jsonrpcMessage) int64 {
	if resp == nil {
		return 0
	}
	return int64(len(resp.Result) + len(resp.Error))
}

// admitResponse charges resp to the server's response-byte budget and records the charge on cp,
// which releases it once the call ends. A response the budget cannot admit is replaced by an
// error, so its bytes are freed at once rather than held for a client that may never read them.
// A response is already built by the time it is charged; what the budget bounds is how many of
// them the server holds while their clients read.
func (h *handler) admitResponse(cp *callProc, msg, resp *jsonrpcMessage) *jsonrpcMessage {
	if h.responseBudget == nil {
		return resp
	}
	// A subscribe answer carries only an ID, and refusing it would leave the client without the ID of a
	// subscription the server has already registered and will stream to. A notification's answer is never
	// written at all, so it holds nothing worth charging.
	if msg.isSubscribe() || msg.isNotification() {
		return resp
	}
	charge := responseBytes(resp)
	if charge == 0 {
		return resp
	}
	if !h.responseBudget.TryAcquire(charge) {
		return msg.errorResponse(&internalServerError{errcodeResponseTooLarge, errMsgResponseBudget})
	}
	cp.responseBytes += charge
	return resp
}

// releaseResponseBytes returns to the budget what cp charged to it.
func (h *handler) releaseResponseBytes(cp *callProc) {
	if h.responseBudget == nil || cp.responseBytes == 0 {
		return
	}
	h.responseBudget.Release(cp.responseBytes)
	cp.responseBytes = 0
}
