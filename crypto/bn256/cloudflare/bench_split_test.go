package bn256

import (
	"bytes"
	"crypto/rand"
	"math/big"
	"testing"
)

func TestBenchScalarMulSplitMatchesProduction(t *testing.T) {
	for i := 0; i < 50; i++ {
		k, g, err := RandomG1(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		blob := g.Marshal()
		scalars := []*big.Int{big.NewInt(0), big.NewInt(1), big.NewInt(2), new(big.Int).Sub(Order, big.NewInt(1)), Order, new(big.Int).Add(Order, big.NewInt(1)), k}
		for _, s := range scalars {
			input := append(append([]byte{}, blob...), make([]byte, 32)...)
			s.FillBytes(input[64:96])
			want := new(G1).ScalarMult(g, new(big.Int).SetBytes(input[64:96])).Marshal()
			got, st, c, err := BenchScalarMulSplit(input)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("output differs for scalar %s", s)
			}
			if c.L != len(c.Digits) || c.N != c.AddFull+c.AddCheap+c.AddDouble {
				t.Fatalf("counters inconsistent: %+v", c)
			}
			if st.Loop < 0 {
				t.Fatal("stage")
			}
		}
	}
	// infinity base
	input := make([]byte, 96)
	input[95] = 7
	got, _, c, err := BenchScalarMulSplit(input)
	if err != nil || !bytes.Equal(got, make([]byte, 64)) || c.Inverted {
		t.Fatalf("infinity: %v %x %+v", err, got, c)
	}
}
