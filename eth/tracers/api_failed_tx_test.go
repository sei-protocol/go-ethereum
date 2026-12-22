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

package tracers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/eth/tracers/tracersutils"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

var (
	failedTxKey, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	failedTxSender  = crypto.PubkeyToAddress(failedTxKey.PublicKey)
	failedTxTo      = common.HexToAddress("0x00000000000000000000000000000000000a0001")
	failedTxBalance = big.NewInt(params.Ether)
	// failedTxCast holds funds of failedTxSender, which associating it moves to it.
	failedTxCast        = common.HexToAddress("0x00000000000000000000000000000000000a0002")
	failedTxCastBalance = big.NewInt(params.GWei)

	// transferInput is ERC-20 transfer calldata, without the amount.
	transferInput = append(common.FromHex("0xa9059cbb"), common.LeftPadBytes(failedTxTo.Bytes(), 32)...)
	// floorInput is calldata of 100 non-zero bytes: 22600 gas of intrinsic gas, and
	// 25000 gas of EIP-7623 floor data gas.
	floorInput = append(common.FromHex("0xa9059cbb"), bytes.Repeat([]byte{1}, 96)...)
	// jsTracer is a JS tracer that reports the top-level call of a transaction.
	jsTracer = `{result: function(ctx) { return {type: ctx.type, error: ctx.error, gasUsed: ctx.gasUsed}; }, fault: function() {}}`
)

// replayBackend replays the blocks of a test chain under a higher base fee or the rules
// of a later fork, so that a transaction the chain included fails its state transition,
// as the transactions of a Sei block can. Like Sei's, its state is not the native one.
type replayBackend struct {
	*tracers.TestBackend
	baseFee   *big.Int                       // base fee of the replay, if set
	config    *params.ChainConfig            // post-merge chain config of the replay, if set
	metadata  bool                           // whether blocks are traced through their metadata
	charged   bool                           // whether the chain charged the transactions that failed before execution
	chargeErr error                          // error FailedTxCharged returns, if set
	cast      common.Address                 // address whose funds PrepareTx moves to failedTxSender, if set
	prepare   func(*types.Transaction) error // checks of PrepareTx, made after it moved those funds, if set
	runnable  func(vm.StateDB)               // non-EVM transaction run after the first transaction of a block, if set
	chainID   *big.Int                       // chain ID of the signer of the replay, if set
}

// seiStateDB hides the native state behind vm.SeiStateDB, as Sei's state is.
type seiStateDB struct {
	vm.SeiStateDB
}

func (b *replayBackend) KeepsFailedTxs() bool { return true }

func (b *replayBackend) FailedTxCharged(context.Context, common.Hash, error) (bool, error) {
	return b.charged, b.chargeErr
}

func (b *replayBackend) ChainConfig() *params.ChainConfig {
	config := *b.TestBackend.ChainConfig()
	if b.chainID != nil {
		config.ChainID = b.chainID
	}
	return &config
}

func (b *replayBackend) ChainConfigAtHeight(height int64) *params.ChainConfig {
	if b.config != nil {
		return b.config
	}
	return b.TestBackend.ChainConfigAtHeight(height)
}

func (b *replayBackend) BlockWithTraceMetadataByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Block, []tracersutils.TraceBlockMetadata, error) {
	block, err := b.TestBackend.BlockByNumber(ctx, number)
	if err != nil || block == nil || !b.metadata {
		return block, nil, err
	}
	metadata := make([]tracersutils.TraceBlockMetadata, 0, len(block.Transactions())+1)
	for i := range block.Transactions() {
		metadata = append(metadata, tracersutils.TraceBlockMetadata{ShouldIncludeInTraceResult: true, IdxInEthBlock: i})
		if i == 0 && b.runnable != nil {
			metadata = append(metadata, tracersutils.TraceBlockMetadata{TraceRunnable: b.runnable})
		}
	}
	return block, metadata, nil
}

func (b *replayBackend) StateAtBlock(ctx context.Context, block *types.Block, base vm.SeiStateDB, readOnly bool, preferDisk bool) (vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	statedb, release, err := b.TestBackend.StateAtBlock(ctx, block, base, readOnly, preferDisk)
	if err != nil {
		return nil, nil, err
	}
	return &seiStateDB{statedb}, release, nil
}

func (b *replayBackend) StateAtTransaction(ctx context.Context, block *types.Block, txIndex int) (*types.Transaction, vm.BlockContext, vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	tx, vmctx, statedb, release, err := b.TestBackend.StateAtTransaction(ctx, block, txIndex)
	if err != nil {
		return nil, vm.BlockContext{}, nil, nil, err
	}
	return tx, b.replayContext(vmctx), &seiStateDB{statedb}, release, nil
}

func (b *replayBackend) GetBlockContext(ctx context.Context, block *types.Block, statedb vm.StateDB, backend ethapi.ChainContextBackend) (vm.BlockContext, error) {
	vmctx, err := b.TestBackend.GetBlockContext(ctx, block, statedb, backend)
	return b.replayContext(vmctx), err
}

// PrepareTx starts every transaction on a fresh journal, so that snapshot 0 is the
// state before the transaction, as it is in Sei's state. If cast is set, it then
// associates failedTxSender in a transaction it sends, as Sei's ante handler does: the
// funds at cast move to failedTxSender. The checks of prepare come last, as those of
// Sei's ante handler do.
func (b *replayBackend) PrepareTx(statedb vm.StateDB, tx *types.Transaction) error {
	statedb.Finalise(params.Rules{IsEIP158: true})
	statedb.Snapshot()
	if from, _ := types.Sender(types.LatestSigner(params.TestChainConfig), tx); b.cast != (common.Address{}) && from == failedTxSender {
		if funds := statedb.GetBalance(b.cast).Clone(); !funds.IsZero() {
			statedb.SubBalance(b.cast, funds, tracing.BalanceChangeUnspecified)
			statedb.AddBalance(failedTxSender, funds, tracing.BalanceChangeUnspecified)
		}
	}
	if b.prepare != nil {
		return b.prepare(tx)
	}
	return nil
}

