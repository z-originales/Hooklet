package server

import (
	"net/http"

	"hooklet/internal/api"
	"hooklet/internal/server/handlers"
)

// newRouters registers all routes and returns the main and consumer multiplexers.
// They are the same one unless a dedicated consumer address is configured, in
// which case WebSocket routes are only registered on the consumer one.
func (s *Server) newRouters() (mux, consumerMux *http.ServeMux) {
	mux = http.NewServeMux()
	consumerMux = mux
	if s.cfg.ConsumerAddr != "" {
		consumerMux = http.NewServeMux()
	}

	wsHandler := handlers.NewWSHandler(s.mq, s.db, s.cfg)
	adminHandler := handlers.NewAdminHandler(s.db, wsHandler.Disconnect)
	publicHandler := handlers.NewPublicHandler(s.startedAt, s.rabbitConnected)
	webhookHandler := handlers.NewWebhookHandler(s.mq, s.db, s.cfg.MaxBodyBytes)

	// Public Routes
	mux.HandleFunc(api.RouteStatus, publicHandler.Status)
	mux.HandleFunc(api.RoutePublish, webhookHandler.Publish)

	// Consumer Routes
	consumerMux.HandleFunc(api.RouteSubscribe, wsHandler.Subscribe)
	consumerMux.HandleFunc(api.RouteSubscribeN, wsHandler.Subscribe)

	// Admin Routes (protected by middleware)
	mux.HandleFunc(api.RouteAdminWebhooks, s.adminAuthMiddleware(adminHandler.Webhooks))
	mux.HandleFunc(api.RouteAdminWebhooksN, s.adminAuthMiddleware(adminHandler.WebhookByID))
	mux.HandleFunc(api.RouteAdminConsumers, s.adminAuthMiddleware(adminHandler.Consumers))
	mux.HandleFunc(api.RouteAdminConsumerN, s.adminAuthMiddleware(adminHandler.ConsumerByID))

	return mux, consumerMux
}
