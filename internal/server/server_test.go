package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"hooklet/internal/api"
	"hooklet/internal/config"
)

func TestNewRouters(t *testing.T) {
	tests := []struct {
		name         string
		consumerAddr string
		path         string
		wantMain     bool
		wantConsumer bool
	}{
		{"shared port serves ws", "", api.RouteSubscribe, true, true},
		{"dedicated address takes ws", "127.0.0.1:0", api.RouteSubscribe, false, true},
		{"dedicated address takes ws topic", "127.0.0.1:0", api.RouteSubscribeN + "orders", false, true},
		{"webhooks stay on main port", "127.0.0.1:0", api.RoutePublish + "hash", true, false},
		{"status stays on main port", "127.0.0.1:0", api.RouteStatus, true, false},
		{"admin webhooks stay on main port", "127.0.0.1:0", api.RouteAdminWebhooks, true, false},
		{"admin consumers stay on main port", "127.0.0.1:0", api.RouteAdminConsumers, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux, consumerMux := New(config.Config{ConsumerAddr: tt.consumerAddr}, nil, nil).newRouters()
			serves := func(m *http.ServeMux) bool {
				_, pattern := m.Handler(httptest.NewRequest(http.MethodGet, tt.path, nil))
				return pattern != ""
			}
			if got := serves(mux); got != tt.wantMain {
				t.Errorf("main serves %s = %v, want %v", tt.path, got, tt.wantMain)
			}
			if got := serves(consumerMux); got != tt.wantConsumer {
				t.Errorf("consumer serves %s = %v, want %v", tt.path, got, tt.wantConsumer)
			}
		})
	}
}

func TestStart_InvalidConsumerAddr(t *testing.T) {
	// 192.0.2.1 is reserved for documentation, so no local interface has it
	for _, addr := range []string{"127.0.0.1", "192.0.2.1:8081"} {
		t.Run(addr, func(t *testing.T) {
			s := New(config.Config{
				Port:         "0",
				ConsumerAddr: addr,
				SocketPath:   filepath.Join(t.TempDir(), "hooklet.sock"),
			}, nil, nil)
			if err := s.Start(); err == nil {
				t.Fatal("expected Start to fail")
			}
		})
	}
}
