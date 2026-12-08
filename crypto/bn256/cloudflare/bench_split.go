package bn256

// bench_split.go — measurement-only split execution of G1 scalar
// multiplication for the gas-repricing bn256ScalarMul study
// (cross-cutting/supplementary experiments/bn256-scalarmul). It performs
// exactly the arithmetic of curvePoint.Mul + G1.Marshal in the same order,
// but with the stage boundaries of the specified two-stage charging exposed:
//
//	parse      G1.Unmarshal of the 64-byte point (validation, Montgomery encode)
//	decomp     curveLattice.Multi — the GLV digits; L = len(digits), N = nonzero digits
//	precomp    the 4-entry table (the point, its endomorphism image, their sum)
//	loop       for each digit position, Double; Add at nonzero positions
//	output     MakeAffine (inversion unless z ∈ {0, 1}) + Marshal
//
// Nothing here is used by consensus; the production path is curvePoint.Mul.
// Counters are collected outside the timed loop of the caller; this file
// times nothing itself except in BenchScalarMulSplit, which is a diagnostic.

import (
	"errors"
	"math/big"
	"time"
)

// BenchSplitCounters describes one scalar multiplication's work.
type BenchSplitCounters struct {
	ScalarBits int     // bit length of the original scalar
	Popcount   int     // popcount of the original scalar
	L          int     // digit positions visited by the loop (len of the GLV digit vector), zero digits included
	N          int     // positions with a nonzero digit
	AddFull    int     // Add calls that ran the general Jacobian addition
	AddCheap   int     // Add calls that returned early because one operand was infinity
	AddDouble  int     // Add calls that fell into the x == x, y == y doubling branch
	Inverted   bool    // output conversion performed the field inversion (z ∉ {0, 1})
	Digits     []uint8 // the GLV digits (least significant first), for the manifest
}

// BenchSplitStages are diagnostic stage durations in nanoseconds.
type BenchSplitStages struct {
	Parse, Decomp, Precomp, Loop, Output int64
}

// BenchTable is the precomputed 4-entry table of one base point.
type BenchTable struct {
	t [4]*curvePoint
}

// BenchParse unmarshals a 64-byte point exactly as the precompile does (the
// caller right-pads the input to 96 bytes as core/vm getData would).
func BenchParse(blob []byte) (*G1, error) {
	if len(blob) < 64 {
		return nil, errors.New("bn256: short point")
	}
	p := new(G1)
	if _, err := p.Unmarshal(blob[:64]); err != nil {
		return nil, err
	}
	return p, nil
}

// BenchDecompose returns the GLV digits of the scalar (curveLattice.Multi).
func BenchDecompose(k *big.Int) []uint8 {
	return curveLattice.Multi(k)
}

// BenchPrecompute builds the table curvePoint.Mul builds.
func BenchPrecompute(a *G1) *BenchTable {
	precomp := [1 << 2]*curvePoint{nil, {}, {}, {}}
	precomp[1].Set(a.p)
	precomp[2].Set(a.p)
	gfpMul(&precomp[2].x, &precomp[2].x, xiTo2PSquaredMinus2Over3)
	precomp[3].Add(precomp[1], precomp[2])
	return &BenchTable{t: precomp}
}

// BenchLoop runs the multiplication loop over the given digits with the given
// table, writing the result (projective) into e, and counts the additions by
// the branch they take inside curvePoint.Add. The arithmetic is the loop of
// curvePoint.Mul; the counting reads operands before each Add and adds no
// field operations. digits may be a synthetic sequence (values 0–3).
func BenchLoop(e *G1, tab *BenchTable, digits []uint8, c *BenchSplitCounters) {
	if e.p == nil {
		e.p = &curvePoint{}
	}
	sum := &curvePoint{}
	sum.SetInfinity()
	t := &curvePoint{}
	for i := len(digits) - 1; i >= 0; i-- {
		t.Double(sum)
		d := digits[i]
		if d == 0 {
			sum.Set(t)
		} else {
			q := tab.t[d]
			if c != nil {
				switch {
				case t.IsInfinity() || q.IsInfinity():
					c.AddCheap++
				default:
					if benchAddIsDoubling(t, q) {
						c.AddDouble++
					} else {
						c.AddFull++
					}
				}
			}
			sum.Add(t, q)
		}
	}
	e.p.Set(sum)
}

