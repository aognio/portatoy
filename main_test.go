package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	return u
}

func TestParseRate(t *testing.T) {
	valid := []string{"1/s", "10/m", "100/h"}
	for _, v := range valid {
		if _, err := parseRate(v); err != nil {
			t.Fatalf("expected valid rate %q, got %v", v, err)
		}
	}

	invalid := []string{"0/s", "-1/m", "10/x", "10", "x/s"}
	for _, v := range invalid {
		if _, err := parseRate(v); err == nil {
			t.Fatalf("expected invalid rate %q", v)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "portatoy.conf")
	content := strings.Join([]string{
		"listen 127.0.0.1:8080",
		"upstream http://127.0.0.1:11434",
		"rate 5/m",
		"token abc 10/m",
		"token def",
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Listen != "127.0.0.1:8080" {
		t.Fatalf("unexpected listen: %q", cfg.Listen)
	}
	if cfg.Upstream.String() != "http://127.0.0.1:11434" {
		t.Fatalf("unexpected upstream: %q", cfg.Upstream.String())
	}
	if cfg.GlobalRate == nil || cfg.GlobalRate.Limit != 5 {
		t.Fatalf("unexpected global rate")
	}
	if cfg.Tokens["abc"] == nil || cfg.Tokens["def"] == nil {
		t.Fatalf("expected tokens to load")
	}
}

func TestHandlerAuthAndProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hello" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Upstream", "ok")
		io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	cfg := &Config{
		Upstream: mustURL(t, upstream.URL),
		Tokens: map[string]*Token{
			"tkn": {Value: "tkn"},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "http://example.com/hello", nil)
	req.Header.Set("Authorization", "Bearer tkn")
	rec := httptest.NewRecorder()

	newHandler(cfg, false).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Header().Get("X-Upstream") != "ok" {
		t.Fatalf("expected upstream header")
	}
	if rec.Header().Get("X-PortaToy-Version") != version {
		t.Fatalf("expected version header")
	}
	if strings.TrimSpace(rec.Body.String()) != "ok" {
		t.Fatalf("unexpected body: %q", rec.Body.String())
	}
}

func TestHandlerAuthMissing(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := &Config{
		Upstream: mustURL(t, upstream.URL),
		Tokens: map[string]*Token{
			"tkn": {Value: "tkn"},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "http://example.com/hello", nil)
	rec := httptest.NewRecorder()

	newHandler(cfg, false).ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if rec.Header().Get("X-PortaToy-Version") != version {
		t.Fatalf("expected version header")
	}
}

func TestRateLimiting(t *testing.T) {
	var hits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := &Config{
		Upstream: mustURL(t, upstream.URL),
		Tokens: map[string]*Token{
			"tkn": {Value: "tkn", Rate: &RateSpec{Limit: 1, Window: time.Second}},
		},
	}

	h := newHandler(cfg, false)

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/hello", nil)
		req.Header.Set("Authorization", "Bearer tkn")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if i == 0 && rec.Code != http.StatusOK {
			t.Fatalf("expected first request 200, got %d", rec.Code)
		}
		if i == 1 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected second request 429, got %d", rec.Code)
		}
	}

	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", hits)
	}
}

func TestWriteErrorFormats(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusUnauthorized, "json")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("unexpected content-type: %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "\"error\"") {
		t.Fatalf("expected json body, got %q", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	writeError(rec, http.StatusForbidden, "html")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("unexpected content-type: %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "<html>") {
		t.Fatalf("expected html body, got %q", rec.Body.String())
	}
}

func TestValidateListen(t *testing.T) {
	if err := validateListen("127.0.0.1:8080"); err != nil {
		t.Fatalf("expected valid listen, got %v", err)
	}
	invalid := []string{"localhost:8080", "127.0.0.1", "127.0.0.1:99999", "bad:1"}
	for _, v := range invalid {
		if err := validateListen(v); err == nil {
			t.Fatalf("expected invalid listen for %q", v)
		}
	}
}

func TestParseUpstream(t *testing.T) {
	if _, err := parseUpstream("http://127.0.0.1:1"); err != nil {
		t.Fatalf("expected valid upstream, got %v", err)
	}
	invalid := []string{"ftp://example.com", "http://", ":://"}
	for _, v := range invalid {
		if _, err := parseUpstream(v); err == nil {
			t.Fatalf("expected invalid upstream for %q", v)
		}
	}
}
