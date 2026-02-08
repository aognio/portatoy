package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const version = "1.0.0"

type RateSpec struct {
	Limit     int
	Window    time.Duration
	Unlimited bool
}

type Token struct {
	Value  string
	Rate   *RateSpec
}

type Config struct {
	Listen     string
	Upstream   *url.URL
	GlobalRate *RateSpec
	Tokens     map[string]*Token
	ErrorFormat string
	ErrorFormatSet bool
}

type rateState struct {
	windowStart time.Time
	count       int
}

type RateLimiter struct {
	mu     sync.Mutex
	states map[string]*rateState
}

func NewRateLimiter() *RateLimiter {
	return &RateLimiter{states: make(map[string]*rateState)}
}

func (rl *RateLimiter) Allow(token string, spec RateSpec) bool {
	if spec.Unlimited {
		return true
	}
	if spec.Limit <= 0 || spec.Window <= 0 {
		return true
	}

	now := time.Now()

	rl.mu.Lock()
	defer rl.mu.Unlock()

	state := rl.states[token]
	if state == nil {
		state = &rateState{windowStart: now, count: 0}
		rl.states[token] = state
	}

	if now.Sub(state.windowStart) >= spec.Window {
		state.windowStart = now
		state.count = 0
	}

	if state.count >= spec.Limit {
		return false
	}

	state.count++
	return true
}

func main() {
	var configPath string
	var verbose bool

	flag.StringVar(&configPath, "config", "", "path to config file")
	flag.BoolVar(&verbose, "verbose", false, "enable verbose logging")
	flag.Parse()

	if configPath == "" {
		fmt.Fprintln(os.Stderr, "error: --config is required")
		os.Exit(1)
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(1)
	}

	if !verbose {
		log.SetOutput(os.Stdout)
		log.SetFlags(0)
	}

	handler := newHandler(cfg, verbose)

	server := &http.Server{
		Addr:    cfg.Listen,
		Handler: handler,
	}

	if verbose {
		log.Printf("listening on %s -> %s", cfg.Listen, cfg.Upstream.String())
	}

	if err := server.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "server error:", err)
		os.Exit(1)
	}
}

func newHandler(cfg *Config, verbose bool) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(cfg.Upstream)
	proxy.ModifyResponse = func(resp *http.Response) error {
		resp.Header.Set("X-PortaToy-Version", version)
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if verbose {
			log.Printf("upstream error: %s %s: %v", r.Method, r.URL.Path, err)
		}
		writeError(w, http.StatusBadGateway, cfg.ErrorFormat)
	}

	limiter := NewRateLimiter()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-PortaToy-Version", version)

		if verbose {
			log.Printf("request: %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		}

		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(auth, "Bearer ") {
			if verbose {
				log.Printf("auth failure: missing bearer")
			}
			writeError(w, http.StatusUnauthorized, cfg.ErrorFormat)
			return
		}

		tokenValue := strings.TrimSpace(auth[len("Bearer "):])
		if tokenValue == "" || strings.Contains(tokenValue, " ") {
			if verbose {
				log.Printf("auth failure: malformed bearer")
			}
			writeError(w, http.StatusUnauthorized, cfg.ErrorFormat)
			return
		}

		tok := cfg.Tokens[tokenValue]
		if tok == nil {
			if verbose {
				log.Printf("auth failure: unknown token")
			}
			writeError(w, http.StatusForbidden, cfg.ErrorFormat)
			return
		}

		if spec := effectiveRate(tok, cfg.GlobalRate); spec != nil && !limiter.Allow(tok.Value, *spec) {
			if verbose {
				log.Printf("rate limited")
			}
			writeError(w, http.StatusTooManyRequests, cfg.ErrorFormat)
			return
		}

		proxy.ServeHTTP(w, r)
	})
}

func effectiveRate(tok *Token, global *RateSpec) *RateSpec {
	if tok.Rate != nil {
		return tok.Rate
	}
	return global
}

