// консоль для базы, косит под psql
//
//	go run ./cmd/gitdb my.db
//	gitdb=> CREATE TABLE books (id bigint PRIMARY KEY, title text, year int);
//	gitdb=> CREATE INDEX ON books (year);
//	gitdb=> INSERT INTO books VALUES (1, 'SICP', 1985), (2, 'DDIA', 2017);
//	gitdb=> SELECT * FROM books WHERE year > 1990;
//
// запрос заканчивается на ;, можно писать в несколько строк
// BEGIN ... COMMIT работает, \q выход
// можно и скормить файл, gitdb my.db < script.sql
package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"GitDB/ql"
	"GitDB/table"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gitdb <database file>")
		os.Exit(2)
	}
	db := &table.DB{Path: os.Args[1]}
	if err := db.Open(); err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	defer db.Close()
	session := ql.NewSession(db)
	defer session.Close() // незакоммиченное при выходе откатывается

	interactive := isTerminal(os.Stdin) // из файла приглашение не печатаем
	input := bufio.NewScanner(os.Stdin)
	var buf strings.Builder
	prompt := func() {
		if !interactive {
			return
		}
		// как в psql, * значит открыта транзакция, - значит запрос не дописан
		mark := "="
		if buf.Len() > 0 {
			mark = "-"
		}
		if session.InTransaction() {
			mark += "*"
		}
		fmt.Printf("gitdb%s> ", mark)
	}
	for prompt(); input.Scan(); prompt() {
		line := input.Text()
		if buf.Len() == 0 && strings.TrimSpace(line) == `\q` {
			return
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
		stmts, rest := splitStatements(buf.String())
		buf.Reset()
		buf.WriteString(rest)
		for _, sql := range stmts {
			res, err := session.Exec(sql)
			if err != nil {
				fmt.Println("ERROR: ", err)
				continue
			}
			printResult(res)
		}
	}
}

// режем по ; но не внутри 'строк', "имен" и -- комментов
// rest это недописанный хвост
func splitStatements(text string) (stmts []string, rest string) {
	start := 0
	var quote byte
	for i := 0; i < len(text); i++ {
		ch := text[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0 // '' внутри строки это две кавычки подряд, закрылась и открылась, сработает само
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '-' && i+1 < len(text) && text[i+1] == '-':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case ch == ';':
			if sql := text[start : i+1]; strings.Trim(sql, " \t\r\n;") != "" {
				stmts = append(stmts, sql)
			}
			start = i + 1
		}
	}
	rest = text[start:]
	if strings.TrimSpace(rest) == "" {
		rest = ""
	}
	return stmts, rest
}

// select печатаем табличкой как psql, остальное просто тегом (INSERT 0 2)
//
//	 id | title | year
//	----+-------+------
//	  2 | DDIA  | 2017
//	(1 row)
func printResult(res *ql.QLResult) {
	if res.Names == nil {
		fmt.Println(res.Tag)
		return
	}
	cells := make([][]string, len(res.Rows))
	widths := make([]int, len(res.Names))
	isNumber := make([]bool, len(res.Names))
	for i, name := range res.Names {
		widths[i] = utf8.RuneCountInString(name)
	}
	for r, row := range res.Rows {
		for i, val := range row {
			text := string(val.Str)
			if val.Type == table.TYPE_INT64 {
				text = fmt.Sprint(val.I64)
				isNumber[i] = true
			}
			cells[r] = append(cells[r], text)
			widths[i] = max(widths[i], utf8.RuneCountInString(text))
		}
	}

	var header, line []string
	for i, name := range res.Names {
		gap := widths[i] - utf8.RuneCountInString(name) // заголовок по центру
		header = append(header, strings.Repeat(" ", gap/2)+name+strings.Repeat(" ", gap-gap/2))
		line = append(line, strings.Repeat("-", widths[i]+2))
	}
	fmt.Println(strings.TrimRight(" "+strings.Join(header, " | "), " "))
	fmt.Println(strings.Join(line, "+"))
	for _, row := range cells {
		var out []string
		for i, text := range row {
			gap := strings.Repeat(" ", widths[i]-utf8.RuneCountInString(text))
			if isNumber[i] {
				out = append(out, gap+text) // числа вправо
			} else {
				out = append(out, text+gap)
			}
		}
		fmt.Println(strings.TrimRight(" "+strings.Join(out, " | "), " "))
	}
	if len(cells) == 1 {
		fmt.Println("(1 row)")
	} else {
		fmt.Printf("(%d rows)\n", len(cells))
	}
	fmt.Println()
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