// failFeeCheck makes the replay of tx, whose fee cap is the base fee of block, fail its
// fee check, and returns the error. The check that fails is the one of its state
// transition, or one that PrepareTx makes before it if inPrepareTx is set.
func (b *replayBackend) failFeeCheck(block *types.Block, tx *types.Transaction, inPrepareTx bool) error {
	baseFee := new(big.Int).Add(block.BaseFee(), common.Big1)
	txErr := fmt.Errorf("%w: address %v, maxFeePerGas: %v, baseFee: %v", core.ErrFeeCapTooLow, failedTxSender.Hex(), block.BaseFee(), baseFee)
	if !inPrepareTx {
		b.baseFee = baseFee
		return txErr
	}
	b.prepare = func(prepared *types.Transaction) error {
		if prepared.Hash() == tx.Hash() {
			return txErr
		}
		return nil
	}
	return txErr
}

// testFeeCheck runs test for each of the fee checks that failFeeCheck makes fail.
func testFeeCheck(t *testing.T, test func(t *testing.T, inPrepareTx bool)) {
	t.Run("state transition", func(t *testing.T) { test(t, false) })
	t.Run("PrepareTx", func(t *testing.T) { test(t, true) })
}

func (b *replayBackend) replayContext(vmctx vm.BlockContext) vm.BlockContext {
	if b.baseFee != nil {
		vmctx.BaseFee = b.baseFee
	}
	if b.config != nil {
		vmctx.Random = &common.Hash{}
	}
	return vmctx
}

// newReplayBackend creates a chain of one block, holding the transactions that txs
// returns for the base fee of the block, signed by failedTxSender. The recipient and
// the coinbase exist, as Sei's coinbase does, and failedTxCast holds funds.
func newReplayBackend(t *testing.T, txs func(baseFee *big.Int) []types.TxData) (*replayBackend, *types.Block, []*types.Transaction) {
	t.Helper()
	return newReplayBackendFrom(t, nil, txs)
}

// newReplayBackendFrom is newReplayBackend with the base fee of the genesis block, which
// is the default one if nil.
func newReplayBackendFrom(t *testing.T, genesisBaseFee *big.Int, txs func(baseFee *big.Int) []types.TxData) (*replayBackend, *types.Block, []*types.Transaction) {
	t.Helper()
	genesis := &core.Genesis{
		Config:  params.TestChainConfig,
		BaseFee: genesisBaseFee,
		Alloc: types.GenesisAlloc{
			failedTxSender:   {Balance: failedTxBalance},
			failedTxTo:       {Balance: common.Big1},
			failedTxCast:     {Balance: failedTxCastBalance},
			common.Address{}: {Balance: common.Big1},
		},
	}
	signer := types.LatestSigner(params.TestChainConfig)
	var signed []*types.Transaction
	backend := tracers.NewTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		for _, data := range txs(b.BaseFee()) {
			tx := types.MustSignNewTx(failedTxKey, signer, data)
			b.AddTx(tx)
			signed = append(signed, tx)
		}
	})
	t.Cleanup(backend.Teardown)
	replay := &replayBackend{TestBackend: backend}
	block, err := replay.BlockByNumber(context.Background(), 1)
	require.NoError(t, err)
	return replay, block, signed
}

func transfer(nonce uint64, feeCap *big.Int, gas uint64, input []byte) *types.DynamicFeeTx {
	return &types.DynamicFeeTx{
		ChainID:   params.TestChainConfig.ChainID,
		Nonce:     nonce,
		GasTipCap: new(big.Int),
		GasFeeCap: feeCap,
		Gas:       gas,
		To:        &failedTxTo,
		Value:     big.NewInt(1000),
		Data:      input,
	}
}

func traceConfig(tracer string, tracerConfig string) *tracers.TraceConfig {
	config := &tracers.TraceConfig{}
	if tracer != "" {
		config.Tracer = &tracer
	}
	if tracerConfig != "" {
		config.TracerConfig = json.RawMessage(tracerConfig)
	}
	return config
}

func lower(addr common.Address) string {
	return strings.ToLower(addr.Hex())
}

type tracerCase struct {
	name   string
	config *tracers.TraceConfig
	want   string
}

// requireTraces requires every tracer of cases to trace tx as its case wants.
func requireTraces(t *testing.T, api *tracers.API, tx *types.Transaction, cases []tracerCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := api.TraceTransaction(context.Background(), tx.Hash(), tc.config)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(res.(json.RawMessage)))
		})
	}
}

// TestTraceTxBelowBaseFee traces a block transaction whose fee cap falls below the base
// fee: the chain fails it before charging it, and bumps the sender's nonce.
func TestTraceTxBelowBaseFee(t *testing.T) {
	testFeeCheck(t, testTraceTxBelowBaseFee)
}

