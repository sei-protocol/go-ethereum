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

// Sei extensions to the tracing API. These are kept out of api.go so that
// upstream updates only conflict at the call sites.

package tracers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/eth/tracers/tracersutils"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

var errExecutionTimeout = errors.New("execution timeout")

// TxTraceResult is the result of a single transaction trace.
type TxTraceResult = txTraceResult

// SeiBackend holds the Backend methods needed by chains (such as Sei) whose
// blocks, state and precompiles are not those of a geth node.
type SeiBackend interface {
	// BlockWithTraceMetadataByNumber returns the block together with the
	// metadata describing how to replay it. A nil metadata slice means every
	// transaction of the block is traced in order.
	BlockWithTraceMetadataByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Block, []tracersutils.TraceBlockMetadata, error)
	// BlockWithTraceMetadataByHash is BlockWithTraceMetadataByNumber by hash.
	BlockWithTraceMetadataByHash(ctx context.Context, hash common.Hash) (*types.Block, []tracersutils.TraceBlockMetadata, error)
	// ChainConfigAtHeight returns the chain configuration in effect at height.
	ChainConfigAtHeight(height int64) *params.ChainConfig
	// GetCustomPrecompiles returns the chain-specific precompiles at height.
	GetCustomPrecompiles(height int64) map[common.Address]vm.CustomPrecompiledContract
	// PrepareTx prepares statedb for executing tx, before it is traced. On a state other
	// than the native one, it starts tx on a fresh journal, so that reverting to snapshot
	// 0 discards the changes of PrepareTx along with those of tx.
	PrepareTx(statedb vm.StateDB, tx *types.Transaction) error
	// GetBlockContext returns the EVM block context used to execute block on
	// top of statedb.
	GetBlockContext(ctx context.Context, block *types.Block, statedb vm.StateDB, backend ethapi.ChainContextBackend) (vm.BlockContext, error)
}

// blockWithTraceMetadataByNumber is the metadata aware variant of blockByNumber.
func (api *API) blockWithTraceMetadataByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Block, []tracersutils.TraceBlockMetadata, error) {
	block, metadata, err := api.backend.BlockWithTraceMetadataByNumber(ctx, number)
	if err != nil {
		return nil, nil, err
	}
	if block == nil {
		return nil, nil, fmt.Errorf("block #%d not found", number)
	}
	return block, metadata, nil
}

// blockWithTraceMetadataByHash is the metadata aware variant of blockByHash.
func (api *API) blockWithTraceMetadataByHash(ctx context.Context, hash common.Hash) (*types.Block, []tracersutils.TraceBlockMetadata, error) {
	block, metadata, err := api.backend.BlockWithTraceMetadataByHash(ctx, hash)
	if err != nil {
		return nil, nil, err
	}
	if block == nil {
		return nil, nil, fmt.Errorf("block %s not found", hash.Hex())
	}
	return block, metadata, nil
}

// newEVM creates an EVM for executing at the given block number, using the
// chain configuration and custom precompiles in effect at that height.
func (api *API) newEVM(blockCtx vm.BlockContext, statedb vm.StateDB, number int64, vmConfig vm.Config) *vm.EVM {
	return vm.NewEVMWithCustomPrecompiles(blockCtx, statedb, api.backend.ChainConfigAtHeight(number), vmConfig, api.backend.GetCustomPrecompiles(number))
}

// inOrderMetadata returns the metadata of a block whose transactions are all traced in
// order, which is what a nil metadata slice stands for.
func inOrderMetadata(block *types.Block) []tracersutils.TraceBlockMetadata {
	metadata := make([]tracersutils.TraceBlockMetadata, len(block.Transactions()))
	for i := range metadata {
		metadata[i] = tracersutils.TraceBlockMetadata{ShouldIncludeInTraceResult: true, IdxInEthBlock: i}
	}
	return metadata
}

