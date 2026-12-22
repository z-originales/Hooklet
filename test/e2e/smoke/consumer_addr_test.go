package smoke

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"hooklet/internal/api"
	"hooklet/test/e2e/internal/harness"

	"github.com/coder/websocket"
)

// TestTLSProxy verifies HTTPS publishing and WSS delivery through a TLS reverse
// proxy, with consumers on the main port and on a dedicated address.
func TestTLSProxy(t *testing.T) {
	t.Run("main_port", func(t *testing.T) {
		h := harness.New(t, harness.WithRabbitPort(sharedRabbitPort))
		proxy := startTLSProxy(t, h.ServiceURL())
		assertTLSDelivery(t, h, proxy, proxy)
	})

	t.Run("dedicated_consumer_addr", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("free port: %v", err)
		}
		addr := l.Addr().String()
		l.Close()

		h := harness.New(t,
			harness.WithRabbitPort(sharedRabbitPort),
			harness.WithEnv("HOOKLET_CONSUMER_ADDR", addr),
		)
		mainProxy := startTLSProxy(t, h.ServiceURL())
		consumerProxy := startTLSProxy(t, "http://"+addr)
		assertTLSDelivery(t, h, mainProxy, consumerProxy)

		assertNotFound(t, mainProxy, api.RouteSubscribe+"?topics=tls-hook")
		assertNotFound(t, consumerProxy, api.RoutePublish+"hash")
		assertNotFound(t, consumerProxy, api.RouteAdminWebhooks)
		assertNotFound(t, consumerProxy, api.RouteStatus)
	})
}

func startTLSProxy(t *testing.T, target string) *httptest.Server {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatalf("parse proxy target: %v", err)
	}
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(u))
	t.Cleanup(proxy.Close)
	return proxy
}

func assertTLSDelivery(t *testing.T, h *harness.Harness, mainProxy, consumerProxy *httptest.Server) {
	t.Helper()

	whOut, err := h.CLI("webhook", "create", "tls-hook")
	if err != nil {
		t.Fatalf("create webhook: %v\noutput: %s", err, whOut)
	}
	hash := harness.ExtractWebhookHash(t, whOut)

	conOut, err := h.CLI("consumer", "create", "tls-consumer", "--subscriptions", "tls-hook")
	if err != nil {
		t.Fatalf("create consumer: %v\noutput: %s", err, conOut)
	}
	token := harness.ExtractConsumerToken(t, conOut)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	wssURL := "wss" + strings.TrimPrefix(consumerProxy.URL, "https") + api.RouteSubscribe + "?topics=tls-hook"
	conn, _, err := websocket.Dial(ctx, wssURL, &websocket.DialOptions{
		HTTPClient: consumerProxy.Client(),
		HTTPHeader: http.Header{api.HeaderAuthorization: {api.BearerPrefix + token}},
	})
	if err != nil {
		t.Fatalf("WSS dial: %v", err)
	}
	defer conn.CloseNow()

	readContaining := func(want string) {
		t.Helper()
		_, msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("WSS read: %v", err)
		}
		if !strings.Contains(string(msg), want) {
			t.Fatalf("expected message containing %q, got: %s", want, msg)
		}
	}
	readContaining("auth_ok")

	// The queue may not be bound yet right after auth
	status := 0
	for range 20 {
		resp, err := mainProxy.Client().Post(mainProxy.URL+api.RoutePublish+hash, "text/plain", strings.NewReader("over-tls"))
		if err != nil {
			t.Fatalf("HTTPS publish: %v", err)
		}
		resp.Body.Close()
		status = resp.StatusCode
		if status != http.StatusServiceUnavailable {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if status != http.StatusAccepted {
		t.Fatalf("HTTPS publish: expected 202, got %d", status)
	}
	readContaining("over-tls")
}

func assertNotFound(t *testing.T, proxy *httptest.Server, path string) {
	t.Helper()
	resp, err := proxy.Client().Get(proxy.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	harness.AssertStatus(t, resp, http.StatusNotFound)
}