func testTraceTxBelowBaseFee(t *testing.T, inPrepareTx bool) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{transfer(0, baseFee, 30000, transferInput)}
	})
	tx := txs[0]
	txErr := backend.failFeeCheck(block, tx, inPrepareTx).Error()
	input := hexutil.Encode(transferInput)
	callFrame := fmt.Sprintf(`{"from":"%s","gas":"0x7530","gasUsed":"0x0","to":"%s","input":"%s","error":"%s","value":"0x3e8","type":"CALL"}`,
		lower(failedTxSender), lower(failedTxTo), input, txErr)
	prestate := fmt.Sprintf(`{"%s":{"balance":"0x1"},"%s":{"balance":"0x1"},"%s":{"balance":"0xde0b6b3a7640000"}}`,
		lower(block.Coinbase()), lower(failedTxTo), lower(failedTxSender))
	prestateDiff := fmt.Sprintf(`{"post":{"%s":{"nonce":1}},"pre":{"%s":{"balance":"0xde0b6b3a7640000"}}}`,
		lower(failedTxSender), lower(failedTxSender))
	fourByte := `{"0xa9059cbb-32":1}`

	requireTraces(t, tracers.NewAPI(backend), tx, []tracerCase{
		{name: "structLogger", config: nil, want: `{"gas":0,"failed":true,"returnValue":"0x","structLogs":[]}`},
		{name: "callTracer", config: traceConfig("callTracer", ""), want: fmt.Sprintf(
			`{"error":"%s","from":"%s","gas":"0x7530","gasUsed":"0x0","input":"%s","to":"%s","type":"CALL","value":"0x3e8"}`,
			txErr, failedTxSender.Hex(), input, failedTxTo.Hex())},
		{name: "callTracer withLog", config: traceConfig("callTracer", `{"withLog":true}`), want: fmt.Sprintf(
			`{"error":"%s","from":"%s","gas":"0x7530","gasUsed":"0x0","input":"%s","to":"%s","type":"CALL","value":"0x3e8"}`,
			txErr, failedTxSender.Hex(), input, failedTxTo.Hex())},
		{name: "flatCallTracer", config: traceConfig("flatCallTracer", ""), want: fmt.Sprintf(
			`[{"action":{"callType":"call","from":"%s","gas":"0x7530","input":"%s","to":"%s","value":"0x3e8"},"blockHash":"%s","blockNumber":1,"error":"%s","result":{"gasUsed":"0x0","output":"0x"},"subtraces":0,"traceAddress":[],"transactionHash":"%s","transactionPosition":0}]`,
			failedTxSender.Hex(), input, failedTxTo.Hex(), block.Hash().Hex(), txErr, tx.Hash().Hex())},
		{name: "prestateTracer", config: traceConfig("prestateTracer", ""), want: prestate},
		{name: "prestateTracer diffMode", config: traceConfig("prestateTracer", `{"diffMode":true}`), want: prestateDiff},
		{name: "4byteTracer", config: traceConfig("4byteTracer", ""), want: fourByte},
		{name: "noopTracer", config: traceConfig("noopTracer", ""), want: `{}`},
		{name: "muxTracer", config: traceConfig("muxTracer", `{"callTracer":{"withLog":true},"prestateTracer":{"diffMode":true},"4byteTracer":{}}`), want: fmt.Sprintf(
			`{"callTracer":%s,"prestateTracer":%s,"4byteTracer":%s}`, callFrame, prestateDiff, fourByte)},
		{name: "muxTracer flatCallTracer", config: traceConfig("muxTracer", `{"flatCallTracer":{}}`), want: fmt.Sprintf(
			`{"flatCallTracer":[{"action":{"callType":"call","from":"%s","gas":"0x7530","input":"%s","to":"%s","value":"0x3e8"},"blockHash":"%s","blockNumber":1,"error":"%s","subtraces":0,"traceAddress":[],"transactionHash":"%s","transactionPosition":0,"type":"call"}]}`,
			lower(failedTxSender), input, lower(failedTxTo), block.Hash().Hex(), txErr, tx.Hash().Hex())},
		{name: "js", config: traceConfig(jsTracer, ""), want: fmt.Sprintf(
			`{"type":"CALL","error":"%s","gasUsed":0}`, txErr)},
	})
}

// TestTraceTxBelowFloorDataGas traces a block transaction whose gas limit falls below
// its EIP-7623 floor data gas: the chain fails it after charging it its gas limit, and
// bumps the sender's nonce.
func TestTraceTxBelowFloorDataGas(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{transfer(0, baseFee, 22600, floorInput)}
	})
	backend.config = params.MergedTestChainConfig
	backend.charged = true
	tx := txs[0]
	txErr := fmt.Sprintf("%v: have 22600, want 25000", core.ErrFloorDataGas)
	input := hexutil.Encode(floorInput)
	charged := new(big.Int).Sub(failedTxBalance, new(big.Int).Mul(big.NewInt(22600), block.BaseFee()))

	requireTraces(t, tracers.NewAPI(backend), tx, []tracerCase{
		{name: "structLogger", config: nil, want: `{"gas":22600,"failed":true,"returnValue":"0x","structLogs":[]}`},
		{name: "callTracer", config: traceConfig("callTracer", ""), want: fmt.Sprintf(
			`{"error":"%s","from":"%s","gas":"0x5848","gasUsed":"0x5848","input":"%s","to":"%s","type":"CALL","value":"0x3e8"}`,
			txErr, failedTxSender.Hex(), input, failedTxTo.Hex())},
		{name: "flatCallTracer", config: traceConfig("flatCallTracer", ""), want: fmt.Sprintf(
			`[{"action":{"callType":"call","from":"%s","gas":"0x5848","input":"%s","to":"%s","value":"0x3e8"},"blockHash":"%s","blockNumber":1,"error":"%s","result":{"gasUsed":"0x5848","output":"0x"},"subtraces":0,"traceAddress":[],"transactionHash":"%s","transactionPosition":0}]`,
			failedTxSender.Hex(), input, failedTxTo.Hex(), block.Hash().Hex(), txErr, tx.Hash().Hex())},
		{name: "prestateTracer diffMode", config: traceConfig("prestateTracer", `{"diffMode":true}`), want: fmt.Sprintf(
			`{"post":{"%s":{"balance":"%s","nonce":1}},"pre":{"%s":{"balance":"0xde0b6b3a7640000"}}}`,
			lower(failedTxSender), hexutil.EncodeBig(charged), lower(failedTxSender))},
		{name: "muxTracer", config: traceConfig("muxTracer", `{"callTracer":{}}`), want: fmt.Sprintf(
			`{"callTracer":{"from":"%s","gas":"0x5848","gasUsed":"0x5848","to":"%s","input":"%s","error":"%s","value":"0x3e8","type":"CALL"}}`,
			lower(failedTxSender), lower(failedTxTo), input, txErr)},
	})
}

