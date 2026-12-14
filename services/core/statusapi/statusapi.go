// Package statusapi — клиент внешнего status API: состояние комнаты пользователя
// и текущая ссылка на HLS-стрим. Нужен recorder (опрос и запись) и api (живой просмотр).
package statusapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	coreconfig "cbr/core/config"
	"cbr/core/netdial"

	"github.com/imroc/req/v3"
	utls "github.com/refraction-networking/utls"
)

// Room — состояние комнаты пользователя по данным status API.
type Room struct {
	Status string // room_status
	User   string // broadcaster_username
	HLSURL string // hls_source; пусто, если стрим не идёт
}

// Client опрашивает status API: GET <baseURL>/<user>/.
type Client struct {
	client  *http.Client
	baseURL string
}

// NewClient создаёт клиент status API.
func NewClient(client *http.Client, baseURL string) *Client {
	return &Client{client: client, baseURL: baseURL}
}

// Пределы одного запроса к status API: транспорт ограничивает только соединение
// и заголовки, без общего таймаута зависшее тело ответа остановило бы опрос.
var statusTimeout = 30 * time.Second // переменная — чтобы тесты могли её сократить

const (
	statusMaxBody  = 1 << 20 // ответ — небольшой JSON
	errorBodyLimit = 200     // сколько тела ошибки (часто HTML-страница) попадает в лог
)

// Fetch возвращает состояние комнаты и HTTP-статус ответа (0 — сетевая ошибка).
// Не-2xx и некорректный JSON считаются ошибкой.
func (c *Client) Fetch(ctx context.Context, user string) (Room, int, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	endpoint := c.baseURL + "/" + user + "/"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Room{}, 0, fmt.Errorf("build request %s: %w", endpoint, err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return Room{}, 0, fmt.Errorf("fetch %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	status := resp.StatusCode
	body, err := io.ReadAll(io.LimitReader(resp.Body, statusMaxBody))
	if status < 200 || status >= 300 {
		// Статус известен и без тела — по нему вызывающий решает, что делать.
		if len(body) > errorBodyLimit {
			body = append(body[:errorBodyLimit:errorBodyLimit], "…"...)
		}
		return Room{}, status, &StatusError{
			Code:       status,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			Message:    fmt.Sprintf("HTTP %d from %s: %s", status, endpoint, body),
		}
	}
	if err != nil {
		return Room{}, status, fmt.Errorf("read response from %s: %w", endpoint, err)
	}

	// Разбор через map, чтобы неожиданные типы полей не ломали опрос.
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return Room{}, status, fmt.Errorf("decode JSON from %s: %w", endpoint, err)
	}
	str := func(key string) string {
		s, _ := data[key].(string)
		return s
	}
	return Room{
		Status: str("room_status"),
		User:   str("broadcaster_username"),
		HLSURL: str("hls_source"),
	}, status, nil
}

// StatusError — ответ status API не 2xx.
type StatusError struct {
	Code       int
	RetryAfter time.Duration // из заголовка Retry-After; 0 — не задан
	Message    string
}

func (e *StatusError) Error() string { return e.Message }

// RetryAfter возвращает Retry-After из ошибки Fetch или 0.
func RetryAfter(err error) time.Duration {
	var se *StatusError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// parseRetryAfter разбирает Retry-After: число секунд или HTTP-дата. 0 — нет или некорректен.
func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if sec, err := strconv.Atoi(v); err == nil {
		return max(time.Duration(sec)*time.Second, 0)
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// chromeTransport добавляет к запросу заголовки браузера Chrome, которых в нём ещё нет.
type chromeTransport struct {
	http.RoundTripper
	headers http.Header
}

// CloseIdleConnections пробрасывается вложенному транспорту, если он это умеет.
func (t *chromeTransport) CloseIdleConnections() {
	if ci, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		ci.CloseIdleConnections()
	}
}

// RoundTrip дополняет копию запроса заголовками Chrome и отправляет её через вложенный транспорт.
func (t *chromeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())

	if r.Header == nil {
		r.Header = make(http.Header)
	}

	for key, values := range t.headers {
		if _, exists := r.Header[key]; !exists {
			r.Header[key] = append([]string(nil), values...)
		}
	}

	return t.RoundTripper.RoundTrip(r)
}

// Заголовки под версию Chrome из utls.HelloChrome_Auto: ImpersonateChrome в req
// пришпилен к Chrome 120, TLS-профиль переопределяется на более свежий, а
// User-Agent и sec-ch-ua синхронизируются с ним вручную.
const (
	chromeUA      = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"
	chromeSecChUa = `"Not A(Brand";v="8", "Chromium";v="133", "Google Chrome";v="133"`
)

// NewHTTPClient создаёт HTTP-клиент для status API или CDN (скачивание стримов в recorder)
// с подключением conn: напрямую, через прокси или через сетевой интерфейс (core/netdial).
// purpose — назначение клиента для лога ("status API", "CDN").
//
// Клиент полностью имперсонирует Chrome: TLS-отпечаток (utls), настройки HTTP/2 и
// порядок заголовков — из req, сами заголовки дописывает chromeTransport.
//
// Таймауты покрывают установку соединения и ожидание заголовков, но не чтение
// тела, поэтому долгие загрузки сегментов не прерываются.
// Проверка TLS-сертификатов отключена.
func NewHTTPClient(
	conn coreconfig.Connection,
	purpose string,
	log *slog.Logger,
) (*http.Client, error) {
	dialer, err := netdial.Dialer(conn)
	if err != nil {
		return nil, fmt.Errorf("%s connection: %w", purpose, err)
	}
	dialer.Timeout = 15 * time.Second
	dialer.KeepAlive = 30 * time.Second

	proxyFn, err := netdial.ProxyFunc(conn)
	if err != nil {
		return nil, fmt.Errorf("%s connection: %w", purpose, err)
	}

	rc := req.C().ImpersonateChrome().
		SetTLSFingerprint(utls.HelloChrome_Auto).
		DisableAutoDecode()
	rc.SetCommonHeader("user-agent", chromeUA)
	rc.SetCommonHeader("sec-ch-ua", chromeSecChUa)
	rc.SetCommonHeader("accept-language", "en-US,en;q=0.9")

	transport := rc.GetTransport()
	transport.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // осознанно: см. recorder/README.md
		NextProtos:         []string{"h2", "http/1.1"},
	}
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	transport.Proxy = proxyFn
	transport.DialContext = dialer.DialContext

	log.Warn("TLS verification is DISABLED", "for", purpose)

	switch kind, target := netdial.Describe(conn); kind {
	case coreconfig.ConnectionProxy:
		log.Info("using proxy", "for", purpose, "proxy", target)
	case coreconfig.ConnectionInterface:
		log.Info("using network interface", "for", purpose, "interface", target)
	default:
		log.Info("using direct connection", "for", purpose)
	}

	return &http.Client{
		Transport: &chromeTransport{
			RoundTripper: transport,
			headers:      rc.Headers.Clone(),
		},
	}, nil
}
