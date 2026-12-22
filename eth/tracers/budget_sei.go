package tracers

import (
	"encoding/json"
	"errors"
	"math/big"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
)

// ErrOutputBudgetExceeded is the error a trace fails with once its tracers have recorded more
// bytes than the node allows one trace request.
var ErrOutputBudgetExceeded = errors.New("trace output exceeds the node's byte budget")

// frameOverheadBytes is charged for every call frame and log a tracer records, on top of the
// caller-controlled bytes it carries. It bounds a tracer whose retention grows with the number of
// frames rather than with their size.
const frameOverheadBytes = 256

// OutputBudget bounds the bytes the tracers of one trace request may record. A tracer charges it
// while it records, so a trace stops as it passes the budget rather than once it has allocated
// the whole result.
//
// The tracers a muxTracer builds share the budget of the request that built them, so a mux is
// charged once per child, as it retains once per child, and once more for the mux itself, which
// retains nothing. A mux therefore spends its budget somewhat faster than the bytes it keeps. The
// tracers of the transactions of one block trace share the budget too, so it bounds the call
// rather than each transaction.
//
// The zero value is not usable; call NewOutputBudget. A nil budget is unbounded.
type OutputBudget struct {
	remaining atomic.Int64
}

// NewOutputBudget returns a budget of maxBytes, or nil when maxBytes is not positive, leaving the
// tracers it is given to unbounded.
func NewOutputBudget(maxBytes int64) *OutputBudget {
	if maxBytes <= 0 {
		return nil
	}
	budget := &OutputBudget{}
	budget.remaining.Store(maxBytes)
	return budget
}

// spend charges n bytes and reports whether the budget still holds.
func (b *OutputBudget) spend(n int) bool {
	if b == nil {
		return true
	}
	return b.remaining.Add(-int64(n)) >= 0
}

// budget returns the budget ctx carries, if any.
func (ctx *Context) budget() *OutputBudget {
	if ctx == nil {
		return nil
	}
	return ctx.Budget
}

// withBudget returns tracer with every hook that records caller-controlled bytes charging budget,
// stopping the trace with ErrOutputBudgetExceeded the first time the budget is spent. A hook still
// forwards the frame it was charged for, so that a tracer pairing entries with exits stays
// balanced and the overshoot is one frame rather than a corrupted result.
func withBudget(tracer *Tracer, budget *OutputBudget) *Tracer {
	if budget == nil || tracer == nil || tracer.Hooks == nil {
		return tracer
	}
	var exceeded atomic.Bool
	charge := func(n int) {
		if budget.spend(n) {
			return
		}
		if exceeded.CompareAndSwap(false, true) {
			tracer.Stop(ErrOutputBudgetExceeded)
		}
	}

	hooks := *tracer.Hooks
	if inner := hooks.OnEnter; inner != nil {
		hooks.OnEnter = func(depth int, typ byte, from common.Address, to common.Address, input []byte, gas uint64, value *big.Int) {
			charge(len(input) + frameOverheadBytes)
			inner(depth, typ, from, to, input, gas, value)
		}
	}
	if inner := hooks.OnEnterV2; inner != nil {
		hooks.OnEnterV2 = func(depth int, typ byte, from common.Address, to common.Address, input []byte, gas tracing.Gas, value *big.Int) {
			charge(len(input) + frameOverheadBytes)
			inner(depth, typ, from, to, input, gas, value)
		}
	}
	if inner := hooks.OnExit; inner != nil {
		hooks.OnExit = func(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
			charge(len(output))
			inner(depth, output, gasUsed, err, reverted)
		}
	}
	if inner := hooks.OnExitV2; inner != nil {
		hooks.OnExitV2 = func(depth int, output []byte, gasLeft tracing.Gas, err error, reverted bool) {
			charge(len(output))
			inner(depth, output, gasLeft, err, reverted)
		}
	}
	if inner := hooks.OnLog; inner != nil {
		hooks.OnLog = func(log *types.Log) {
			charge(logBytes(log) + frameOverheadBytes)
			inner(log)
		}
	}

	budgeted := *tracer
	budgeted.Hooks = &hooks
	budgeted.GetResult = func() (json.RawMessage, error) {
		if exceeded.Load() {
			return nil, ErrOutputBudgetExceeded
		}
		return tracer.GetResult()
	}
	return &budgeted
}

// logBytes returns the caller-controlled bytes of log.
func logBytes(log *types.Log) int {
	if log == nil {
		return 0
	}
	return len(log.Data) + len(log.Topics)*common.HashLength
}
