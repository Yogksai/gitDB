// импорт и экспорт csv, как \copy в psql
//
//	\copy users FROM 'users.csv' WITH (FORMAT csv, HEADER)
//	\copy users (id, name) FROM 'part.csv' CSV
//	\copy users TO 'users.csv' CSV HEADER
//	\copy (SELECT name, count(*) FROM orders GROUP BY name) TO 'report.csv' CSV HEADER
//	\copy big FROM 'big.csv' WITH (FORMAT csv, HEADER, BATCH 10000)  -- BATCH наше, в postgres такого нет
//
// \copy это команда клиента (консоли или веба), а не sql, файл читает тот кто команду набрал
// вставка идет прямо в table, мимо парсера sql, так в разы быстрее
package csvio

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Yogksai/gitDB/btree"
	"github.com/Yogksai/gitDB/ql"
	"github.com/Yogksai/gitDB/table"
)

type Copy struct {
	Table     string   // FROM и TO таблицы
	Query     string   // \copy (select ...) TO
	Cols      []string // \copy t (a, b) FROM, nil значит по заголовку или все колонки
	From      bool     // true импорт, false экспорт
	File      string
	Header    bool
	Delimiter rune
	Batch     int // коммитить каждые Batch строк, 0 значит все одной транзакцией
}

// ParseCopy разбирает \copy, руками, sql парсер тут не нужен
func ParseCopy(text string) (*Copy, error) {
	rest := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), ";"))
	word, rest := nextWord(rest)
	if !strings.EqualFold(word, `\copy`) {
		return nil, errors.New(`expected \copy`)
	}
	cmd := &Copy{Delimiter: ','}

	if strings.HasPrefix(rest, "(") {
		end := matchingParen(rest)
		if end < 0 {
			return nil, errors.New("unterminated query in parentheses")
		}
		cmd.Query = strings.TrimSpace(rest[1:end])
		rest = strings.TrimSpace(rest[end+1:])
	} else {
		cmd.Table, rest = nextWord(rest)
		cmd.Table = strings.ToLower(cmd.Table)
		if strings.HasPrefix(rest, "(") {
			end := strings.IndexByte(rest, ')')
			if end < 0 {
				return nil, errors.New("unterminated column list")
			}
			for _, col := range strings.Split(rest[1:end], ",") {
				cmd.Cols = append(cmd.Cols, strings.ToLower(strings.TrimSpace(col)))
			}
			rest = strings.TrimSpace(rest[end+1:])
		}
	}
	if cmd.Table == "" && cmd.Query == "" {
		return nil, errors.New("expected table name or (query)")
	}

	direction, rest := nextWord(rest)
	switch strings.ToLower(direction) {
	case "from":
		cmd.From = true
	case "to":
	default:
		return nil, errors.New("expected FROM or TO")
	}
	if cmd.From && cmd.Query != "" {
		return nil, errors.New("COPY (query) FROM is not supported, only TO")
	}
	if !strings.HasPrefix(rest, "'") {
		return nil, errors.New("expected file name in single quotes")
	}
	end := strings.IndexByte(rest[1:], '\'')
	if end < 0 {
		return nil, errors.New("unterminated file name")
	}
	cmd.File, rest = rest[1:end+1], strings.TrimSpace(rest[end+2:])
	if err := parseOptions(cmd, rest); err != nil {
		return nil, err
	}
	return cmd, nil
}

// и старый стиль CSV HEADER DELIMITER ';', и новый WITH (FORMAT csv, HEADER true)
func parseOptions(cmd *Copy, text string) error {
	text = strings.TrimSpace(text)
	if word, rest := nextWord(text); strings.EqualFold(word, "with") {
		text = rest
	}
	words, err := optionWords(text)
	if err != nil {
		return err
	}
	for i := 0; i < len(words); i++ {
		arg := func() string {
			if i+1 < len(words) {
				i++
				return words[i]
			}
			return ""
		}
		switch strings.ToLower(words[i]) {
		case "csv":
		case "format":
			if format := strings.ToLower(arg()); format != "csv" {
				return fmt.Errorf("only FORMAT csv is supported, not %q", format)
			}
		case "header":
			cmd.Header = true
			if i+1 < len(words) {
				switch strings.ToLower(words[i+1]) {
				case "true", "on":
					i++
				case "false", "off":
					cmd.Header = false
					i++
				}
			}
		case "delimiter":
			delim := arg()
			if len(delim) < 2 || delim[0] != '\'' {
				return errors.New("DELIMITER needs a quoted character, like DELIMITER ';'")
			}
			delim = delim[1 : len(delim)-1]
			if utf8.RuneCountInString(delim) != 1 {
				return errors.New("COPY delimiter must be a single character")
			}
			cmd.Delimiter, _ = utf8.DecodeRuneInString(delim)
		case "batch":
			n, err := strconv.Atoi(arg())
			if err != nil || n < 1 {
				return errors.New("BATCH must be a positive number")
			}
			cmd.Batch = n
		default:
			return fmt.Errorf("option %q not recognized", words[i])
		}
	}
	return nil
}

