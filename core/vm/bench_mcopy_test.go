package vm

import "testing"

func TestBenchMcopyExpensive(t *testing.T) {
	cases := []struct {
		dst, src, n uint64
		want        bool
	}{
		{4224, 1, 4096, true}, {4224, 0, 4096, false}, {4224, 1, 256, false}, {4224, 1, 257, true},
		{4224, 4224 - 32, 4096, false}, {4224, 4224 - 33, 4096, true}, {4224, 4224 - 703, 4096, true}, {4224, 4224 - 704, 4096, false},
		{1, 4224, 4096, false}, {0, 0, 4096, false}, {12416, 1, 8192, true},
	}
	for _, c := range cases {
		if got := BenchMcopyExpensive(c.dst, c.src, c.n); got != c.want {
			t.Errorf("dst %d src %d n %d: got %v want %v", c.dst, c.src, c.n, got, c.want)
		}
	}
	jt := CopyJumpTable(&cancunInstructionSet)
	if err := EnableEIP(99001, jt); err != nil {
		t.Fatal(err)
	}
	if err := EnableEIP(99002, jt); err != nil {
		t.Fatal(err)
	}
}
