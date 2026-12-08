package vm

// bench_mcopy.go — measurement-only MCOPY gas variants for the gas-repricing
// MCOPY slow-path study (cross-cutting/supplementary experiments/mcopy-slow-path,
// PLAN §6 "classification errors, overhead and pricing decision"). They are
// activated only through vm.Config.ExtraEips on an EVM built by the
// measurement endpoint (the interpreter copies the jump table for extra EIPs),
// never by chain rules. Pseudo-EIP numbers:
//
//	99001  two-price MCOPY: the per-word copy charge is doubled when the
//	       frozen predicate classifies (src, dst, n) as expensive
//	99002  single slow price: the per-word copy charge is doubled for every
//	       copy longer than 256 bytes (the "one slow-path formula" candidate)
//
// The absolute charges are placeholders: what is measured is the cost of the
// gas function itself (predicate evaluation in the real gas-calculation path),
// by comparing MCOPY programs under the three gas functions on matched builds.

import (
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/params"
)

func init() {
	activators[99001] = enableBenchMcopyTwoPrice
	activators[99002] = enableBenchMcopySingleSlow
}

func enableBenchMcopyTwoPrice(jt *JumpTable) {
	op := *jt[MCOPY]
	op.dynamicGas = gasMcopyBenchTwoPrice
	jt[MCOPY] = &op
}

func enableBenchMcopySingleSlow(jt *JumpTable) {
	op := *jt[MCOPY]
	op.dynamicGas = gasMcopyBenchSingleSlow
	jt[MCOPY] = &op
}

// BenchMcopyExpensive is the frozen predicate: the page-relative distance
// d = (dst − src) mod 4096 computed without wraparound on the EVM operands;
// expensive when the copy is longer than 256 bytes, d is not a multiple of
// 32 and 33 ≤ d ≤ 703. Operands above 2^64 cannot reach here (the memory
// size check fails first), so the uint64 arithmetic is exact.
func BenchMcopyExpensive(dst, src, n uint64) bool {
	if n <= 256 {
		return false
	}
	var d uint64
	if dst >= src {
		d = (dst - src) & 4095
	} else {
		d = (4096 - ((src - dst) & 4095)) & 4095
	}
	if d&31 == 0 {
		return false
	}
	return d >= 33 && d <= 703
}

func gasMcopyBenchTwoPrice(evm *EVM, contract *Contract, stack *Stack, mem *Memory, memorySize uint64) (uint64, error) {
	gas, err := MemoryGasCost(mem, memorySize)
	if err != nil {
		return 0, err
	}
	length, overflow := stack.Back(2).Uint64WithOverflow()
	if overflow {
		return 0, ErrGasUintOverflow
	}
	words, overflow := math.SafeMul(ToWordSize(length), params.CopyGas)
	if overflow {
		return 0, ErrGasUintOverflow
	}
	dst, o1 := stack.Back(0).Uint64WithOverflow()
	src, o2 := stack.Back(1).Uint64WithOverflow()
	if !o1 && !o2 && BenchMcopyExpensive(dst, src, length) {
		if words, overflow = math.SafeMul(words, 2); overflow {
			return 0, ErrGasUintOverflow
		}
	}
	if gas, overflow = math.SafeAdd(gas, words); overflow {
		return 0, ErrGasUintOverflow
	}
	return gas, nil
}

func gasMcopyBenchSingleSlow(evm *EVM, contract *Contract, stack *Stack, mem *Memory, memorySize uint64) (uint64, error) {
	gas, err := MemoryGasCost(mem, memorySize)
	if err != nil {
		return 0, err
	}
	length, overflow := stack.Back(2).Uint64WithOverflow()
	if overflow {
		return 0, ErrGasUintOverflow
	}
	words, overflow := math.SafeMul(ToWordSize(length), params.CopyGas)
	if overflow {
		return 0, ErrGasUintOverflow
	}
	if length > 256 {
		if words, overflow = math.SafeMul(words, 2); overflow {
			return 0, ErrGasUintOverflow
		}
	}
	if gas, overflow = math.SafeAdd(gas, words); overflow {
		return 0, ErrGasUintOverflow
	}
	return gas, nil
}
