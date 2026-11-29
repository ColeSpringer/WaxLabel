package testfile

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// ScanInputs returns windows to check a fast byte scan against the byte-by-byte one it replaces:
// random bytes, the same thick with the bytes the markers open with and with whole markers
// dropped in, and windows of each of real at random offsets, as cut and with bytes changed. A
// window ends anywhere, inside a marker too.
func ScanInputs(seed uint64, markers [][]byte, real ...[]byte) [][]byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15))
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(r.Uint32())
		}
		return b
	}
	var out [][]byte
	for range 300 {
		b := random(r.IntN(4096))
		for i := range b {
			if r.IntN(3) == 0 {
				b[i] = markers[r.IntN(len(markers))][0]
			}
		}
		for range r.IntN(12) {
			if len(b) > 0 {
				copy(b[r.IntN(len(b)):], markers[r.IntN(len(markers))])
			}
		}
		out = append(out, b)
	}
	for _, f := range real {
		out = append(out, f)
		for range 150 {
			off := r.IntN(len(f) + 1)
			w := slices.Clone(f[off : off+min(len(f)-off, r.IntN(70<<10))])
			out = append(out, w)
			if len(w) > 0 {
				w = slices.Clone(w)
				for range 1 + r.IntN(32) {
					w[r.IntN(len(w))] = byte(r.Uint32())
				}
				out = append(out, w)
			}
		}
	}
	return out
}

// CheckResync checks resync, a fast byte scan, against byByte, the byte-by-byte one it replaced, on
// the [ScanInputs] windows of seed and markers, real files real and those glob matches: from every
// sync each finds, each search starting a byte past the last find.
func CheckResync(t testing.TB, resync, byByte func([]byte) (int, bool), seed uint64, markers [][]byte, glob string, real ...[]byte) {
	t.Helper()
	paths, err := filepath.Glob(glob)
	if err != nil || len(paths) == 0 {
		t.Fatalf("testdata: %v", err)
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		real = append(real, b)
	}
	for n, w := range ScanInputs(seed, markers, real...) {
		for from := 0; from <= len(w); {
			i, ok := resync(w[from:])
			if wi, wok := byByte(w[from:]); i != wi || ok != wok {
				t.Fatalf("input %d (%d bytes) from %d: sync at %d (%v), want %d (%v)", n, len(w), from, i, ok, wi, wok)
			}
			if !ok {
				break
			}
			from += i + 1
		}
	}
}
