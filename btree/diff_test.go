package btree

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

// страницы никогда не освобождаем, так старые корни остаются целыми, как снимки в kv
func keepAllTree() *BTree {
	var pages [][]byte
	return &BTree{
		GetNode: func(ptr uint64) []byte { return pages[ptr-1] },
		NewNode: func(node []byte) uint64 {
			pages = append(pages, node)
			return uint64(len(pages))
		},
		DelNode: func(uint64) {},
	}
}

// diff в лоб по двум мапам, только ключи с префиксом
func bruteDiff(old, cur map[string]string, prefix string) []string {
	var out []string
	for k, v := range old {
		if len(k) < len(prefix) || k[:len(prefix)] != prefix {
			continue
		}
		if nv, ok := cur[k]; !ok {
			out = append(out, "-"+k)
		} else if nv != v {
			out = append(out, "~"+k)
		}
	}
	for k := range cur {
		if len(k) < len(prefix) || k[:len(prefix)] != prefix {
			continue
		}
		if _, ok := old[k]; !ok {
			out = append(out, "+"+k)
		}
	}
	sort.Strings(out)
	return out
}

func treeDiff(t *testing.T, tree *BTree, oldRoot, curRoot uint64, prefix string) ([]string, DiffStats) {
	t.Helper()
	a, b := *tree, *tree
	a.Root, b.Root = oldRoot, curRoot
	var out []string
	var lastKey []byte
	stats, err := Diff(&a, &b, []byte(prefix), []byte(prefix), func(key, oldVal, newVal []byte) error {
		if lastKey != nil && bytes.Compare(key, lastKey) <= 0 {
			t.Fatalf("ключи не по порядку: %q после %q", key, lastKey)
		}
		lastKey = bytes.Clone(key)
		switch {
		case oldVal == nil:
			out = append(out, "+"+string(key))
		case newVal == nil:
			out = append(out, "-"+string(key))
		default:
			out = append(out, "~"+string(key))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out, stats
}

// случайные версии против diff в лоб, разные префиксы и диапазоны
func TestDiffRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	tree := keepAllTree()
	model := map[string]string{}
	type version struct {
		root  uint64
		model map[string]string
	}
	var versions []version
	snapshot := func() {
		copied := make(map[string]string, len(model))
		for k, v := range model {
			copied[k] = v
		}
		versions = append(versions, version{tree.Root, copied})
	}
	snapshot()
	for round := range 40 {
		for range 1 + rng.Intn(80) {
			key := fmt.Sprintf("%c%04d", 'a'+rng.Intn(3), rng.Intn(2000))
			if rng.Intn(4) == 0 {
				tree.Delete([]byte(key))
				delete(model, key)
			} else {
				val := fmt.Sprint(round, string(bytes.Repeat([]byte("v"), rng.Intn(200))))
				tree.Insert([]byte(key), []byte(val))
				model[key] = val
			}
		}
		snapshot()
	}
	for range 200 {
		x, y := versions[rng.Intn(len(versions))], versions[rng.Intn(len(versions))]
		for _, prefix := range []string{"", "a", "b", "c", "b01"} {
			got, _ := treeDiff(t, tree, x.root, y.root, prefix)
			want := bruteDiff(x.model, y.model, prefix)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("префикс %q: diff\n got  %v\n want %v", prefix, got, want)
			}
		}
	}
}

// одинаковые деревья не читаются, одно изменение в большом дереве это пара путей
func TestDiffSkipsSharedPages(t *testing.T) {
	tree := keepAllTree()
	for i := range 20000 {
		tree.Insert(fmt.Appendf(nil, "k%06d", i), bytes.Repeat([]byte("v"), 100))
	}
	before := tree.Root
	if got, stats := treeDiff(t, tree, before, before, ""); len(got) != 0 || stats.Pages != 0 {
		t.Fatalf("сам с собой: %v, прочитано %d страниц", got, stats.Pages)
	}
	tree.Insert([]byte("k010000"), []byte("changed"))
	got, stats := treeDiff(t, tree, before, tree.Root, "")
	if fmt.Sprint(got) != "[~k010000]" {
		t.Fatalf("diff %v", got)
	}
	height := treeHeight(tree)
	if stats.Pages > 4*height {
		t.Fatalf("одно изменение, а прочитано %d страниц (высота %d)", stats.Pages, height)
	}
}

// префиксы разные (таблицу удалили и создали заново), сравниваем по хвосту ключа
func TestDiffDifferentPrefixes(t *testing.T) {
	tree := keepAllTree()
	tree.Insert([]byte("p1-a"), []byte("1"))
	tree.Insert([]byte("p1-b"), []byte("2"))
	tree.Insert([]byte("p2-b"), []byte("2"))
	tree.Insert([]byte("p2-c"), []byte("3"))
	a, b := *tree, *tree
	var out []string
	Diff(&a, &b, []byte("p1-"), []byte("p2-"), func(key, oldVal, newVal []byte) error {
		out = append(out, fmt.Sprintf("%s %q %q", key, oldVal, newVal))
		return nil
	})
	want := `[p1-a "1" "" p2-c "" "3"]`
	if fmt.Sprint(out) != want {
		t.Fatalf("got %v\nwant %s", out, want)
	}
}
