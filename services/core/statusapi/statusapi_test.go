package statusapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coreconfig "cbr/core/config"
	"cbr/core/netdial"
)

var discard = slog.New(slog.DiscardHandler)

func TestStatusClientFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/live/":
			fmt.Fprint(w, `{"room_status":"public","broadcaster_username":"live","hls_source":"https://cdn/x.m3u8"}`)
		case "/api/odd/":
			fmt.Fprint(w, `{"room_status":"offline","hls_source":null,"broadcaster_username":5}`)
		case "/api/bad/":
			fmt.Fprint(w, `{`)
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.Client(), srv.URL+"/api")
	ctx := context.Background()

	room, status, err := c.Fetch(ctx, "live")
	if err != nil || status != 200 || room != (Room{Status: "public", User: "live", HLSURL: "https://cdn/x.m3u8"}) {
		t.Errorf("live: %+v %d %v", room, status, err)
	}

	room, _, err = c.Fetch(ctx, "odd")
	if err != nil || room != (Room{Status: "offline"}) {
		t.Errorf("odd types must be tolerated: %+v %v", room, err)
	}

	if _, status, err = c.Fetch(ctx, "bad"); err == nil || status != 200 {
		t.Errorf("bad JSON: status=%d err=%v", status, err)
	}

	if _, status, err = c.Fetch(ctx, "missing"); err == nil || status != 404 {
		t.Errorf("missing: status=%d err=%v", status, err)
	}
}

func TestNewHTTPClientRejectsBadConnection(t *testing.T) {
	for name, conn := range map[string]coreconfig.Connection{
		"bad proxy":         {Connection: coreconfig.ConnectionProxy, Proxy: "http://[::1"},
		"missing interface": {Connection: coreconfig.ConnectionInterface, Interface: "nosuchif0"},
	} {
		if _, err := NewHTTPClient(conn, "test", discard); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := NewHTTPClient(coreconfig.Connection{}, "test", discard); err != nil {
		t.Errorf("direct: %v", err)
	}
}

func TestStatusClientTruncatesErrorBody(t *testing.T) {
	page := strings.Repeat("<html>", 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, page, http.StatusForbidden)
	}))
	defer srv.Close()

	_, status, err := NewClient(srv.Client(), srv.URL).Fetch(context.Background(), "x")
	if status != http.StatusForbidden || err == nil {
		t.Fatalf("status = %d, err = %v", status, err)
	}
	if len(err.Error()) > errorBodyLimit+200 {
		t.Errorf("error message is %d bytes, body must be truncated", len(err.Error()))
	}
}

func TestStatusClientTimesOutOnStalledBody(t *testing.T) {
	defer func(d time.Duration) { statusTimeout = d }(statusTimeout)
	statusTimeout = 100 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"room_status":`)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // тело так и не дописывается
	}))
	defer srv.Close()

	start := time.Now()
	_, _, err := NewClient(srv.Client(), srv.URL).Fetch(context.Background(), "x")
	if err == nil {
		t.Fatal("expected error for a stalled response")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Fetch took %v, timeout ignored", took)
	}
}

// TestChromeTransportHeaders: заголовки Chrome дописываются, уже заданные не трогаются,
// исходный запрос не мутируется.
func TestChromeTransportHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer srv.Close()

	rt := &chromeTransport{
		RoundTripper: http.DefaultTransport,
		headers:      http.Header{"User-Agent": {"chrome"}, "Accept": {"text/html"}},
	}
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "custom")
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if got.Get("User-Agent") != "custom" {
		t.Errorf("User-Agent = %q, must keep the existing one", got.Get("User-Agent"))
	}
	if got.Get("Accept") != "text/html" {
		t.Errorf("Accept = %q, chrome header not added", got.Get("Accept"))
	}
	if req.Header.Get("Accept") != "" {
		t.Error("RoundTrip must not mutate the original request")
	}
}

// TestNewHTTPClientChromeHeaders: клиент действительно шлёт заголовки Chrome.
func TestNewHTTPClientChromeHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer srv.Close()

	c, err := NewHTTPClient(coreconfig.Connection{}, "test", discard)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if got.Get("User-Agent") != chromeUA {
		t.Errorf("User-Agent = %q, want %q", got.Get("User-Agent"), chromeUA)
	}
	if got.Get("Sec-Ch-Ua") != chromeSecChUa {
		t.Errorf("Sec-Ch-Ua = %q, want %q", got.Get("Sec-Ch-Ua"), chromeSecChUa)
	}
	if got.Get("Accept-Language") != "en-US,en;q=0.9" {
		t.Errorf("Accept-Language = %q", got.Get("Accept-Language"))
	}
}

// TestNewHTTPClientHTTP2: по TLS клиент договаривается об HTTP/2 (отпечаток utls + ALPN).
func TestNewHTTPClientHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	c, err := NewHTTPClient(coreconfig.Connection{}, "test", discard)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Errorf("protocol = %s, want HTTP/2", resp.Proto)
	}
}

// TestNewHTTPClientProxy: прокси из секции подключения действует и на req-транспорте.
func TestNewHTTPClientProxy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	defer proxy.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	conn := coreconfig.Connection{Connection: coreconfig.ConnectionProxy, Proxy: proxy.URL}
	c, err := NewHTTPClient(conn, "test", discard)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if proxied.Load() != 1 {
		t.Errorf("proxied = %d, want 1", proxied.Load())
	}
}

// TestNewHTTPClientInterface: привязка к интерфейсу работает и на req-транспорте.
func TestNewHTTPClientInterface(t *testing.T) {
	loopback := netdial.LoopbackInterface()
	if loopback == "" || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") {
		t.Skip("no loopback interface or binding is not supported on this OS")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	conn := coreconfig.Connection{Connection: coreconfig.ConnectionInterface, Interface: loopback}
	c, err := NewHTTPClient(conn, "test", discard)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("request through %s: %v", loopback, err)
	}
	_ = resp.Body.Close()
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"":                              0,
		"120":                           2 * time.Minute,
		"-5":                            0,
		"soon":                          0,
		"Fri, 06 Nov 2026 12:01:30 GMT": 90 * time.Second,
		"Fri, 06 Nov 2026 11:00:00 GMT": 0,
	}
	for v, want := range cases {
		if got := parseRetryAfter(v, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestStatusClientReturnsRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "42")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	_, status, err := NewClient(srv.Client(), srv.URL).Fetch(context.Background(), "x")
	if status != http.StatusTooManyRequests || RetryAfter(err) != 42*time.Second {
		t.Errorf("status = %d, retryAfter = %v, err = %v", status, RetryAfter(err), err)
	}
}
