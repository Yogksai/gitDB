package btree

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// дерево хотя бы в 3 уровня, чтобы итератор реально прыгал между щеглами
// ключи только четные, чтобы было что искать между ними
func iterTree(t *testing.T) (*testTree, []string) {
	tt := newTestTree()
	var keys []string
	for i := 0; i < 2000; i++ {
		key := fmt.Sprintf("%05d", i*2) + strings.Repeat("-", 200)
		tt.add(key, fmt.Sprint(i))
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if height := len(tt.tree.SeekLE(nil).path); height < 3 {
		t.Fatalf("высота %d, маловато", height)
	}
	return tt, keys
}

func TestIterFullScan(t *testing.T) {
	tt, keys := iterTree(t)
	var forward []string
	for iter := tt.tree.Seek([]byte(""), CMP_GT); iter.Valid(); iter.Next() {
		key, _ := iter.Deref()
		forward = append(forward, string(key))
		if len(forward) > len(keys) {
			t.Fatal("итератор не останавливается")
		}
	}
	if fmt.Sprint(forward) != fmt.Sprint(keys) {
		t.Fatal("вперед не совпало")
	}

	var backward []string
	for iter := tt.tree.SeekLE([]byte("\xff")); iter.Valid(); iter.Prev() {
		key, _ := iter.Deref()
		backward = append([]string{string(key)}, backward...)
	}
	if fmt.Sprint(backward) != fmt.Sprint(keys) {
		t.Fatal("назад не совпало")
	}
}

func TestIterSeek(t *testing.T) {
	tt, _ := iterTree(t)
	key := func(n int) []byte { return []byte(fmt.Sprintf("%05d", n) + strings.Repeat("-", 200)) }
	where := func(iter *BIter) string {
		if !iter.Valid() {
			return "invalid"
		}
		key, _ := iter.Deref()
		return string(key[:5])
	}
	cases := []struct {
		n    int
		cmp  int
		want string
	}{
		{100, CMP_GE, "00100"}, {100, CMP_GT, "00102"},
		{100, CMP_LE, "00100"}, {100, CMP_LT, "00098"},
		{101, CMP_GE, "00102"}, {101, CMP_LE, "00100"}, // 101 нет
		{0, CMP_LT, "invalid"}, {3998, CMP_GT, "invalid"}, // за краями
	}
	for _, tc := range cases {
		if got := where(tt.tree.Seek(key(tc.n), tc.cmp)); got != tc.want {
			t.Errorf("Seek(%d, %d) = %s а надо %s", tc.n, tc.cmp, got, tc.want)
		}
	}

	// вылезли за конец и вернулись назад
	iter := tt.tree.Seek(key(3998), CMP_GE)
	iter.Next()
	iter.Prev()
	if where(iter) != "03998" {
		t.Fatal("Prev после конца:", where(iter))
	}
}