// TestTraceBlockFailedTxThenSameSender traces a block in which a transaction that fails
// its fee check is followed by a transaction of the same sender, whose nonce relies on
// the failed transaction bumping it.
func TestTraceBlockFailedTxThenSameSender(t *testing.T) {
	testFeeCheck(t, testTraceBlockFailedTxThenSameSender)
}

func testTraceBlockFailedTxThenSameSender(t *testing.T, inPrepareTx bool) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, baseFee, 30000, transferInput),
			transfer(1, new(big.Int).Mul(baseFee, common.Big2), params.TxGas, nil),
		}
	})
	backend.failFeeCheck(block, txs[0], inPrepareTx)
	backend.metadata = true
	api := tracers.NewAPI(backend)
	number := rpc.BlockNumber(block.NumberU64())

	for _, tc := range []struct {
		name   string
		config *tracers.TraceConfig
	}{
		{name: "structLogger", config: nil},
		{name: "callTracer", config: traceConfig("callTracer", "")},
		{name: "prestateTracer", config: traceConfig("prestateTracer", "")},
		{name: "prestateTracer diffMode", config: traceConfig("prestateTracer", `{"diffMode":true}`)},
		{name: "4byteTracer", config: traceConfig("4byteTracer", "")},
		{name: "muxTracer", config: traceConfig("muxTracer", `{"callTracer":{},"prestateTracer":{"diffMode":true}}`)},
		{name: "js", config: traceConfig(jsTracer, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results, err := api.TraceBlockByNumber(context.Background(), number, tc.config)
			require.NoError(t, err)
			require.Len(t, results, len(txs))
			failed, err := api.TraceTransaction(context.Background(), txs[0].Hash(), tc.config)
			require.NoError(t, err)
			have, err := json.Marshal(results[0].Result)
			require.NoError(t, err)
			require.JSONEq(t, string(failed.(json.RawMessage)), string(have))
			require.Equal(t, txs[1].Hash(), results[1].TxHash)
			require.Empty(t, results[1].Error)
		})
	}

	results, err := api.TraceBlockByNumber(context.Background(), number, traceConfig("prestateTracer", `{"diffMode":true}`))
	require.NoError(t, err)
	var diff struct {
		Pre, Post map[common.Address]struct{ Nonce uint64 }
	}
	bz, err := json.Marshal(results[1].Result)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(bz, &diff))
	require.Equal(t, uint64(1), diff.Pre[failedTxSender].Nonce, "transaction 1 starts from the nonce transaction 0 bumped")
	require.Equal(t, uint64(2), diff.Post[failedTxSender].Nonce)
}

// TestTraceBlockFailedTxWithoutMetadata traces a block that the backend describes without
// metadata with a JS tracer. The chain keeps failed transactions, so the one that fails its
// state transition does not abort the trace of the block.
func TestTraceBlockFailedTxWithoutMetadata(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, baseFee, 30000, transferInput),
			transfer(1, new(big.Int).Mul(baseFee, common.Big2), params.TxGas, nil),
		}
	})
	backend.baseFee = new(big.Int).Add(block.BaseFee(), common.Big1)
	txErr := fmt.Sprintf("%v: address %v, maxFeePerGas: %v, baseFee: %v", core.ErrFeeCapTooLow, failedTxSender.Hex(), block.BaseFee(), backend.baseFee)

	results, err := tracers.NewAPI(backend).TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), traceConfig(jsTracer, ""))
	require.NoError(t, err)
	require.Len(t, results, len(txs))
	for i, want := range []string{
		fmt.Sprintf(`{"type":"CALL","error":"%s","gasUsed":0}`, txErr),
		`{"type":"CALL","gasUsed":21000}`,
	} {
		require.Empty(t, results[i].Error)
		require.Equal(t, txs[i].Hash(), results[i].TxHash)
		have, err := json.Marshal(results[i].Result)
		require.NoError(t, err)
		require.JSONEq(t, want, string(have))
	}
}

// TestTraceBlockFailedTxResultFails traces a block whose tracer fails to return the
// result of a transaction that fails its state transition. The next transaction of the
// same sender still relies on the failed transaction bumping its nonce.
func TestTraceBlockFailedTxResultFails(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, baseFee, 30000, transferInput),
			transfer(1, new(big.Int).Mul(baseFee, common.Big2), params.TxGas, nil),
		}
	})
	backend.baseFee = new(big.Int).Add(block.BaseFee(), common.Big1)
	backend.metadata = true
	api := tracers.NewAPI(backend)
	failing := `{result: function(ctx) { if (ctx.error) { throw new Error("no result"); } return ctx.gasUsed; }, fault: function() {}}`

	results, err := api.TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), traceConfig(failing, ""))
	require.NoError(t, err)
	require.Len(t, results, len(txs))
	require.Contains(t, results[0].Error, "no result")
	require.Empty(t, results[1].Error, "transaction 1 starts from the nonce transaction 0 bumped")
	require.Equal(t, txs[1].Hash(), results[1].TxHash)
}

// TestTraceBlockTxResultFails traces a block whose tracer fails to return the result of
// a transaction that executed. The next transaction of the same sender still relies on
// the executed transaction bumping its nonce.
func TestTraceBlockTxResultFails(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		feeCap := new(big.Int).Mul(baseFee, common.Big2)
		return []types.TxData{
			transfer(0, feeCap, params.TxGas, nil),
			transfer(1, feeCap, params.TxGas, nil),
		}
	})
	backend.metadata = true
	api := tracers.NewAPI(backend)
	failing := `{result: function(ctx) { if (ctx.txIndex == 0) { throw new Error("no result"); } return ctx.gasUsed; }, fault: function() {}}`

	results, err := api.TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), traceConfig(failing, ""))
	require.NoError(t, err)
	require.Len(t, results, len(txs))
	require.Contains(t, results[0].Error, "no result")
	require.Empty(t, results[1].Error, "transaction 1 starts from the nonce transaction 0 bumped")
	require.Equal(t, txs[1].Hash(), results[1].TxHash)
}

