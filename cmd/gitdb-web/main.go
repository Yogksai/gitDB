// веб морда, консоль и просмотр таблиц в браузере
//
//	go run ./cmd/gitdb-web my.db
//	go run ./cmd/gitdb-web -addr 127.0.0.1:9000 my.db
//
// файл базы залочен, так что пока работает веб, консоль gitdb этот же файл не откроет
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Yogksai/gitDB/table"
	"github.com/Yogksai/gitDB/web"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "адрес, авторизации нет, так что наружу открывать на свой страх и риск")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: gitdb-web [-addr host:port] <database file>")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}

	db := &table.DB{Path: flag.Arg(0)}
	if err := db.Open(); err != nil {
		log.Fatalln("open:", err)
	}
	server := web.New(db)
	httpServer := &http.Server{Addr: *addr, Handler: server, ReadHeaderTimeout: 10 * time.Second}

	failed := make(chan error, 1)
	go func() {
		failed <- httpServer.ListenAndServe()
	}()
	fmt.Printf("gitdb web: http://%s (%s)\n", *addr, db.Path)

	// ctrl+c, дожидаемся запросов, откатываем открытые транзакции и закрываем файл как положено
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case err := <-failed:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Println("listen:", err)
		}
	case <-ctx.Done():
		fmt.Println("\nвыключаюсь")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	httpServer.Shutdown(shutdownCtx)
	server.Close()
	if err := db.Close(); err != nil {
		log.Println("close:", err)
	}
}
