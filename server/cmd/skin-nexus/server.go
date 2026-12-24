package main

import (
	"context"
	"net/http"
	"time"
)

// newHTTPServer builds the public listener with connection deadlines.
// http.ListenAndServe's zero-value server has no timeouts: a slow client can
// hold a header/body read open indefinitely and exhaust fds/goroutines
// (2026-10-25 load-audit finding). Read/Write deadlines are generous because
// texture uploads run over shared campus NAT links; header/idle deadlines
// carry the slowloris protection.
func runMaintenance(ctx context.Context, interval time.Duration, pass func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			bg, cancel := context.WithTimeout(ctx, 2*time.Minute)
			pass(bg)
			cancel()
		}
	}
}

func drainHTTP(ctx context.Context, s *http.Server) error {
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
		return err
	}
	return nil
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	const budget = 300 * time.Second
	// A socket write deadline alone does not cancel SQL and upstream calls.
	bounded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), budget)
		defer cancel()
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	return &http.Server{
		Addr:              addr,
		Handler:           bounded,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       120 * time.Second,
		WriteTimeout:      budget,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}