// traceAssociatedFailedTx traces the first transaction of block, which fails before
// execution after PrepareTx associated failedTxSender, with prestateTracer in diff mode,
// on its own and within its block. It requires both traces to be want, and returns the
// balances of failedTxSender and failedTxCast that the rest of the block sees.
func traceAssociatedFailedTx(t *testing.T, backend *replayBackend, block *types.Block, txs []*types.Transaction, want string) (sender, cast *uint256.Int) {
	t.Helper()
	backend.metadata = true
	backend.cast = failedTxCast
	backend.runnable = func(statedb vm.StateDB) {
		sender, cast = statedb.GetBalance(failedTxSender).Clone(), statedb.GetBalance(failedTxCast).Clone()
	}
	api := tracers.NewAPI(backend)
	config := traceConfig("prestateTracer", `{"diffMode":true}`)

	res, err := api.TraceTransaction(context.Background(), txs[0].Hash(), config)
	require.NoError(t, err)
	require.JSONEq(t, want, string(res.(json.RawMessage)))

	results, err := api.TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), config)
	require.NoError(t, err)
	require.Len(t, results, len(txs))
	have, err := json.Marshal(results[0].Result)
	require.NoError(t, err)
	require.JSONEq(t, want, string(have))
	require.Empty(t, results[1].Error)
	return sender, cast
}

// TestTraceBlockUnchargedFailedTx traces a block whose first transaction fails its fee
// check after PrepareTx associated its sender. The chain discards the association along
// with the failed fee check and only bumps the sender's nonce, so the transaction is
// traced from the state before it, and the rest of the block sees the sender
// unassociated.
func TestTraceBlockUnchargedFailedTx(t *testing.T) {
	testFeeCheck(t, testTraceBlockUnchargedFailedTx)
}

func testTraceBlockUnchargedFailedTx(t *testing.T, inPrepareTx bool) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, baseFee, 30000, transferInput),
			transfer(1, new(big.Int).Mul(baseFee, common.Big2), params.TxGas, nil),
		}
	})
	backend.failFeeCheck(block, txs[0], inPrepareTx)
	want := fmt.Sprintf(`{"post":{"%s":{"nonce":1}},"pre":{"%s":{"balance":"%s"}}}`,
		lower(failedTxSender), lower(failedTxSender), hexutil.EncodeBig(failedTxBalance))

	sender, cast := traceAssociatedFailedTx(t, backend, block, txs, want)
	require.Equal(t, uint256.MustFromBig(failedTxBalance), sender, "the rest of the block sees the sender unassociated")
	require.Equal(t, uint256.MustFromBig(failedTxCastBalance), cast)
}

// TestTraceBlockZeroFeeTx traces a block whose first transaction offers no fee at all. The
// chain fails it as it fails any other transaction below the base fee, although a call may
// leave its fees at zero.
func TestTraceBlockZeroFeeTx(t *testing.T) {
	backend, block, txs := newReplayBackendFrom(t, new(big.Int), func(*big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, new(big.Int), 30000, transferInput),
			transfer(1, common.Big1, params.TxGas, nil),
		}
	})
	backend.baseFee = common.Big1
	want := fmt.Sprintf(`{"post":{"%s":{"nonce":1}},"pre":{"%s":{"balance":"%s"}}}`,
		lower(failedTxSender), lower(failedTxSender), hexutil.EncodeBig(failedTxBalance))

	sender, cast := traceAssociatedFailedTx(t, backend, block, txs, want)
	require.Equal(t, uint256.MustFromBig(failedTxBalance), sender, "the rest of the block sees neither the association nor the transfer")
	require.Equal(t, uint256.MustFromBig(failedTxCastBalance), cast)
}

// TestTraceBlockChargedFailedTx traces a block whose first transaction fails after the
// chain charged it, and after PrepareTx associated its sender. The chain keeps the
// association along with the charge, and so does the trace.
func TestTraceBlockChargedFailedTx(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, baseFee, 22600, floorInput),
			transfer(1, new(big.Int).Mul(baseFee, common.Big2), params.TxGas, nil),
		}
	})
	backend.config = params.MergedTestChainConfig
	backend.charged = true
	associated := new(big.Int).Add(failedTxBalance, failedTxCastBalance)
	charged := new(big.Int).Sub(associated, new(big.Int).Mul(big.NewInt(22600), block.BaseFee()))
	want := fmt.Sprintf(`{"post":{"%s":{"balance":"%s","nonce":1}},"pre":{"%s":{"balance":"%s"}}}`,
		lower(failedTxSender), hexutil.EncodeBig(charged), lower(failedTxSender), hexutil.EncodeBig(associated))

	sender, cast := traceAssociatedFailedTx(t, backend, block, txs, want)
	require.Equal(t, uint256.MustFromBig(charged), sender, "the rest of the block sees the sender associated and charged")
	require.True(t, cast.IsZero())
}

// TestTraceBlockChargedFreeTx traces a block whose first transaction fails after the chain
// charged it at a gas price of zero, which leaves the balance of its sender as it was.
func TestTraceBlockChargedFreeTx(t *testing.T) {
	backend, block, txs := newReplayBackendFrom(t, new(big.Int), func(*big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, new(big.Int), 22600, floorInput),
			transfer(1, common.Big1, params.TxGas, nil),
		}
	})
	backend.config = params.MergedTestChainConfig
	backend.charged = true
	associated := new(big.Int).Add(failedTxBalance, failedTxCastBalance)
	want := fmt.Sprintf(`{"post":{"%s":{"nonce":1}},"pre":{"%s":{"balance":"%s"}}}`,
		lower(failedTxSender), lower(failedTxSender), hexutil.EncodeBig(associated))

	sender, cast := traceAssociatedFailedTx(t, backend, block, txs, want)
	require.Equal(t, uint256.MustFromBig(associated), sender, "the rest of the block sees the sender associated")
	require.True(t, cast.IsZero())
}