// traceBlockWithMetadata traces the transactions of block as described by
// metadata. Entries flagged ShouldIncludeInTraceResult trace the transaction at
// IdxInEthBlock; the others run their TraceRunnable, so that transactions which
// are not part of the EVM block still update the state. The transactions after one
// that fails with an unknownTxError report that error instead of a trace, as the
// state they start from is unknown.
func (api *API) traceBlockWithMetadata(ctx context.Context, block *types.Block, metadata []tracersutils.TraceBlockMetadata, blockCtx vm.BlockContext, statedb vm.SeiStateDB, config *TraceConfig) ([]*TxTraceResult, error) {
	var (
		txs          = block.Transactions()
		blockHash    = block.Hash()
		signer       = types.MakeSigner(api.backend.ChainConfig(), block.Number(), block.Time())
		results      = make([]*TxTraceResult, len(txs))
		stateUnknown error // set once statedb no longer follows the chain
	)
	for i, md := range metadata {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("trace aborted at metadata entry %d/%d: %w", i+1, len(metadata), err)
		}
		if !md.ShouldIncludeInTraceResult {
			// Not included in the result, but still needs to be run because it
			// may affect the cumulative state.
			if md.TraceRunnable != nil && stateUnknown == nil {
				md.TraceRunnable(statedb)
			}
			continue
		}
		idx := md.IdxInEthBlock
		if idx < 0 || idx >= len(txs) {
			return nil, fmt.Errorf("trace metadata entry %d references transaction %d, block has %d", i, idx, len(txs))
		}
		tx := txs[idx]
		if stateUnknown != nil {
			results[idx] = &TxTraceResult{TxHash: tx.Hash(), Error: stateUnknown.Error()}
			continue
		}
		msg, _ := core.TransactionToMessage(tx, signer, block.BaseFee())
		txctx := &Context{
			BlockHash:   blockHash,
			BlockNumber: block.Number(),
			TxIndex:     idx,
			TxHash:      tx.Hash(),
		}
		var res interface{}
		err := api.checkReplayNonce(statedb, msg)
		if err == nil {
			res, err = api.traceTx(ctx, tx, msg, txctx, blockCtx, statedb, config, nil)
		}
		if err != nil {
			results[idx] = &TxTraceResult{TxHash: tx.Hash(), Error: err.Error()}
			if errors.As(err, new(unknownTxError)) {
				stateUnknown = fmt.Errorf("not traced, as the state after transaction %s is unknown: %w", tx.Hash().Hex(), err)
				continue
			}
			// Discard the partial changes of the failed transaction. A transaction
			// that ended has none, whether it executed or EndFailedTx ended it: later
			// transactions rely on its changes, such as the nonce of its sender. The
			// native state only changes once a transaction passes its pre-checks and
			// has no snapshot to revert to otherwise.
			if _, native := vm.NativeState(statedb); !native && !errors.As(err, new(endedTxError)) {
				statedb.RevertToSnapshot(0)
			}
		} else {
			results[idx] = &TxTraceResult{TxHash: tx.Hash(), Result: res}
		}
	}
	return results, nil
}

// safeCallHash returns the hash of the transaction described by args, or the
// zero hash if it cannot be built. It is used while recovering from a panic.
func safeCallHash(args ethapi.TransactionArgs) (hash common.Hash) {
	defer func() { _ = recover() }()
	return args.ToTransaction(types.LegacyTxType).Hash()
}

// ErrorFrame returns the single failed top-level frame that the call tracers report
// for a transaction that failed with err before execution and was charged gasUsed.
// It returns nil for the other tracers.
func ErrorFrame(err error, tx *types.Transaction, message *core.Message, txctx *Context, config *TraceConfig, gasUsed uint64) (interface{}, error) {
	if config != nil && config.Tracer != nil {
		switch *config.Tracer {
		case "callTracer":
			errTrace := map[string]interface{}{
				"from":    message.From.Hex(),
				"gas":     hexutil.Uint64(message.GasLimit),
				"gasUsed": hexutil.Uint64(gasUsed),
				"input":   "0x",
				"error":   err.Error(),
				"type":    "CALL",
			}
			if message.Value != nil {
				errTrace["value"] = (*hexutil.Big)(message.Value.ToBig())
			}
			if message.To != nil {
				errTrace["to"] = message.To.Hex()
			} else {
				errTrace["type"] = "CREATE"
			}
			if message.Data != nil {
				errTrace["input"] = hexutil.Encode(message.Data)
			}
			bz, err := json.Marshal(errTrace)
			if err != nil {
				return nil, fmt.Errorf("tracing failed: %w", err)
			}
			return json.RawMessage(bz), nil
		case "flatCallTracer":
			action := map[string]interface{}{
				"callType": "call",
				"from":     message.From.Hex(),
				"gas":      hexutil.Uint64(message.GasLimit),
				"input":    "0x",
			}
			if message.Value != nil {
				action["value"] = (*hexutil.Big)(message.Value.ToBig())
			}
			if message.To != nil {
				action["to"] = message.To.Hex()
			}
			if message.Data != nil {
				action["input"] = hexutil.Encode(message.Data)
			}
			errTrace := map[string]interface{}{
				"action":      action,
				"blockHash":   txctx.BlockHash,
				"blockNumber": txctx.BlockNumber,
				"result": map[string]interface{}{
					"gasUsed": hexutil.Uint64(gasUsed),
					"output":  "0x",
				},
				"subtraces":           0,
				"traceAddress":        []string{},
				"transactionHash":     tx.Hash(),
				"transactionPosition": txctx.TxIndex,
				"error":               err.Error(),
			}
			bz, err := json.Marshal([]map[string]interface{}{errTrace})
			if err != nil {
				return nil, fmt.Errorf("tracing failed: %w", err)
			}
			return json.RawMessage(bz), nil
		}
	}
	return nil, nil
}

