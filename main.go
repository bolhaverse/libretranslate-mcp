// libretranslate-mcp is a public MCP server (streamable HTTP, stateless) that gives AI agents
// translation through a LibreTranslate instance: translate, detect and languages, the same tools
// as the official LibreTranslate MCP, with limits in front so a public endpoint can't overload
// the instance. It keeps nothing and never logs the text. See README.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"gitlab.gutocarvalho.net/open/base/goweb/logkit"
	"gitlab.gutocarvalho.net/open/base/goweb/metrics"
)

// config holds every setting. All of them come from LIBRETRANSLATE_MCP_* environment variables
// (see .env.example); nothing is read from disk.
type config struct {
	listen      string        // address to listen on, host:port; ":8080" listens on every address
	apiURL      string        // LibreTranslate base URL, e.g. http://libretranslate.bolha-tools.svc.cluster.local
	apiKey      string        // optional LibreTranslate API key
	maxChars    int           // longest text accepted by translate and detect
	concurrency int           // calls to LibreTranslate at the same time
	wait        time.Duration // how long a call waits for a free slot before "busy"
	timeout     time.Duration // budget of one LibreTranslate call

	metrics metrics.Config // the /metrics listener; off when empty
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback, lo, hi int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be a number from %d to %d, got %q", key, lo, hi, v)
	}
	return n, nil
}

func envDuration(key string, fallback, lo, hi time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < lo || d > hi {
		return 0, fmt.Errorf("%s must be a duration from %s to %s, got %q", key, lo, hi, v)
	}
	return d, nil
}

func loadConfig() (config, error) {
	c := config{
		listen: env("LIBRETRANSLATE_MCP_LISTEN", ":8080"),
		apiURL: os.Getenv("LIBRETRANSLATE_MCP_API_URL"),
		apiKey: os.Getenv("LIBRETRANSLATE_MCP_API_KEY"),
	}
	if _, _, err := net.SplitHostPort(c.listen); err != nil {
		return c, fmt.Errorf("LIBRETRANSLATE_MCP_LISTEN must be host:port or :port, got %q", c.listen)
	}
	c.metrics.Listen = os.Getenv("LIBRETRANSLATE_MCP_METRICS_LISTEN")
	if c.metrics.Check() != nil {
		return c, fmt.Errorf("LIBRETRANSLATE_MCP_METRICS_LISTEN must be host:port or :port, got %q", c.metrics.Listen)
	}
	u, err := url.Parse(c.apiURL)
	if c.apiURL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return c, fmt.Errorf("LIBRETRANSLATE_MCP_API_URL must be the LibreTranslate base URL (http or https), got %q", c.apiURL)
	}
	if c.maxChars, err = envInt("LIBRETRANSLATE_MCP_MAX_CHARS", 5000, 1, 100000); err != nil {
		return c, err
	}
	if c.concurrency, err = envInt("LIBRETRANSLATE_MCP_CONCURRENCY", 2, 1, 32); err != nil {
		return c, err
	}
	if c.wait, err = envDuration("LIBRETRANSLATE_MCP_WAIT", 5*time.Second, 0, 20*time.Second); err != nil {
		return c, err
	}
	// Each call must finish inside the server's WriteTimeout (60s), wait included.
	if c.timeout, err = envDuration("LIBRETRANSLATE_MCP_TIMEOUT", 30*time.Second, time.Second, 35*time.Second); err != nil {
		return c, err
	}
	return c, nil
}

// healthURL is where the container healthcheck finds the server. It follows
// LIBRETRANSLATE_MCP_LISTEN: a wildcard or empty host means "this machine".
func healthURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

func healthcheck() int {
	u, err := healthURL(env("LIBRETRANSLATE_MCP_LISTEN", ":8080"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(u) // #nosec G107 -- local health probe, URL built from our own listen address
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func main() {
	health := flag.Bool("healthcheck", false, "probe the local server and exit (for the container healthcheck)")
	flag.Parse()
	if *health {
		os.Exit(healthcheck())
	}
	logkit.Init("libretranslate-mcp", version) // one JSON object per line from here on
	cfg, err := loadConfig()
	if err != nil {
		logkit.Fatal(err)
	}
	s := newServer(cfg)
	m := s.newMetrics()
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           m.HTTP(s.routes()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second, // wait + LibreTranslate timeout stay below this
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := m.Start(ctx, cfg.metrics.Listen); err != nil {
		logkit.Fatal(err)
	}
	log.Printf("libretranslate-mcp %s listening on %s, max %d chars, %d at a time", version, cfg.listen, cfg.maxChars, cfg.concurrency)
	if err := s.probes.Serve(ctx, srv); err != nil { // returns after the requests in flight end
		logkit.Fatal(err)
	}
}
