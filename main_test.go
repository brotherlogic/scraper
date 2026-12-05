package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/brotherlogic/scraper/proto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func isExpectedBody(body string) bool {
	return strings.Contains(body, "Disco With A Feeling") ||
		strings.Contains(body, "Cloudflare") ||
		strings.Contains(body, "Just a moment...") ||
		strings.Contains(body, "security verification")
}

func TestScrape(t *testing.T) {
	s := Server{}

	initialSuccess := testutil.ToFloat64(localScrapesTotal.WithLabelValues("success"))

	val, err := s.Scrape(context.Background(), &pb.ScrapeRequest{Url: "https://www.discogs.com/release/14330116-David-Haffner-Disco-With-A-Feeling"})
	if err != nil {
		t.Fatalf("Unable to scrape: %v", err)
	}

	if !isExpectedBody(val.GetBody()) {
		t.Errorf("Scrape failed - did not return correct body: %v", val.GetBody())
	}

	afterSuccess := testutil.ToFloat64(localScrapesTotal.WithLabelValues("success"))
	if afterSuccess <= initialSuccess {
		t.Errorf("Expected localScrapesTotal success count to increase: before %v, after %v", initialSuccess, afterSuccess)
	}
}

func TestMultiScrape(t *testing.T) {
	s := Server{}

	for i := 0; i < 10; i++ {
		val, err := s.Scrape(context.Background(), &pb.ScrapeRequest{Url: "https://www.discogs.com/release/14330116-David-Haffner-Disco-With-A-Feeling"})
		if err != nil {
			t.Fatalf("Unable to scrape: %v", err)
		}

		if !isExpectedBody(val.GetBody()) {
			t.Errorf("Scrape failed - did not return correct body: %v", val.GetBody())
		}
	}
}

func TestRemoteScrapeSuccessMetrics(t *testing.T) {
	os.Setenv("SCRAPE_DO_TOKEN", "test-token")
	defer os.Unsetenv("SCRAPE_DO_TOKEN")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("<html><body>Remote Content</body></html>"))
	}))
	defer ts.Close()

	s := Server{
		httpClient:  ts.Client(),
		scrapeDoURL: ts.URL,
	}

	initialSuccess := testutil.ToFloat64(remoteScrapesTotal.WithLabelValues("success"))

	res, err := s.fallbackScrapeDo(context.Background(), "http://example.com")
	if err != nil {
		t.Fatalf("fallbackScrapeDo failed: %v", err)
	}
	if !strings.Contains(res, "Remote Content") {
		t.Errorf("unexpected content: %v", res)
	}

	afterSuccess := testutil.ToFloat64(remoteScrapesTotal.WithLabelValues("success"))
	if afterSuccess != initialSuccess+1 {
		t.Errorf("expected remoteScrapesTotal success to increase by 1: before %v, after %v", initialSuccess, afterSuccess)
	}
}

func TestRemoteScrapeFailureMetricsStatus(t *testing.T) {
	os.Setenv("SCRAPE_DO_TOKEN", "test-token")
	defer os.Unsetenv("SCRAPE_DO_TOKEN")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	s := Server{
		httpClient:  ts.Client(),
		scrapeDoURL: ts.URL,
	}

	initialFailure := testutil.ToFloat64(remoteScrapesTotal.WithLabelValues("failure"))

	_, err := s.fallbackScrapeDo(context.Background(), "http://example.com")
	if err == nil {
		t.Fatalf("expected error from fallbackScrapeDo on 500 status")
	}

	afterFailure := testutil.ToFloat64(remoteScrapesTotal.WithLabelValues("failure"))
	if afterFailure != initialFailure+1 {
		t.Errorf("expected remoteScrapesTotal failure to increase by 1: before %v, after %v", initialFailure, afterFailure)
	}
}

func TestRemoteScrapeFailureMetricsNetwork(t *testing.T) {
	os.Setenv("SCRAPE_DO_TOKEN", "test-token")
	defer os.Unsetenv("SCRAPE_DO_TOKEN")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	tsURL := ts.URL
	ts.Close() // Close immediately to cause network failure

	s := Server{
		httpClient:  &http.Client{},
		scrapeDoURL: tsURL,
	}

	initialFailure := testutil.ToFloat64(remoteScrapesTotal.WithLabelValues("failure"))

	_, err := s.fallbackScrapeDo(context.Background(), "http://example.com")
	if err == nil {
		t.Fatalf("expected error from fallbackScrapeDo on network error")
	}

	afterFailure := testutil.ToFloat64(remoteScrapesTotal.WithLabelValues("failure"))
	if afterFailure != initialFailure+1 {
		t.Errorf("expected remoteScrapesTotal failure to increase by 1: before %v, after %v", initialFailure, afterFailure)
	}
}

