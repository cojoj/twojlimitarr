package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"fetchbay/internal/adapter"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) == 4 && os.Args[1] == "--extract" {
		if err := limitDecoder(); err != nil {
			return err
		}
		return adapter.DecodeArchive(os.Args[2], os.Args[3])
	}
	if len(os.Args) >= 4 && os.Args[1] == "--probe" {
		return runProbe(os.Args[2], os.Args[3:])
	}
	if len(os.Args) == 2 && os.Args[1] == "--healthcheck" {
		return healthCheck()
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		log.Print(adapter.Version)
		return nil
	}
	if len(os.Args) > 1 && (len(os.Args) != 3 || os.Args[1] != "--reconcile-balance") {
		return errors.New("expected no arguments, --healthcheck, --version or --reconcile-balance <settled GiB>")
	}
	syscall.Umask(0077)
	c, e := adapter.LoadConfig()
	if e != nil {
		return e
	}
	hooks := adapter.NewWebhooks(c)
	provider := c.Delivery(hooks)
	if len(os.Args) == 3 {
		if provider == nil {
			return errors.New("balance reconciliation requires the transfer account")
		}
		if c.Limits.Reserve == 0 {
			return errors.New("--reconcile-balance requires MIN_TRANSFER_REMAINING_GIB")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := adapter.ReconcileBalance(ctx, c.StatePath, provider, os.Args[2]); err != nil {
			return err
		}
		log.Print("Transfer balance reconciled. Paused downloads can be retried after startup.")
		return nil
	}
	validation := "off"
	if c.FFprobe != "" {
		if c.FFprobe, e = exec.LookPath(c.FFprobe); e != nil {
			return errors.New("FFPROBE_PATH does not point to a working ffprobe")
		}
		checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		check := exec.CommandContext(checkCtx, "/proc/self/exe", "--probe", c.FFprobe, "-version")
		check.Env = []string{}
		if check.Run() != nil {
			return errors.New("cannot start isolated ffprobe (requires a static binary, procfs and Linux Landlock ABI 4)")
		}
		validation = "ffprobe"
	}
	s, e := adapter.OpenStore(c.StatePath)
	if e != nil {
		return fmt.Errorf("could not open state database: %w", e)
	}
	defer s.Close()

	var catalog adapter.Catalog
	if c.SonarrURL != "" {
		catalog = adapter.NewSonarr(c.SonarrURL, c.SonarrKey)
	}
	q, e := adapter.NewQueue(s, provider, catalog, c.DownloadDir, c.FFprobe, c.DownloadsEnabled)
	if e != nil {
		return fmt.Errorf("could not open download directory: %w", e)
	}
	defer q.Close()
	q.Webhooks = hooks
	a := adapter.NewApp(c, s, catalog, q)
	listener, e := net.Listen("tcp", c.Listen)
	if e != nil {
		return fmt.Errorf("could not bind LISTEN_ADDR: %w", e)
	}
	defer listener.Close()
	if provider != nil {
		if err := q.RetireDisabledRecovery(); err != nil {
			return fmt.Errorf("could not retire disabled failure recovery: %w", err)
		}
		if err := s.NotifyRecovered(hooks); err != nil {
			return fmt.Errorf("could not clear interrupted download notifications: %w", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var workers sync.WaitGroup
	if hooks != nil {
		workers.Go(func() { hooks.Run(ctx, provider) })
	}
	if provider != nil {
		workers.Go(func() { q.Run(ctx) })
		workers.Go(func() { a.RunImportChecks(ctx) })
		workers.Go(func() { s.RunRetention(ctx, c.Retention) })
	}
	if c.RSSEnabled {
		a.Discovery = adapter.NewDiscovery(a, c.RSSSince)
		workers.Go(func() { a.Discovery.Run(ctx) })
	}
	server := &http.Server{
		Handler:           a,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      150 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 * 1024,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("Fetchbay %s listening on %s; downloads=%t server-downloads=%t media-validation=%s sonarr=%t radarr=%t RSS=%t", adapter.Version, c.Listen, c.DownloadsEnabled, c.ServerDownloadsEnabled, validation, c.SonarrURL != "", c.RadarrURL != "", c.RSSEnabled)
	e = server.Serve(listener)
	stop()
	<-done
	workers.Wait()
	if e != nil && e != http.ErrServerClosed {
		return fmt.Errorf("HTTP server stopped unexpectedly: %w", e)
	}
	return nil
}