// errorTrace converts a failure to execute a transaction into a trace result.
// The call tracers get a single failed top-level frame, so that clients still
// receive a well-formed trace.
func errorTrace(err error, tx *types.Transaction, message *core.Message, txctx *Context, vmctx vm.BlockContext, config *TraceConfig) (interface{}, error) {
	if frame, frameErr := ErrorFrame(err, tx, message, txctx, config, 0); frame != nil || frameErr != nil {
		return frame, frameErr
	}
	// A transaction with insufficient funds can be included in a Sei block, as
	// fees are charged before execution. Such a transaction has nothing to trace.
	// Calls which are not part of a block (TraceCall) still report the error.
	if txctx != nil && txctx.BlockHash != (common.Hash{}) && strings.Contains(err.Error(), core.ErrInsufficientFunds.Error()) {
		return json.RawMessage(`{}`), nil
	}
	return nil, fmt.Errorf("tracing failed: %w", err)
}

// FailedTxBackend is implemented by a Backend whose chain may keep a block transaction
// that fails before execution.
type FailedTxBackend interface {
	// KeepsFailedTxs reports whether such a transaction stays in its block as a failed
	// transaction that bumps the sender's nonce, rather than being rejected with no
	// effect on the state.
	KeepsFailedTxs() bool
	// FailedTxCharged reports whether the chain charged the block transaction txHash,
	// whose state transition failed with err before execution, its gas limit. The chain
	// kept the changes it made to such a transaction before the failure, those PrepareTx
	// replays among them, only if it charged it; otherwise it discarded them and only
	// bumped the nonce of its sender. It returns an error if the chain executed the
	// transaction, or if it cannot tell. The trace of the transaction then reports the
	// error, and so do those of the transactions after it in its block.
	FailedTxCharged(ctx context.Context, txHash common.Hash, err error) (bool, error)
}

// keepsFailedTxs reports whether the chain of the backend keeps a block transaction that
// fails before execution as a failed transaction.
func (api *API) keepsFailedTxs() bool {
	backend, ok := api.backend.(FailedTxBackend)
	return ok && backend.KeepsFailedTxs()
}

// checkReplayNonce returns an unknownTxError if a transaction of a traced block does not
// use the next nonce of its sender in statedb. A chain that keeps failed transactions has
// none of those in its blocks, so statedb no longer follows it.
func (api *API) checkReplayNonce(statedb vm.StateDB, message *core.Message) error {
	next := statedb.GetNonce(message.From)
	if message.Nonce == next || !api.keepsFailedTxs() {
		return nil
	}
	err := core.ErrNonceTooHigh
	if message.Nonce < next {
		err = core.ErrNonceTooLow
	}
	return unknownTxError{fmt.Errorf("tracing failed: %w: address %v, tx: %d state: %d", err, message.From.Hex(), message.Nonce, next)}
}

// endFailedTx ends tx, whose state transition failed with txErr before execution, with
// EndFailedTx when the chain of the backend keeps such a block transaction, and returns
// the tracer that reports tx. It sets ended before it changes statedb, so that tx keeps
// the state of a failed transaction if tracing it fails afterwards. If the chain did
// not charge tx, the changes made to statedb since tx started are discarded, as the
// chain discarded them, and as tracer saw tx start on them, a new tracer reports tx from
// the state before it.
func (api *API) endFailedTx(ctx context.Context, tracer *Tracer, tracingStateDB vm.StateDB, statedb vm.SeiStateDB, evm *vm.EVM, tx *types.Transaction, message *core.Message, txctx *Context, config *TraceConfig, txErr error, ended *bool) (*Tracer, uint64, error) {
	backend, ok := api.backend.(FailedTxBackend)
	if !ok || !backend.KeepsFailedTxs() || !EndsAsFailedTx(statedb, message, txctx) {
		return tracer, 0, nil
	}
	charged, err := backend.FailedTxCharged(ctx, txctx.TxHash, txErr)
	if err != nil {
		return tracer, 0, unknownTxError{err}
	}
	if !charged {
		if tracer, err = api.newTracer(config, txctx, evm.Context.BlockNumber); err != nil {
			return nil, 0, err
		}
	}
	*ended = true
	if !charged {
		// The native state has no snapshot to revert to, but nothing to discard either:
		// a transaction the chain did not charge fails before buying its gas.
		if _, native := vm.NativeState(statedb); !native {
			statedb.RevertToSnapshot(0)
		}
		tracingStateDB = state.NewHookedState(statedb, tracer.Hooks)
		if tracer.OnTxStart != nil {
			tracer.OnTxStart(evm.GetVMContext(), tx, message.From)
		}
	}
	gasUsed, _ := EndFailedTx(tracer.Hooks, tracingStateDB, tx, message, txctx, txErr, charged)
	return tracer, gasUsed, nil
}