func TestRemoteScrapeNoToken(t *testing.T) {
	os.Unsetenv("SCRAPE_DO_TOKEN")

	s := Server{}
	_, err := s.fallbackScrapeDo(context.Background(), "http://example.com")
	if err == nil {
		t.Fatalf("expected error when token is unset")
	}
}

func TestMetricsEndpoint(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()

	promhttp.Handler().ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if !strings.Contains(body, "scraper_local_scrapes_total") {
		t.Errorf("expected metrics output to contain scraper_local_scrapes_total, got: %s", body)
	}
	if !strings.Contains(body, "scraper_remote_scrapes_total") {
		t.Errorf("expected metrics output to contain scraper_remote_scrapes_total, got: %s", body)
	}
}

func TestScrapeBoundedCancelTimeout(t *testing.T) {
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	var cancelTimedOut atomic.Bool

	s := Server{
		cancelTimeout: 50 * time.Millisecond,
		newChrome: func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			return ctx, func() {
				<-unblock
			}, nil
		},
		runChrome: func(ctx context.Context, url string) (string, error) {
			return "<html><body>ok</body></html>", nil
		},
		onCancelHang: func(chromeCtx context.Context) {
			cancelTimedOut.Store(true)
		},
	}

	start := time.Now()
	resp, err := s.Scrape(context.Background(), &pb.ScrapeRequest{Url: "https://example.com"})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Scrape returned unexpected error: %v", err)
	}
	if resp.GetBody() != "<html><body>ok</body></html>" {
		t.Errorf("unexpected body: %q", resp.GetBody())
	}
	if elapsed >= 500*time.Millisecond {
		t.Errorf("Scrape took too long during hung cancel: %v", elapsed)
	}
	if !cancelTimedOut.Load() {
		t.Errorf("expected onCancelHang hook to fire on hung teardown")
	}
}

func TestScrapeClosesChromeBeforeFallback(t *testing.T) {
	t.Setenv("SCRAPE_DO_TOKEN", "test-token")

	var chromeClosed atomic.Bool
	var closedDuringFallback atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		closedDuringFallback.Store(chromeClosed.Load())
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("<html><body>Remote fallback</body></html>"))
	}))
	defer ts.Close()

	s := Server{
		httpClient:  ts.Client(),
		scrapeDoURL: ts.URL,
		newChrome: func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			return ctx, func() {
				chromeClosed.Store(true)
			}, nil
		},
		runChrome: func(ctx context.Context, url string) (string, error) {
			return "<html><title>Just a moment...</title></html>", nil
		},
	}

	resp, err := s.Scrape(context.Background(), &pb.ScrapeRequest{Url: "https://example.com"})
	if err != nil {
		t.Fatalf("Scrape failed: %v", err)
	}
	if resp.GetBody() != "<html><body>Remote fallback</body></html>" {
		t.Errorf("unexpected body: %q", resp.GetBody())
	}
	if !chromeClosed.Load() {
		t.Errorf("expected Chrome context to be closed")
	}
	if !closedDuringFallback.Load() {
		t.Errorf("expected Chrome to be closed before fallbackScrapeDo executed")
	}
}

func TestScrapePropagatesContext(t *testing.T) {
	type ctxKey struct{}
	const sentinel = "propagated-value"

	var sawValue atomic.Bool
	s := Server{
		newChrome: func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			if v, ok := ctx.Value(ctxKey{}).(string); ok && v == sentinel {
				sawValue.Store(true)
			}
			return ctx, func() {}, nil
		},
		runChrome: func(ctx context.Context, url string) (string, error) {
			return "<html><body>ok</body></html>", nil
		},
	}

	reqCtx := context.WithValue(context.Background(), ctxKey{}, sentinel)
	if _, err := s.Scrape(reqCtx, &pb.ScrapeRequest{Url: "https://example.com"}); err != nil {
		t.Fatalf("Scrape failed: %v", err)
	}
	if !sawValue.Load() {
		t.Errorf("expected incoming gRPC context to be propagated to newChrome")
	}

	t.Setenv("SCRAPE_DO_TOKEN", "test-token")
	serverUnblock := make(chan struct{})
	t.Cleanup(func() { close(serverUnblock) })

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-serverUnblock:
		}
	}))
	defer ts.Close()

	fallbackServer := Server{
		httpClient:  ts.Client(),
		scrapeDoURL: ts.URL,
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := fallbackServer.fallbackScrapeDo(cancelCtx, "http://example.com")
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled error, got: %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Errorf("fallbackScrapeDo took too long after context cancellation: %v", elapsed)
	}
}

func TestDefaultHTTPClientHasTimeout(t *testing.T) {
	if (&Server{}).getHTTPClient().Timeout <= 0 {
		t.Errorf("expected default HTTP client to have a positive timeout")
	}
}

