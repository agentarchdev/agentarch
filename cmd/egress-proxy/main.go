// Command egress-proxy is the run pod's only path to the internet.
//
// It listens for HTTP CONNECT tunnels (and plain HTTP for completeness) and
// forwards a request only when the requested host is on its allow-list. The
// allow-list is a file of bare hostnames; an empty or missing list stops the
// process, so a bad deployment cannot fail open.
//
// The chart runs it as a Deployment in the control-plane namespace and mounts
// the list from a ConfigMap. Environment overrides make it runnable outside a
// cluster:
//
//	EGRESS_PROXY_LISTEN       listen address (default ":8080")
//	EGRESS_PROXY_HOSTS_FILE   allow-list file (default "/etc/agentarch-egress-proxy/hosts.txt")
//	EGRESS_PROXY_HOSTS        comma-separated hosts added to the file's list
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/agentarchdev/agentarch/internal/egressproxy"
)

func main() {
	listen := flag.String("listen", envOr("EGRESS_PROXY_LISTEN", ":8080"), "address to listen on")
	hostsFile := flag.String("hosts-file", envOr("EGRESS_PROXY_HOSTS_FILE", "/etc/agentarch-egress-proxy/hosts.txt"), "file with one allowed hostname per line")
	hosts := flag.String("hosts", os.Getenv("EGRESS_PROXY_HOSTS"), "comma-separated allowed hostnames added to the file's list")
	flag.Parse()

	logger := log.New(os.Stdout, "egress-proxy: ", log.LstdFlags|log.LUTC)

	allowed, err := loadHosts(*hostsFile, *hosts)
	if err != nil {
		logger.Fatalf("configuration: %v", err)
	}

	proxy, err := egressproxy.New(egressproxy.Config{
		AllowedHosts: allowed,
		Logger:       logger,
	})
	if err != nil {
		logger.Fatalf("configuration: %v", err)
	}
	if len(allowed) == 0 {
		logger.Fatal("configuration: no allowed hosts")
	}
	logger.Printf("listening on %s with %d allow-listed hosts", *listen, len(allowed))

	server := &http.Server{
		Addr:              *listen,
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("serve: %v", err)
		}
	}()

	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		logger.Printf("shutdown: %v", err)
	}
}

// loadHosts combines the file and the environment list. A file that does not
// exist is only tolerated when the environment supplied hosts, so a local
// invocation works without a mount while a broken deployment still fails.
func loadHosts(path, extra string) ([]string, error) {
	fromEnv := splitList(extra)
	hosts, err := egressproxy.ReadHosts(path)
	if err != nil {
		if len(fromEnv) == 0 {
			return nil, err
		}
		hosts = nil
	}
	return append(hosts, fromEnv...), nil
}

func splitList(raw string) []string {
	var out []string
	for _, entry := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
