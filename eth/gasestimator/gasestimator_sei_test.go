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

package gasestimator

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

const precompileGas = 5_000

var errWrongSeiTimeNano = errors.New("wrong SeiTimeNano")

// testChain is a ChainContext that supplies only a consensus engine.
type testChain struct {
	core.ChainContext
}

func (testChain) Engine() consensus.Engine { return ethash.NewFaker() }

// timeNanoPrecompile fails unless the EVM carries the expected SeiTimeNano.
type timeNanoPrecompile struct {
	want uint64
}

func (p *timeNanoPrecompile) RequiredGas([]byte) uint64 { return precompileGas }

func (p *timeNanoPrecompile) Run(evm *vm.EVM, _ common.Address, _ common.Address, _ []byte, _ *big.Int, _ bool, _ bool, _ *tracing.Hooks) ([]byte, error) {
	if evm.Context.SeiTimeNano != p.want {
		return nil, errWrongSeiTimeNano
	}
	return nil, nil
}

func TestEstimateCarriesSeiTimeNano(t *testing.T) {
	const timeNano uint64 = 1_700_000_000_123_456_789
	precompileAddr := common.HexToAddress("0x1001")

	estimate := func(seiTimeNano uint64) (uint64, error) {
		statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		if err != nil {
			t.Fatal(err)
		}
		opts := &Options{
			Config: params.MergedTestChainConfig,
			Chain:  testChain{},
			Header: &types.Header{
				Number:     big.NewInt(1),
				Time:       timeNano / 1_000_000_000,
				GasLimit:   params.MaxTxGas,
				BaseFee:    big.NewInt(0),
				Difficulty: big.NewInt(0),
			},
			State:             vm.WrapStateDB(statedb),
			SeiTimeNano:       seiTimeNano,
			CustomPrecompiles: map[common.Address]vm.CustomPrecompiledContract{precompileAddr: &timeNanoPrecompile{want: timeNano}},
		}
		call := &core.Message{
			From:      common.HexToAddress("0xabcd"),
			To:        &precompileAddr,
			Data:      []byte{0x01},
			Value:     new(uint256.Int),
			GasPrice:  new(uint256.Int),
			GasFeeCap: new(uint256.Int),
			GasTipCap: new(uint256.Int),
		}
		gas, _, err := Estimate(context.Background(), call, opts, 0)
		return gas, err
	}

	gas, err := estimate(timeNano)
	if err != nil {
		t.Fatalf("estimate with SeiTimeNano set: %v", err)
	}
	if gas <= params.TxGas {
		t.Fatalf("estimate %d does not cover the precompile", gas)
	}
	if _, err := estimate(timeNano / 1_000_000_000 * 1_000_000_000); !errors.Is(err, errWrongSeiTimeNano) {
		t.Fatalf("estimate with whole-second SeiTimeNano: got %v, want %v", err, errWrongSeiTimeNano)
	}
}
