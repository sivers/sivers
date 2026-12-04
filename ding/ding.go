package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sive.rs/sivers/internal/xx"
	"syscall"
	"time"
)

func main() {
	if err := xx.InitDB(true); err != nil {
		log.Fatal(err)
	}
	if err := InitEmail(); err != nil {
		log.Fatal(err)
	}
	if err := InitActivityPub(); err != nil {
		log.Fatal(err)
	}
	if err := InitBluesky(); err != nil {
		log.Fatal(err)
	}
	if err := InitX(); err != nil {
		log.Fatal(err)
	}

	if err := InitTelegram(); err != nil {
		log.Fatal(err)
	}

	// fed_private.pem is already loaded above so leave it unveiled-away.
	for _, u := range [][2]string{
		{"/var/telegram", "rwc"},
		{"/tmp/.s.PGSQL.5432", "rw"},
		{"/var/www/code/b/public/sive.rs", "r"},
		{"/var/www/html/sive.rs", "rwc"},
		{"/var/www/html/nownownow.com/feed.xml", "wc"},
		{"/etc/resolv.conf", "r"},
		{"/etc/hosts", "r"},
		{"/etc/ssl/cert.pem", "r"},
		{"/etc/localtime", "r"},
	} {
		if err := xx.Unveil(u[0], u[1]); err != nil {
			log.Fatalf("unveil %s: %v", u[0], err)
		}
	}
	if err := xx.UnveilBlock(); err != nil {
		log.Fatalf("unveil block: %v", err)
	}
	// fattr/flock for TDLib SQLite
	if err := xx.PledgePromises("stdio inet dns unix rpath wpath cpath fattr flock"); err != nil {
		log.Fatalf("pledge: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listenerDone := make(chan struct{})
	go func() {
		listener(ctx)
		close(listenerDone)
	}()

	mux := router()
	srv := newHTTPServer(ctx, mux)
	go func() {
		log.Printf("ding server starting on %s", srv.Addr)
		err := srv.ListenAndServe()
		log.Printf("srv.ListenAndServe returned: %v", err)
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("ding shutdown")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP shutdown: %v", err)
	}
	shutdownCancel()
	select {
	case <-listenerDone:
	case <-time.After(30 * time.Second):
		log.Println("listener shutdown timed out")
	}

	closing, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	if err := tdlibClient.Close(closing); err != nil {
		log.Printf("Telegram shutdown: %v", err)
	}
	cancel()

	xx.DB.Close()
	log.Println("ding exit")
}

func newHTTPServer(ctx context.Context, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              "127.0.0.1:2407",
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}