func writeError(w http.ResponseWriter, status int, format string) {
	w.Header().Set("X-PortaToy-Version", version)
	switch format {
	case "html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	default:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	w.WriteHeader(status)
	if format == "html" {
		fmt.Fprintf(w, "<!doctype html><html><head><title>%d %s</title></head><body><h1>%d %s</h1></body></html>", status, http.StatusText(status), status, http.StatusText(status))
		return
	}
	fmt.Fprintf(w, "{\"error\":%q}", strings.ToLower(http.StatusText(status)))
}

func loadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cfg := &Config{Tokens: make(map[string]*Token), ErrorFormat: "json"}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		switch fields[0] {
		case "listen":
			if cfg.Listen != "" {
				return nil, fmt.Errorf("line %d: duplicate listen", lineNo)
			}
			if len(fields) != 2 {
				return nil, fmt.Errorf("line %d: listen expects 1 argument", lineNo)
			}
			if err := validateListen(fields[1]); err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			cfg.Listen = fields[1]
		case "upstream":
			if cfg.Upstream != nil {
				return nil, fmt.Errorf("line %d: duplicate upstream", lineNo)
			}
			if len(fields) != 2 {
				return nil, fmt.Errorf("line %d: upstream expects 1 argument", lineNo)
			}
			u, err := parseUpstream(fields[1])
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			cfg.Upstream = u
		case "rate":
			if cfg.GlobalRate != nil {
				return nil, fmt.Errorf("line %d: duplicate rate", lineNo)
			}
			if len(fields) != 2 {
				return nil, fmt.Errorf("line %d: rate expects 1 argument", lineNo)
			}
			spec, err := parseRate(fields[1])
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			cfg.GlobalRate = &spec
		case "token":
			if len(fields) < 2 || len(fields) > 3 {
				return nil, fmt.Errorf("line %d: token expects 1 or 2 arguments", lineNo)
			}
			tok, err := parseToken(fields)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			if _, exists := cfg.Tokens[tok.Value]; exists {
				return nil, fmt.Errorf("line %d: duplicate token", lineNo)
			}
			cfg.Tokens[tok.Value] = tok
		case "errors":
			if cfg.ErrorFormatSet {
				return nil, fmt.Errorf("line %d: duplicate errors", lineNo)
			}
			if len(fields) != 2 {
				return nil, fmt.Errorf("line %d: errors expects 1 argument", lineNo)
			}
			switch fields[1] {
			case "json", "html":
				cfg.ErrorFormat = fields[1]
				cfg.ErrorFormatSet = true
			default:
				return nil, fmt.Errorf("line %d: invalid errors format", lineNo)
			}
		default:
			return nil, fmt.Errorf("line %d: unknown directive %q", lineNo, fields[0])
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if cfg.Listen == "" {
		return nil, errors.New("missing listen directive")
	}
	if cfg.Upstream == nil {
		return nil, errors.New("missing upstream directive")
	}

	return cfg, nil
}

func validateListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address")
	}
	if net.ParseIP(host) == nil {
		return fmt.Errorf("invalid listen IP")
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 {
		return fmt.Errorf("invalid listen port")
	}
	return nil
}

func parseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("upstream must be http or https")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("upstream must include host")
	}
	return u, nil
}

func parseToken(fields []string) (*Token, error) {
	tok := &Token{Value: fields[1]}

	if len(fields) == 3 {
		if fields[2] == "none" {
			tok.Rate = &RateSpec{Unlimited: true}
		} else {
			spec, err := parseRate(fields[2])
			if err != nil {
				return nil, err
			}
			tok.Rate = &spec
		}
	}

	return tok, nil
}

func parseRate(raw string) (RateSpec, error) {
	parts := strings.Split(raw, "/")
	if len(parts) != 2 {
		return RateSpec{}, fmt.Errorf("invalid rate format")
	}

	limit, err := strconv.Atoi(parts[0])
	if err != nil || limit <= 0 {
		return RateSpec{}, fmt.Errorf("invalid rate limit")
	}

	var window time.Duration
	switch parts[1] {
	case "s":
		window = time.Second
	case "m":
		window = time.Minute
	case "h":
		window = time.Hour
	default:
		return RateSpec{}, fmt.Errorf("invalid rate unit")
	}

	return RateSpec{Limit: limit, Window: window}, nil
}