// newTracer creates the tracer that config describes for the transaction of txctx, in
// block number. The default tracer is the struct logger.
func (api *API) newTracer(config *TraceConfig, txctx *Context, number *big.Int) (*Tracer, error) {
	if config.Tracer == nil {
		logger := logger.NewStructLogger(config.Config)
		return &Tracer{
			Hooks:     logger.Hooks(),
			GetResult: logger.GetResult,
			Stop:      logger.Stop,
		}, nil
	}
	return DefaultDirectory.New(*config.Tracer, txctx, config.TracerConfig, api.backend.ChainConfigAtHeight(number.Int64()))
}

// endedTxError is the error of a trace that failed after its transaction ended, whether
// it executed or EndFailedTx ended it. The state holds the transaction in full.
type endedTxError struct {
	error
}

func (e endedTxError) Unwrap() error {
	return e.error
}

// unknownTxError is the error of a trace that does not know the state its transaction left
// on the chain: the sender has another nonce than on the chain, the transaction failed
// before execution although the chain executed it, or may have, or the trace timed out
// while executing it.
type unknownTxError struct {
	error
}

func (e unknownTxError) Unwrap() error {
	return e.error
}

// WithoutFailedTxEnd returns hooks that do not end a transaction whose state transition
// fails. The caller either ends such a transaction with EndFailedTx or discards the
// tracer.
func WithoutFailedTxEnd(hooks *tracing.Hooks) *tracing.Hooks {
	if hooks == nil || hooks.OnTxEnd == nil {
		return hooks
	}
	wrapped := *hooks
	wrapped.OnTxEnd = func(receipt *types.Receipt, err error) {
		if err == nil {
			hooks.OnTxEnd(receipt, nil)
		}
	}
	return &wrapped
}

// EndFailedTx ends tx, whose state transition failed with err before execution, as a
// failed transaction of its block: its top-level call fails with err, the sender's
// nonce is bumped through statedb and tx is charged its gas limit if the chain charged
// it, and nothing otherwise. A chain that did not charge tx discarded the changes it
// made to it before the failure, so the caller discards them from statedb first. It
// returns false and leaves tx untouched when tx is not part of a block, or its nonce is
// not the sender's next one. hooks may be nil.
func EndFailedTx(hooks *tracing.Hooks, statedb vm.StateDB, tx *types.Transaction, message *core.Message, txctx *Context, err error, charged bool) (gasUsed uint64, ended bool) {
	if !EndsAsFailedTx(statedb, message, txctx) {
		return 0, false
	}
	if charged {
		gasUsed = message.GasLimit
	}
	typ := vm.CALL
	var to common.Address
	if message.To != nil {
		to = *message.To
	} else {
		typ, to = vm.CREATE, crypto.CreateAddress(message.From, message.Nonce)
	}
	gas := tracing.Gas{Execution: message.GasLimit}
	hooks.EmitEnter(0, byte(typ), message.From, to, message.Data, gas, message.Value.ToBig())
	hooks.EmitExit(0, nil, gas, tracing.Gas{Execution: message.GasLimit - gasUsed}, err, true)
	statedb.SetNonce(message.From, message.Nonce+1, tracing.NonceChangeUnspecified)
	if hooks != nil && hooks.OnTxEnd != nil {
		hooks.OnTxEnd(&types.Receipt{
			Type:              tx.Type(),
			Status:            types.ReceiptStatusFailed,
			CumulativeGasUsed: gasUsed,
			TxHash:            tx.Hash(),
			GasUsed:           gasUsed,
			BlockHash:         txctx.BlockHash,
			BlockNumber:       txctx.BlockNumber,
			TransactionIndex:  uint(txctx.TxIndex),
		}, nil)
	}
	return gasUsed, true
}

// EndsAsFailedTx reports whether a transaction that failed before execution ends as a
// failed transaction of its block on a chain that keeps those, as EndFailedTx ends it.
func EndsAsFailedTx(statedb vm.StateDB, message *core.Message, txctx *Context) bool {
	// Sei keeps a transaction that fails before execution in its block and bumps the
	// sender's nonce, whatever the failure, provided the transaction used the sender's
	// next nonce.
	return txctx != nil && txctx.BlockHash != (common.Hash{}) && statedb.GetNonce(message.From) == message.Nonce
}