// benchAddIsDoubling reports whether Add(a, b) takes its x1 == x2, y1 == y2
// branch (the normalized coordinates coincide). Same normalization as Add.
func benchAddIsDoubling(a, b *curvePoint) bool {
	z12, z22 := &gfP{}, &gfP{}
	gfpMul(z12, &a.z, &a.z)
	gfpMul(z22, &b.z, &b.z)
	u1, u2 := &gfP{}, &gfP{}
	gfpMul(u1, &a.x, z22)
	gfpMul(u2, &b.x, z12)
	if *u1 != *u2 {
		return false
	}
	t, s1, s2 := &gfP{}, &gfP{}, &gfP{}
	gfpMul(t, &b.z, z22)
	gfpMul(s1, &a.y, t)
	gfpMul(t, &a.z, z12)
	gfpMul(s2, &b.y, t)
	return *s1 == *s2
}

// BenchWillInvert reports whether Marshal's MakeAffine will perform the field
// inversion for this (projective) point.
func BenchWillInvert(e *G1) bool {
	if e.p == nil {
		return false
	}
	return e.p.z != *newGFp(1) && e.p.z != *newGFp(0)
}

// BenchOutput converts to affine and marshals (the precompile's output stage).
// It mutates e like Marshal does.
func BenchOutput(e *G1) []byte {
	return e.Marshal()
}

// BenchCopy returns a fresh copy of a projective point (for repeated output
// conversions of the same prepared state).
func BenchCopy(e *G1) *G1 {
	out := &G1{p: &curvePoint{}}
	if e.p != nil {
		out.p.Set(e.p)
	}
	return out
}

// BenchCounters returns the work counters of input (96-byte precompile input,
// already right-padded) without timing, plus the production output for
// comparison.
func BenchCounters(input []byte) ([]byte, BenchSplitCounters, error) {
	out, _, c, err := BenchScalarMulSplit(input)
	return out, c, err
}

// BenchScalarMulSplit runs the five stages with diagnostic timers around each
// and returns the output bytes (identical to runBn256ScalarMul's), the stage
// durations and the counters. A diagnostic, not the primary measurement.
func BenchScalarMulSplit(input []byte) ([]byte, BenchSplitStages, BenchSplitCounters, error) {
	var st BenchSplitStages
	var c BenchSplitCounters
	if len(input) < 96 {
		padded := make([]byte, 96)
		copy(padded, input)
		input = padded
	}
	t0 := time.Now()
	p, err := BenchParse(input[:64])
	if err != nil {
		return nil, st, c, err
	}
	k := new(big.Int).SetBytes(input[64:96])
	t1 := time.Now()
	digits := BenchDecompose(k)
	t2 := time.Now()
	tab := BenchPrecompute(p)
	t3 := time.Now()
	res := new(G1)
	BenchLoop(res, tab, digits, &c)
	t4 := time.Now()
	c.Inverted = BenchWillInvert(res)
	out := BenchOutput(res)
	t5 := time.Now()
	c.ScalarBits, c.Popcount = k.BitLen(), popcount(k)
	c.L = len(digits)
	for _, d := range digits {
		if d != 0 {
			c.N++
		}
	}
	c.Digits = digits
	st.Parse, st.Decomp, st.Precomp, st.Loop, st.Output = t1.Sub(t0).Nanoseconds(), t2.Sub(t1).Nanoseconds(), t3.Sub(t2).Nanoseconds(), t4.Sub(t3).Nanoseconds(), t5.Sub(t4).Nanoseconds()
	return out, st, c, nil
}

func popcount(k *big.Int) int {
	n := 0
	for _, w := range k.Bits() {
		for w != 0 {
			w &= w - 1
			n++
		}
	}
	return n
}