// TestTraceBlockFailedTxTracerPanics traces a block whose tracer panics when a transaction
// that fails its fee check ends, after the trace discarded the changes the chain did not
// keep. The failed transaction still ends, so the next transaction of the same sender
// starts from the nonce it bumped.
func TestTraceBlockFailedTxTracerPanics(t *testing.T) {
	tracers.DefaultDirectory.Register("failedTxEndPanicTracer", func(*tracers.Context, json.RawMessage, *params.ChainConfig) (*tracers.Tracer, error) {
		return &tracers.Tracer{
			Hooks: &tracing.Hooks{OnTxEnd: func(receipt *types.Receipt, err error) {
				if receipt != nil && receipt.Status == types.ReceiptStatusFailed {
					panic("tracer failed")
				}
			}},
			GetResult: func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil },
			Stop:      func(error) {},
		}, nil
	}, false)
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{
			transfer(0, baseFee, 30000, transferInput),
			transfer(1, new(big.Int).Mul(baseFee, common.Big2), params.TxGas, nil),
		}
	})
	backend.baseFee = new(big.Int).Add(block.BaseFee(), common.Big1)
	backend.metadata = true

	results, err := tracers.NewAPI(backend).TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), traceConfig("failedTxEndPanicTracer", ""))
	require.NoError(t, err)
	require.Len(t, results, len(txs))
	require.Contains(t, results[0].Error, "tracer failed")
	require.Empty(t, results[1].Error, "transaction 1 starts from the nonce transaction 0 bumped")
}

// TestTraceTxExecutedOnChain checks that the trace of a block transaction whose replay
// fails before execution reports the error of the backend, which finds that the chain
// executed the transaction, rather than a failure the chain did not see.
func TestTraceTxExecutedOnChain(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{transfer(0, baseFee, 30000, transferInput)}
	})
	backend.baseFee = new(big.Int).Add(block.BaseFee(), common.Big1)
	backend.chargeErr = errors.New("the chain executed the transaction")

	_, err := tracers.NewAPI(backend).TraceTransaction(context.Background(), txs[0].Hash(), traceConfig("prestateTracer", ""))
	require.ErrorIs(t, err, backend.chargeErr)
}

// TestTraceBlockTxExecutedOnChain traces a block in which the replay of a transaction fails
// before execution although the chain executed it. The state no longer follows the chain
// from there, so the trace keeps the results up to that transaction and reports the cause
// for each one after it, rather than tracing it from a state the chain never had.
func TestTraceBlockTxExecutedOnChain(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		feeCap := new(big.Int).Mul(baseFee, common.Big2)
		return []types.TxData{
			transfer(0, feeCap, params.TxGas, nil),
			transfer(1, baseFee, 30000, transferInput),
			transfer(2, feeCap, params.TxGas, nil),
			transfer(3, feeCap, params.TxGas, nil),
		}
	})
	backend.baseFee = new(big.Int).Add(block.BaseFee(), common.Big1)
	backend.chargeErr = errors.New("the chain executed the transaction")
	api := tracers.NewAPI(backend)

	for _, metadata := range []bool{true, false} {
		for name, config := range map[string]*tracers.TraceConfig{
			"structLogger": nil,
			"callTracer":   traceConfig("callTracer", ""),
			"js":           traceConfig(jsTracer, ""),
		} {
			t.Run(fmt.Sprintf("%s metadata=%v", name, metadata), func(t *testing.T) {
				backend.metadata = metadata
				results, err := api.TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), config)
				require.NoError(t, err)
				require.Len(t, results, len(txs))
				for i, result := range results {
					require.Equal(t, txs[i].Hash(), result.TxHash)
				}
				require.Empty(t, results[0].Error)
				require.NotNil(t, results[0].Result)
				require.Equal(t, backend.chargeErr.Error(), results[1].Error)
				for _, result := range results[2:] {
					require.Nil(t, result.Result)
					require.Contains(t, result.Error, txs[1].Hash().Hex())
					require.Contains(t, result.Error, backend.chargeErr.Error())
				}
			})
		}
	}
}

