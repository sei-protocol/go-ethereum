package tracers

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// countingTracer records how often each budgeted hook reached it, and the last error it was
// stopped with.
type countingTracer struct {
	entered int
	exited  int
	logged  int
	stepped int
	stopped error
}

func (c *countingTracer) tracer() *Tracer {
	return &Tracer{
		Hooks: &tracing.Hooks{
			OnEnter: func(int, byte, common.Address, common.Address, []byte, uint64, *big.Int) { c.entered++ },
			OnExit:  func(int, []byte, uint64, error, bool) { c.exited++ },
			OnLog:   func(*types.Log) { c.logged++ },
			OnOpcode: func(uint64, byte, uint64, uint64, tracing.OpContext, []byte, int, error) {
				c.stepped++
			},
		},
		GetResult: func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil },
		Stop:      func(err error) { c.stopped = err },
	}
}

func TestWithBudgetStopsTheTraceOnceItIsSpent(t *testing.T) {
	counts := &countingTracer{}
	// Room for two frames carrying no input; the third passes the budget.
	tracer := withBudget(counts.tracer(), NewOutputBudget(2*frameOverheadBytes))

	for range 3 {
		tracer.OnEnter(0, 0, common.Address{}, common.Address{}, nil, 0, nil)
	}

	require.ErrorIs(t, counts.stopped, ErrOutputBudgetExceeded)
	require.Equal(t, 3, counts.entered, "a charged frame is still forwarded, so entries stay paired with exits")
	_, err := tracer.GetResult()
	require.ErrorIs(t, err, ErrOutputBudgetExceeded)
}

func TestWithBudgetChargesTheBytesAFrameCarries(t *testing.T) {
	counts := &countingTracer{}
	tracer := withBudget(counts.tracer(), NewOutputBudget(4*frameOverheadBytes))

	// One frame whose input alone passes the budget.
	tracer.OnEnter(0, 0, common.Address{}, common.Address{}, make([]byte, 4*frameOverheadBytes), 0, nil)

	require.ErrorIs(t, counts.stopped, ErrOutputBudgetExceeded)
}

// A tracer that records per step, such as the struct logger or prestateTracer, reports nothing
// through the frame hooks, so its steps are what the budget charges it for.
func TestWithBudgetChargesOpcodes(t *testing.T) {
	counts := &countingTracer{}
	// Room for one charge, which falls every opcodeChargeInterval steps; the second passes it.
	budget := NewOutputBudget(opcodeChargeInterval * opcodeStepBytes)
	tracer := withBudget(counts.tracer(), budget)

	for range opcodeChargeInterval {
		tracer.OnOpcode(0, 0, 0, 0, nil, nil, 0, nil)
	}
	require.NoError(t, counts.stopped, "the first interval fits")

	for range opcodeChargeInterval {
		tracer.OnOpcode(0, 0, 0, 0, nil, nil, 0, nil)
	}

	require.ErrorIs(t, counts.stopped, ErrOutputBudgetExceeded)
	require.Equal(t, 2*opcodeChargeInterval, counts.stepped)
}

func TestWithBudgetLeavesAnUnbudgetedTracerAlone(t *testing.T) {
	counts := &countingTracer{}
	inner := counts.tracer()

	require.Same(t, inner, withBudget(inner, nil))
	require.Same(t, inner, withBudget(inner, NewOutputBudget(0)))
}

func TestWithBudgetChargesExitsAndLogs(t *testing.T) {
	counts := &countingTracer{}
	budget := NewOutputBudget(8 * frameOverheadBytes)
	tracer := withBudget(counts.tracer(), budget)

	tracer.OnExit(0, make([]byte, 2*frameOverheadBytes), 0, nil, false)
	tracer.OnLog(&types.Log{Data: make([]byte, frameOverheadBytes), Topics: []common.Hash{{}}})

	require.NoError(t, counts.stopped)
	require.Equal(t, 1, counts.exited)
	require.Equal(t, 1, counts.logged)
	// 2 units of output, then 1 unit of log data, a topic and the log's own frame overhead.
	spent := int64(4*frameOverheadBytes + common.HashLength)
	require.Equal(t, 8*int64(frameOverheadBytes)-spent, budget.remaining.Load())
}

// Every tracer built from one context draws on that context's budget. This is what makes a
// muxTracer's children share the budget of the request that built them, since the mux builds them
// through this directory with the context it was given, and what makes the transactions of one
// block trace share it.
func TestDirectoryNewSharesOneBudgetAcrossTheTracersOfOneContext(t *testing.T) {
	const name = "budgetSharingTestTracer"
	DefaultDirectory.Register(name, func(*Context, json.RawMessage, *params.ChainConfig) (*Tracer, error) {
		return (&countingTracer{}).tracer(), nil
	}, false)
	budget := NewOutputBudget(3 * frameOverheadBytes)
	ctx := &Context{Budget: budget}
	build := func() *Tracer {
		tracer, err := DefaultDirectory.New(name, ctx, nil, params.TestChainConfig)
		require.NoError(t, err)
		return tracer
	}
	first, second := build(), build()

	first.OnEnter(0, 0, common.Address{}, common.Address{}, nil, 0, nil)
	second.OnEnter(0, 0, common.Address{}, common.Address{}, nil, 0, nil)

	require.Equal(t, int64(frameOverheadBytes), budget.remaining.Load())
}
