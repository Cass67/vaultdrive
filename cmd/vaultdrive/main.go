package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Cass67/vaultdrive/internal/api"
	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/drive"
	"github.com/Cass67/vaultdrive/internal/mega"
	"github.com/Cass67/vaultdrive/web"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "run HTTP healthcheck against local server and exit")
	flag.Parse()

	env := config.LoadEnv()
	if *healthcheck {
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%s/healthz", env.Port))
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		os.Exit(0)
	}
	store, err := config.NewStore(env)
	if err != nil {
		log.Fatalf("init config store: %v", err)
	}

	webFS, err := web.FS()
	if err != nil {
		log.Fatalf("init embedded web assets: %v", err)
	}

	driveClient := drive.NewClient(store)
	megaClient := mega.NewClient()
	migrator := mega.NewMigrator(megaClient, driveClient)
	srv := api.NewServer(store, driveClient, megaClient, migrator, webFS)

	httpServer := &http.Server{
		Addr:              ":" + env.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	go func() {
		log.Printf("VaultDrive listening on :%s (base URL: %s, data dir: %s)", env.Port, env.BaseURL, env.DataDir)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server error: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	log.Println("Shutting down VaultDrive...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
}
