// консоль для базы
//
//	go run ./cmd/gitdb my.db
//	gitdb> create table books (id int64, title string, year int64, index (year), primary key (id));
//	gitdb> insert into books (id, title, year) values (1, 'SICP', 1985), (2, 'DDIA', 2017);
//	gitdb> select * from books index by year > 1990;
//
// запрос заканчивается на ;, можно писать в несколько строк
// можно и скормить файл, gitdb my.db < script.sql
package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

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

	interactive := isTerminal(os.Stdin) // из файла приглашение не печатаем
	input := bufio.NewScanner(os.Stdin)
	var buf strings.Builder
	prompt := func() {
		if !interactive {
			return
		}
		if buf.Len() == 0 {
			fmt.Print("gitdb> ")
		} else {
			fmt.Print("   ... ")
		}
	}
	for prompt(); input.Scan(); prompt() {
		buf.WriteString(input.Text())
		buf.WriteByte('\n')
		if !strings.HasSuffix(strings.TrimSpace(buf.String()), ";") {
			continue // запрос еще не дописан
		}
		sql := buf.String()
		buf.Reset()
		res, err := ql.Exec(db, sql)
		if err != nil {
			fmt.Println("error:", err)
			continue
		}
		printResult(res, sql)
	}
}

func printResult(res *ql.QLResult, sql string) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(sql)), "select") {
		fmt.Printf("ok, %d row(s) affected\n", res.Affected)
		return
	}
	out := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(out, strings.Join(res.Names, "\t"))
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for i, val := range row {
			if val.Type == table.TYPE_BYTES {
				cells[i] = string(val.Str)
			} else {
				cells[i] = fmt.Sprint(val.I64)
			}
		}
		fmt.Fprintln(out, strings.Join(cells, "\t"))
	}
	out.Flush()
	fmt.Printf("(%d row(s))\n", len(res.Rows))
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