// TestTraceBlockReplayDiverges traces blocks whose replay leaves the first transaction in
// another way than the chain did, which executed it or ended it as a failed transaction.
// Nothing after it is traced or run, as the chain never had the state that would start from.
func TestTraceBlockReplayDiverges(t *testing.T) {
	tracers.DefaultDirectory.Register("executionPanicTracer", func(*tracers.Context, json.RawMessage, *params.ChainConfig) (*tracers.Tracer, error) {
		return &tracers.Tracer{
			Hooks:     &tracing.Hooks{OnEnter: func(int, byte, common.Address, common.Address, []byte, uint64, *big.Int) { panic("tracer failed") }},
			GetResult: func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil },
			Stop:      func(error) {},
		}, nil
	}, false)
	timeout := "soon"
	preparePanics := func(b *replayBackend, _ *types.Block, _ *types.Transaction) {
		b.prepare = func(*types.Transaction) error { panic("store closed") }
	}

	for _, tc := range []struct {
		name   string
		replay func(b *replayBackend, block *types.Block, tx *types.Transaction)
		config *tracers.TraceConfig
		want   string // error of the first transaction, which has a result if empty
	}{
		{
			name: "PrepareTx fails an executed transaction",
			replay: func(b *replayBackend, block *types.Block, tx *types.Transaction) {
				b.failFeeCheck(block, tx, true)
				b.chargeErr = errors.New("the chain executed the transaction")
			},
			config: traceConfig("callTracer", ""),
			want:   "the chain executed the transaction",
		},
		{
			name: "PrepareTx fails a charged transaction",
			replay: func(b *replayBackend, block *types.Block, tx *types.Transaction) {
				b.failFeeCheck(block, tx, true)
				b.charged = true
			},
			config: traceConfig("callTracer", ""),
			want:   "the chain charged transaction",
		},
		{
			name: "state transition fails a charged transaction before its charge",
			replay: func(b *replayBackend, block *types.Block, tx *types.Transaction) {
				b.failFeeCheck(block, tx, false)
				b.charged = true
			},
			config: traceConfig("callTracer", ""),
			want:   "the chain charged transaction",
		},
		{name: "PrepareTx panics", replay: preparePanics, config: traceConfig("prestateTracer", ""), want: "store closed"},
		{name: "PrepareTx panics, callTracer", replay: preparePanics, config: traceConfig("callTracer", "")},
		{name: "tracer panics", config: traceConfig("executionPanicTracer", ""), want: "tracer failed"},
		{name: "invalid tracer config", config: traceConfig("callTracer", `{"onlyTopCall":"yes"}`), want: "cannot unmarshal"},
		{name: "invalid timeout", config: &tracers.TraceConfig{Timeout: &timeout}, want: "invalid duration"},
		{
			name:   "unknown sender",
			replay: func(b *replayBackend, _ *types.Block, _ *types.Transaction) { b.chainID = common.Big2 },
			want:   types.ErrInvalidChainId.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
				return []types.TxData{
					transfer(0, baseFee, 30000, transferInput),
					transfer(1, new(big.Int).Mul(baseFee, common.Big2), params.TxGas, nil),
				}
			})
			if tc.replay != nil {
				tc.replay(backend, block, txs[0])
			}
			backend.metadata = true
			backend.runnable = func(vm.StateDB) { t.Error("the non-EVM transaction ran") }

			results, err := tracers.NewAPI(backend).TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), tc.config)
			require.NoError(t, err)
			require.Len(t, results, len(txs))
			if tc.want == "" {
				require.Empty(t, results[0].Error)
				require.NotNil(t, results[0].Result)
			} else {
				require.Nil(t, results[0].Result)
				require.Contains(t, results[0].Error, tc.want)
			}
			require.Nil(t, results[1].Result)
			require.Contains(t, results[1].Error, "not traced, as the state after transaction "+txs[0].Hash().Hex()+" is unknown")
			require.Contains(t, results[1].Error, results[0].Error)
		})
	}
}

// TestTraceBlockNonceMismatch traces a block whose replay leaves the sender of the second
// transaction at another nonce than that transaction used. The chain only keeps
// transactions that use the next nonce of their sender, so the replay no longer follows it,
// and the rest of the block is not traced.
func TestTraceBlockNonceMismatch(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		feeCap := new(big.Int).Mul(baseFee, common.Big2)
		return []types.TxData{
			transfer(0, feeCap, params.TxGas, nil),
			transfer(1, feeCap, params.TxGas, nil),
			transfer(2, feeCap, params.TxGas, nil),
		}
	})
	backend.metadata = true
	backend.runnable = func(statedb vm.StateDB) {
		statedb.SetNonce(failedTxSender, 2, tracing.NonceChangeUnspecified)
	}

	for name, config := range map[string]*tracers.TraceConfig{
		"structLogger": nil,
		"callTracer":   traceConfig("callTracer", ""),
		"js":           traceConfig(jsTracer, ""),
	} {
		t.Run(name, func(t *testing.T) {
			results, err := tracers.NewAPI(backend).TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), config)
			require.NoError(t, err)
			require.Len(t, results, len(txs))
			require.Empty(t, results[0].Error)
			require.Nil(t, results[1].Result)
			require.Contains(t, results[1].Error, core.ErrNonceTooLow.Error())
			require.Nil(t, results[2].Result)
			require.Contains(t, results[2].Error, txs[1].Hash().Hex())
			require.Contains(t, results[2].Error, core.ErrNonceTooLow.Error())
		})
	}
}

// TestTraceBlockTxTimesOut traces a block whose first transaction runs out of time. If that
// may have cut its execution short, the next transaction reports the timeout, rather than a
// trace that starts from a part of the changes of the first. If the first executed in full
// and only its result ran out of time, the next transaction is traced.
func TestTraceBlockTxTimesOut(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		feeCap := new(big.Int).Mul(baseFee, common.Big2)
		return []types.TxData{
			&types.DynamicFeeTx{
				ChainID:   params.TestChainConfig.ChainID,
				GasTipCap: new(big.Int),
				GasFeeCap: feeCap,
				Gas:       4000000,
				Data:      common.FromHex("0x5b600056"), // JUMPDEST PUSH1 0 JUMP: loops until it runs out of gas
			},
			transfer(1, feeCap, params.TxGas, nil),
		}
	})
	backend.metadata = true

	for _, tc := range []struct {
		name       string
		tracer     string
		timeout    string
		rejects    bool // whether the chain rejects failed transactions
		nextTraced bool
	}{
		{name: "structLogger execution", timeout: "10ms"},
		{name: "structLogger execution, failed transactions rejected", timeout: "10ms", rejects: true},
		{name: "js execution", tracer: `{step: function() {}, result: function(ctx) { return ctx.gasUsed; }, fault: function() {}}`, timeout: "10ms"},
		{name: "js result", tracer: `{result: function(ctx) { for (var end = Date.now() + 1500; ctx.txIndex == 0 && Date.now() < end;) {} return ctx.gasUsed; }, fault: function() {}}`, timeout: "1s", nextTraced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := traceConfig(tc.tracer, "")
			config.Timeout = &tc.timeout
			api := tracers.NewAPI(backend)
			if tc.rejects {
				api = tracers.NewAPI(&rejectingBackend{backend})
			}
			results, err := api.TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), config)
			require.NoError(t, err)
			require.Len(t, results, len(txs))
			require.Contains(t, results[0].Error, "execution timeout")
			if tc.nextTraced {
				require.Empty(t, results[1].Error)
				require.NotNil(t, results[1].Result)
				return
			}
			require.Nil(t, results[1].Result)
			require.Contains(t, results[1].Error, txs[0].Hash().Hex())
			require.Contains(t, results[1].Error, "execution timeout")
		})
	}
}

