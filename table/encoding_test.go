package table

import (
	"bytes"
	"cmp"
	"math"
	"math/rand"
	"slices"
	"testing"
)

func TestEncodeIntOrder(t *testing.T) {
	nums := []int64{math.MinInt64, -1 << 40, -2, -1, 0, 1, 2, 1 << 40, math.MaxInt64}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 100; i++ {
		nums = append(nums, rng.Int63()-rng.Int63())
	}
	for _, a := range nums {
		for _, b := range nums {
			encodedA := encodeValues(nil, []Value{{Type: TYPE_INT64, I64: a}})
			encodedB := encodeValues(nil, []Value{{Type: TYPE_INT64, I64: b}})
			if bytes.Compare(encodedA, encodedB) != cmp.Compare(a, b) {
				t.Fatalf("порядок %d и %d поломался", a, b)
			}
		}
	}
}

// составные ключи из двух строк, включая нули и единицы внутри
func TestEncodeTupleOrder(t *testing.T) {
	tuples := [][2]string{
		{"", ""}, {"", "a"}, {"a", "bc"}, {"ab", "c"}, {"a\x00", ""},
		{"a\x01", "x"}, {"a\x02", ""}, {"\x00", "\x01"}, {"b", ""},
	}
	encode := func(tuple [2]string) []byte {
		return encodeValues(nil, []Value{
			{Type: TYPE_BYTES, Str: []byte(tuple[0])},
			{Type: TYPE_BYTES, Str: []byte(tuple[1])},
		})
	}
	for _, a := range tuples {
		for _, b := range tuples {
			if got, want := bytes.Compare(encode(a), encode(b)), slices.Compare(a[:], b[:]); got != want {
				t.Fatalf("%q vs %q вышло %d а надо %d", a, b, got, want)
			}
		}
		out := []Value{{Type: TYPE_BYTES}, {Type: TYPE_BYTES}}
		if rest := decodeValues(encode(a), out); len(rest) != 0 ||
			string(out[0].Str) != a[0] || string(out[1].Str) != a[1] {
			t.Fatalf("туда обратно сломалось на %q", a)
		}
	}
}
