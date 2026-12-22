package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"hooklet/internal/config"
	"hooklet/internal/queue"
	"hooklet/internal/server/auth"
	"hooklet/internal/store"

	"charm.land/log/v2"
)

// Server holds the service state and dependencies.
type Server struct {
	cfg       config.Config
	mq        *queue.Client
	db        *store.Store
	startedAt time.Time

	tcpServer      *http.Server
	consumerServer *http.Server // nil unless a consumer address is configured
	unixServer     *http.Server
}

// New creates a new Server instance.
func New(cfg config.Config, db *store.Store, mq *queue.Client) *Server {
	return &Server{
		cfg:       cfg,
		mq:        mq,
		db:        db,
		startedAt: time.Now(),
	}
}

// Start initializes the HTTP listeners and starts the server.
func (s *Server) Start() error {
	// Setup router
	mux, consumerMux := s.newRouters()

	if s.cfg.AdminToken == "" && s.cfg.AdminDebug {
		log.Warn("Admin auth is disabled in debug mode", "note", "set HOOKLET_ADMIN_TOKEN or disable HOOKLET_ADMIN_DEBUG")
	}

	// Create listener for public TCP traffic
	addr := ":" + s.cfg.Port
	tcpListener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Info("Listening on TCP", "addr", addr)

	// Create listener for consumers. Never fall back to the main port on error.
	var consumerListener net.Listener
	if s.cfg.ConsumerAddr != "" {
		consumerListener, err = net.Listen("tcp", s.cfg.ConsumerAddr)
		if err != nil {
			tcpListener.Close()
			return fmt.Errorf("failed to listen on HOOKLET_CONSUMER_ADDR: %w", err)
		}
		log.Info("Consumers served on dedicated address only", "addr", consumerListener.Addr())
	} else {
		log.Info("Consumers served on main port", "addr", addr)
	}

	// Create listener for Admin/Local Unix Socket
	// Clean up old socket file first
	if _, err := os.Stat(s.cfg.SocketPath); err == nil {
		if err := os.Remove(s.cfg.SocketPath); err != nil {
			log.Warn("Failed to remove old socket file", "path", s.cfg.SocketPath, "error", err)
		}
	}

	unixListener, err := net.Listen("unix", s.cfg.SocketPath)
	if err != nil {
		log.Warn("Unix socket listener failed (admin socket disabled)", "error", err)
	} else {
		// Restrict socket permissions to owner only (0600)
		if err := os.Chmod(s.cfg.SocketPath, 0600); err != nil {
			log.Warn("Failed to set socket permissions", "error", err)
		}
		log.Info("Listening on Unix Socket", "path", s.cfg.SocketPath)
	}

	// Create HTTP servers
	readTimeout := time.Duration(s.cfg.HTTPReadTimeoutSeconds) * time.Second
	writeTimeout := time.Duration(s.cfg.HTTPWriteTimeoutSeconds) * time.Second
	idleTimeout := time.Duration(s.cfg.HTTPIdleTimeoutSeconds) * time.Second
	readHeaderTimeout := time.Duration(s.cfg.HTTPReadHeaderTimeoutSeconds) * time.Second

	s.tcpServer = &http.Server{
		Handler:           middlewareSource("api", mux),
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	if consumerListener != nil {
		s.consumerServer = &http.Server{
			Handler:           middlewareSource("consumer", consumerMux),
			ReadTimeout:       readTimeout,
			WriteTimeout:      writeTimeout,
			IdleTimeout:       idleTimeout,
			ReadHeaderTimeout: readHeaderTimeout,
		}
	}

	// Unix socket server uses a special handler that injects admin bypass context
	trustedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := auth.WithAdminBypass(r.Context())
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
	s.unixServer = &http.Server{
		Handler:           middlewareSource("unix", trustedHandler),
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	// Start TCP server
	go func() {
		if err := s.tcpServer.Serve(tcpListener); err != http.ErrServerClosed {
			log.Error("TCP Server failed", "error", err)
		}
	}()

	// Start consumer server
	if consumerListener != nil {
		go func() {
			if err := s.consumerServer.Serve(consumerListener); err != http.ErrServerClosed {
				log.Error("Consumer Server failed", "error", err)
			}
		}()
	}

	// Start Unix socket server
	if unixListener != nil {
		go func() {
			if err := s.unixServer.Serve(unixListener); err != http.ErrServerClosed {
				log.Error("Unix Socket Server failed", "error", err)
			}
		}()
	}

	return nil
}

// Shutdown gracefully stops the HTTP servers.
func (s *Server) Shutdown(ctx context.Context) error {
	var errs []error

	log.Info("Shutting down TCP server...")
	if err := s.tcpServer.Shutdown(ctx); err != nil {
		log.Error("TCP server shutdown error", "error", err)
		errs = append(errs, err)
	}

	if s.consumerServer != nil {
		log.Info("Shutting down consumer server...")
		if err := s.consumerServer.Shutdown(ctx); err != nil {
			log.Error("Consumer server shutdown error", "error", err)
			errs = append(errs, err)
		}
	}

	if s.unixServer != nil {
		log.Info("Shutting down Unix socket server...")
		if err := s.unixServer.Shutdown(ctx); err != nil {
			log.Error("Unix server shutdown error", "error", err)
			errs = append(errs, err)
		}
		if err := os.Remove(s.cfg.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn("Failed to remove socket file", "path", s.cfg.SocketPath, "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// rabbitConnected reports MQ connectivity.
func (s *Server) rabbitConnected() bool {
	return s.mq.IsConnected()
}