// requireTraceTimesOut requires the trace of tx, with a JS tracer whose result never
// returns, to stop at timeout.
func requireTraceTimesOut(t *testing.T, backend tracers.Backend, tx *types.Transaction, timeout string) {
	t.Helper()
	config := traceConfig(`{result: function() { for (;;) {} }, fault: function() {}}`, "")
	config.Timeout = &timeout

	done := make(chan error, 1)
	go func() {
		_, err := tracers.NewAPI(backend).TraceTransaction(context.Background(), tx.Hash(), config)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "execution timeout")
	case <-time.After(10 * time.Second):
		t.Fatal("the trace did not stop at its timeout")
	}
}

// TestTraceTxResultTimeout checks that a trace stops at its timeout while its tracer is
// busy with the result.
func TestTraceTxResultTimeout(t *testing.T) {
	backend, _, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{transfer(0, baseFee, params.TxGas, nil)}
	})
	requireTraceTimesOut(t, backend, txs[0], "200ms")
}

// TestTraceUnchargedFailedTxTimeout checks that the tracer that reports a transaction
// the chain did not charge stops once the trace has timed out, as the tracer of the
// replay does.
func TestTraceUnchargedFailedTxTimeout(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{transfer(0, baseFee, 30000, transferInput)}
	})
	backend.baseFee = new(big.Int).Add(block.BaseFee(), common.Big1)
	requireTraceTimesOut(t, backend, txs[0], "1ns")
}

// TestTraceCallBelowBaseFee checks that a call whose fee cap falls below the base fee
// still reports the failure, as a call is not part of a block.
func TestTraceCallBelowBaseFee(t *testing.T) {
	backend, block, _ := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{transfer(0, baseFee, 30000, transferInput)}
	})
	api := tracers.NewAPI(backend)
	sender := failedTxSender
	gas := hexutil.Uint64(params.TxGas)
	args := ethapi.TransactionArgs{
		From:                 &sender,
		To:                   &failedTxTo,
		Gas:                  &gas,
		MaxFeePerGas:         (*hexutil.Big)(common.Big1),
		MaxPriorityFeePerGas: (*hexutil.Big)(common.Big0),
	}
	txErr := fmt.Sprintf("%v: address %v, maxFeePerGas: 1, baseFee: %v", core.ErrFeeCapTooLow, failedTxSender.Hex(), block.BaseFee())
	at := rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(block.NumberU64()))

	_, err := api.TraceCall(context.Background(), args, &at, &tracers.TraceCallConfig{TraceConfig: *traceConfig("prestateTracer", "")})
	require.EqualError(t, err, "tracing failed: "+txErr)

	res, err := api.TraceCall(context.Background(), args, &at, &tracers.TraceCallConfig{TraceConfig: *traceConfig("callTracer", "")})
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"error":"%s","from":"%s","gas":"0x5208","gasUsed":"0x0","input":"0x","to":"%s","type":"CALL","value":"0x0"}`,
		txErr, failedTxSender.Hex(), failedTxTo.Hex()), string(res.(json.RawMessage)))
}

// rejectingBackend is a replayBackend whose chain rejects a transaction that fails
// before execution, as the EVM-only chain does.
type rejectingBackend struct {
	*replayBackend
}

func (b *rejectingBackend) KeepsFailedTxs() bool { return false }

// TestTraceTxRejectedBeforeExecution checks that the trace of a transaction that fails
// before execution reports the failure when the chain rejects such transactions.
func TestTraceTxRejectedBeforeExecution(t *testing.T) {
	backend, block, txs := newReplayBackend(t, func(baseFee *big.Int) []types.TxData {
		return []types.TxData{transfer(0, baseFee, 30000, transferInput)}
	})
	backend.baseFee = new(big.Int).Add(block.BaseFee(), common.Big1)
	api := tracers.NewAPI(&rejectingBackend{backend})

	_, err := api.TraceTransaction(context.Background(), txs[0].Hash(), traceConfig("prestateTracer", ""))
	require.ErrorIs(t, err, core.ErrFeeCapTooLow)
	_, err = api.TraceBlockByNumber(context.Background(), rpc.BlockNumber(block.NumberU64()), traceConfig(jsTracer, ""))
	require.ErrorIs(t, err, core.ErrFeeCapTooLow)
}

func TestEndFailedTx(t *testing.T) {
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	tx := types.NewTx(transfer(0, common.Big1, 22600, floorInput))
	message := &core.Message{From: failedTxSender, To: &failedTxTo, Nonce: 0, GasLimit: 22600, Value: uint256.NewInt(1000), Data: floorInput}
	inBlock := &tracers.Context{BlockHash: common.Hash{1}, BlockNumber: common.Big1, TxHash: tx.Hash()}

	_, ended := tracers.EndFailedTx(nil, statedb, tx, message, &tracers.Context{}, core.ErrFloorDataGas, true)
	require.False(t, ended, "a call is not part of a block")
	stale := *message
	stale.Nonce = 1
	_, ended = tracers.EndFailedTx(nil, statedb, tx, &stale, inBlock, core.ErrFloorDataGas, true)
	require.False(t, ended, "the chain does not bump a nonce that is not the next one")
	require.Zero(t, statedb.GetNonce(failedTxSender))

	gasUsed, ended := tracers.EndFailedTx(nil, statedb, tx, message, inBlock, fmt.Errorf("%w: have 22600, want 25000", core.ErrFloorDataGas), true)
	require.True(t, ended)
	require.Equal(t, uint64(22600), gasUsed, "a transaction the chain charged is charged its gas limit")
	require.Equal(t, uint64(1), statedb.GetNonce(failedTxSender))

	message.Nonce = 1
	gasUsed, ended = tracers.EndFailedTx(nil, statedb, tx, message, inBlock, fmt.Errorf("%w: address %v", core.ErrFeeCapTooLow, failedTxSender), false)
	require.True(t, ended)
	require.Zero(t, gasUsed, "a transaction the chain did not charge is charged nothing")
	require.Equal(t, uint64(2), statedb.GetNonce(failedTxSender))
}
