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

const (
	// opcodeStepBytes is charged for every opcode a tracer sees. A tracer that records per step,
	// such as the struct logger, prestateTracer or a JS tracer, retains in proportion to the steps
	// it sees, and no other hook reports them. A tracer that keeps nothing per step is charged all
	// the same, which makes the budget conservative rather than unsound.
	opcodeStepBytes = 16
	// opcodeChargeInterval is how many steps are charged at a time, so that the budget is touched
	// once per interval rather than once per opcode.
	opcodeChargeInterval = 1024
)

// OutputBudget bounds what the tracers of one trace request may record, charged as they record so
// that a trace stops while it passes the budget rather than once it has built its whole result.
// Tracers sharing a Context share a budget, so it bounds a block trace and a muxTracer's children
// together rather than one at a time.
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

// withBudget returns tracer with every hook it records through charging budget, stopping the
// trace with ErrOutputBudgetExceeded the first time the budget is spent. A charged hook still
// forwards its frame, so a tracer pairing entries with exits stays balanced and the overshoot is
// one frame rather than a corrupted result.
//
// The charge follows the hooks rather than what a tracer keeps, so it over-charges a tracer that
// keeps less: a muxTracer pays for itself as well as for each child, and a tracer that records
// nothing per step still pays for its steps.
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
	// A tracer sees opcodes on one goroutine, so the step counter needs no synchronisation.
	steps := 0
	chargeStep := func() {
		steps++
		if steps%opcodeChargeInterval == 0 {
			charge(opcodeChargeInterval * opcodeStepBytes)
		}
	}
	if inner := hooks.OnOpcode; inner != nil {
		hooks.OnOpcode = func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
			chargeStep()
			inner(pc, op, gas, cost, scope, rData, depth, err)
		}
	}
	if inner := hooks.OnOpcodeV2; inner != nil {
		hooks.OnOpcodeV2 = func(pc uint64, op byte, gas, cost tracing.Gas, scope tracing.OpContext, rData []byte, depth int, err error) {
			chargeStep()
			inner(pc, op, gas, cost, scope, rData, depth, err)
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
