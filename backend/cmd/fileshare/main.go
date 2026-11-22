package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"fileshare/backend/internal/fileshare"
	"github.com/aws/aws-lambda-go/lambda"
)

func main() {
	app, err := fileshare.NewFromEnv(context.Background())
	if err != nil {
		log.Fatal("Fileshare configuration is invalid; check required environment settings")
	}
	address := os.Getenv("LISTEN_ADDR")
	if address == "" {
		lambda.Start(app.HandleLambda)
		return
	}
	staticDir := os.Getenv("STATIC_DIR")
	if staticDir == "" {
		staticDir = "web/dist"
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", app)
	mux.Handle("/d/", app)
	mux.Handle("/", http.FileServer(http.Dir(staticDir)))
	server := &http.Server{
		Addr: address, Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: time.Minute,
		MaxHeaderBytes: 16 * 1024, ErrorLog: log.New(io.Discard, "", 0),
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	log.Print("Fileshare HTTP server starting")
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal("Fileshare HTTP server stopped unexpectedly")
	}
}
