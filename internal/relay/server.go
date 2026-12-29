package relay

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/HelgeSverre/agentline/internal/store"
)

var cleanupInterval = 10 * time.Minute

func Serve(ctx context.Context, listener net.Listener, handler http.Handler, data store.Store) error {
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	cleanupCtx, stopCleanup := context.WithCancel(ctx)
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		runCleanup(cleanupCtx, data)
	}()

	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()

	var err error
	select {
	case err = <-serveDone:
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = server.Shutdown(shutdownCtx)
		cancel()
		if serveErr := <-serveDone; err == nil && !errors.Is(serveErr, http.ErrServerClosed) {
			err = serveErr
		}
	}
	stopCleanup()
	<-cleanupDone
	closeErr := data.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if err != nil {
		return err
	}
	return closeErr
}

func runCleanup(ctx context.Context, data store.Store) {
	purge := func() {
		if ctx.Err() != nil {
			return
		}
		if _, err := data.DeleteExpired(ctx, time.Now()); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("relay cleanup failed: %v", err)
		}
	}
	purge()
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			purge()
		}
	}
}
