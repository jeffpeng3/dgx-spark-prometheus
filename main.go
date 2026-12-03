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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"dgx-spark-prometheus/collectors"
)

func main() {
	listenAddr := flag.String("listen", ":9835", "Address to listen on for Prometheus metrics")
	flag.Parse()

	// Resolve hostname for global "host" label
	hostname, err := os.Hostname()
	if err != nil {
		log.Fatalf("failed to get hostname: %v", err)
	}

	// Wrap the default registerer to add "host" label to all metrics
	registry := prometheus.WrapRegistererWith(
		prometheus.Labels{"host": hostname},
		prometheus.DefaultRegisterer,
	)

	// Register all collectors
	registry.MustRegister(collectors.NewCPUCollector())
	registry.MustRegister(collectors.NewGPUCollector())
	registry.MustRegister(collectors.NewMemoryCollector())
	registry.MustRegister(collectors.NewDiskCollector())
	registry.MustRegister(collectors.NewLoadCollector())
	registry.MustRegister(collectors.NewNetworkCollector())

	mux := http.NewServeMux()

	// Landing page
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!DOCTYPE html>
<html>
<head><title>DGX Spark Prometheus Exporter</title></head>
<body>
<h1>DGX Spark Prometheus Exporter</h1>
<p><a href="/metrics">Metrics</a></p>
</body>
</html>`)
	})

	// Prometheus metrics endpoint
	mux.Handle("/metrics", promhttp.Handler())

	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Printf("DGX Spark Prometheus Exporter listening on %s", *listenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	// Shut down cleanly on SIGINT/SIGTERM (docker stop, systemctl stop)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-serverErr:
		log.Fatalf("http server failed: %v", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown failed: %v", err)
	}
}
