package btree

// assert проверка инвариантов
func assert(cond bool) {
	if !cond {
		panic("assertion failure")
	}
}