// слова опций, запятые и скобки разделители, но ',' в кавычках это одно слово
func optionWords(text string) ([]string, error) {
	var words []string
	for i := 0; i < len(text); {
		switch ch := text[i]; {
		case strings.IndexByte(" \t\n,()", ch) >= 0:
			i++
		case ch == '\'':
			end := strings.IndexByte(text[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated quoted string in options")
			}
			words = append(words, text[i:i+end+2])
			i += end + 2
		default:
			end := i
			for end < len(text) && strings.IndexByte(" \t\n,()'", text[end]) < 0 {
				end++
			}
			words = append(words, text[i:end])
			i = end
		}
	}
	return words, nil
}

func nextWord(text string) (string, string) {
	text = strings.TrimSpace(text)
	end := strings.IndexAny(text, " \t\n(")
	if end < 0 {
		return text, ""
	}
	return text[:end], strings.TrimSpace(text[end:])
}

// закрывающая скобка для открывающей в начале, скобки в 'строках' не считаем
func matchingParen(text string) int {
	depth := 0
	inString := false
	for i := 0; i < len(text); i++ {
		switch ch := text[i]; {
		case ch == '\'':
			inString = !inString
		case inString:
		case ch == '(':
			depth++
		case ch == ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// Импорт
//
// колонки по заголовку (в postgres HEADER просто пропускает первую строку, у нас она реально мапит колонки,
// так порядок колонок в файле может быть любым), без заголовка по порядку таблицы
// NULL нет, поэтому в файле должны быть все колонки таблицы, пустая ячейка в int это ошибка
//
// по умолчанию все одной транзакцией, ошибка на любой строке откатывает весь файл
// но вся транзакция до коммита живет в памяти, на гигабайтном файле это смерть,
// поэтому есть BATCH, тогда при ошибке пачки до нее уже в базе

func Import(db *table.DB, cmd *Copy, input io.Reader) (int, error) {
	reader := csv.NewReader(input)
	reader.Comma = cmd.Delimiter
	reader.FieldsPerRecord = -1 // количество проверяем сами, чтобы ошибка была понятнее
	reader.ReuseRecord = true

	message := fmt.Sprintf("\\copy %s FROM '%s'", cmd.Table, filepath.Base(cmd.File))
	var tx table.DBTX
	db.Begin(&tx)
	tx.AddMessage(message)
	open := true
	defer func() {
		if open {
			db.Abort(&tx)
		}
	}()
	tdef := table.GetTableDef(&tx, cmd.Table)
	if tdef == nil || strings.HasPrefix(cmd.Table, "@") {
		return 0, fmt.Errorf("relation %q does not exist", cmd.Table)
	}

	cols := cmd.Cols
	if cmd.Header {
		header, err := reader.Read()
		if err == io.EOF {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if cols == nil {
			for _, name := range header {
				cols = append(cols, strings.ToLower(strings.TrimSpace(name)))
			}
		}
	}
	if cols == nil {
		cols = tdef.Cols
	}
	types := make([]uint32, len(cols))
	for i, col := range cols {
		idx := slices.Index(tdef.Cols, col)
		if idx < 0 {
			return 0, fmt.Errorf("column %q of relation %q does not exist", col, cmd.Table)
		}
		types[i] = tdef.Types[idx]
	}
	for _, col := range tdef.Cols {
		if !slices.Contains(cols, col) {
			return 0, fmt.Errorf("column %q is missing in the file, NULL is not supported so every column is needed", col)
		}
	}

	committed, pending := 0, 0
	for {
		fields, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return committed, err
		}
		line, _ := reader.FieldPos(0)
		if len(fields) != len(cols) {
			return committed, fmt.Errorf("line %d: expected %d columns, got %d", line, len(cols), len(fields))
		}
		rec := table.Record{Cols: cols, Vals: make([]table.Value, len(cols))}
		for i, field := range fields {
			if types[i] == table.TYPE_INT64 {
				num, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
				if err != nil {
					return committed, fmt.Errorf("line %d, column %s: invalid integer %q", line, cols[i], field)
				}
				rec.Vals[i] = table.Value{Type: table.TYPE_INT64, I64: num}
			} else {
				rec.Vals[i] = table.Value{Type: table.TYPE_BYTES, Str: []byte(field)} // копия, reader переиспользует память
			}
		}
		inserted, err := tx.Insert(cmd.Table, rec)
		if err != nil {
			return committed, fmt.Errorf("line %d: %w", line, err)
		}
		if !inserted {
			return committed, fmt.Errorf("line %d: duplicate key value violates unique constraint %q", line, cmd.Table+"_pkey")
		}
		pending++
		if cmd.Batch > 0 && pending == cmd.Batch {
			open = false
			if err := db.Commit(&tx); err != nil {
				return committed, err
			}
			committed += pending
			pending = 0
			db.Begin(&tx)
			tx.AddMessage(message)
			open = true
		}
	}
	open = false
	if err := db.Commit(&tx); err != nil {
		return committed, err
	}
	return committed + pending, nil
}

// Экспорт

// ExportTable пишет таблицу по pk строку за строкой, вся таблица в память не грузится
func ExportTable(db *table.DB, cmd *Copy, output io.Writer) (int, error) {
	var tx table.DBTX
	db.Begin(&tx)
	defer db.Abort(&tx) // только читаем
	tdef := table.GetTableDef(&tx, cmd.Table)
	if tdef == nil || strings.HasPrefix(cmd.Table, "@") {
		return 0, fmt.Errorf("relation %q does not exist", cmd.Table)
	}
	cols := cmd.Cols
	if cols == nil {
		cols = tdef.Cols
	}
	positions := make([]int, len(cols))
	for i, col := range cols {
		if positions[i] = slices.Index(tdef.Cols, col); positions[i] < 0 {
			return 0, fmt.Errorf("column %q of relation %q does not exist", col, cmd.Table)
		}
	}

	writer := newWriter(cmd, output)
	if cmd.Header {
		writer.Write(cols)
	}
	sc := table.Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
	if err := tx.Scan(cmd.Table, &sc); err != nil {
		return 0, err
	}
	count := 0
	fields := make([]string, len(cols))
	for ; sc.Valid(); sc.Next() {
		var rec table.Record
		if err := sc.Deref(&rec); err != nil {
			return count, err
		}
		for i, pos := range positions {
			fields[i] = cellText(rec.Vals[pos])
		}
		if err := writer.Write(fields); err != nil {
			return count, err
		}
		count++
	}
	writer.Flush()
	return count, writer.Error()
}

// ExportQuery результат select, тут уже все в памяти, так устроен ql
func ExportQuery(db *table.DB, cmd *Copy, output io.Writer) (int, error) {
	res, err := ql.Exec(db, cmd.Query)
	if err != nil {
		return 0, err
	}
	if res.Names == nil {
		return 0, errors.New("COPY (query) needs a SELECT")
	}
	writer := newWriter(cmd, output)
	if cmd.Header {
		writer.Write(res.Names)
	}
	fields := make([]string, len(res.Names))
	for _, row := range res.Rows {
		for i, val := range row {
			fields[i] = cellText(val)
		}
		writer.Write(fields)
	}
	writer.Flush()
	return len(res.Rows), writer.Error()
}

// Export таблица или запрос, смотря что в команде
func Export(db *table.DB, cmd *Copy, output io.Writer) (int, error) {
	if cmd.Query != "" {
		return ExportQuery(db, cmd, output)
	}
	return ExportTable(db, cmd, output)
}

func newWriter(cmd *Copy, output io.Writer) *csv.Writer {
	writer := csv.NewWriter(output)
	writer.Comma = cmd.Delimiter
	return writer
}

func cellText(val table.Value) string {
	if val.Type == table.TYPE_INT64 {
		return strconv.FormatInt(val.I64, 10)
	}
	return string(val.Str)
}
