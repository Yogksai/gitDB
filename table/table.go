package table

// Таблицы поверх kv
// строка таблицы это одна пара в kv
//   - ключ = префикс таблицы + колонки primary key
//   - значение = все остальные колонки
// префикс нужен чтобы таблицы не смешивались в одном дереве
//
// вторичный индекс это просто еще пачка ключей в том же дереве
//   - ключ = префикс индекса + колонки индекса + колонки pk
//   - значение пустое
// pk дописываем в конец, чтобы ключи были уникальные даже если колонки индекса совпали,
// и чтобы по ключу индекса потом найти саму строку

const (
	TYPE_BYTES = 1 // строка, по факту любые байты
	TYPE_INT64 = 2
)

// Value одна ячейка, Type говорит какое поле живое
// 0 значит пусто, значения нет
type Value struct {
	Type uint32
	I64  int64
	Str  []byte
}

// Record строка, колонки и значения по порядку
type Record struct {
	Cols []string
	Vals []Value
}

func (rec *Record) AddStr(col string, val []byte) *Record {
	rec.Cols = append(rec.Cols, col)
	rec.Vals = append(rec.Vals, Value{Type: TYPE_BYTES, Str: val})
	return rec
}

func (rec *Record) AddInt64(col string, val int64) *Record {
	rec.Cols = append(rec.Cols, col)
	rec.Vals = append(rec.Vals, Value{Type: TYPE_INT64, I64: val})
	return rec
}

func (rec *Record) Get(col string) *Value {
	for i, name := range rec.Cols {
		if name == col {
			return &rec.Vals[i]
		}
	}
	return nil
}

// TableDef схема таблицы
// Indexes[0] это primary key, остальные вторичные индексы
// у каждого индекса свой префикс, выдаются при создании таблицы
//
// поля ниже Prefixes появились позже, у старых баз их в json нет и они просто пустые
type TableDef struct {
	Name     string
	Types    []uint32
	Cols     []string
	Indexes  [][]string
	Prefixes []uint32
	// UniqueCols[i] сколько первых колонок индекса i уникальны, 0 обычный индекс, nil нигде нет unique
	UniqueCols   []int        `json:",omitempty"`
	ForeignKeys  []ForeignKey `json:",omitempty"`
	ReferencedBy []string     `json:",omitempty"` // кто на нас ссылается, чтобы при удалении знать где искать детей
}

func (tdef *TableDef) hasConstraints() bool {
	return tdef.UniqueCols != nil || tdef.ForeignKeys != nil || tdef.ReferencedBy != nil
}

// сколько первых колонок это primary key
func (tdef *TableDef) PKeys() int {
	return len(tdef.Indexes[0])
}

// две служебные таблицы, сами лежат в том же kv
//   - @table схемы всех таблиц, name -> json схемы
//   - @meta всякая служебка, например следующий свободный префикс

var TDEF_META = &TableDef{
	Name:     "@meta",
	Types:    []uint32{TYPE_BYTES, TYPE_BYTES},
	Cols:     []string{"key", "val"},
	Indexes:  [][]string{{"key"}},
	Prefixes: []uint32{1},
}

var TDEF_TABLE = &TableDef{
	Name:     "@table",
	Types:    []uint32{TYPE_BYTES, TYPE_BYTES},
	Cols:     []string{"name", "def"},
	Indexes:  [][]string{{"name"}},
	Prefixes: []uint32{2},
}
