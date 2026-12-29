package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	sdk "imok/pkg/imok"
)

// convertStats turns the SDK stats snapshot into the CLI view.
func convertStats(s sdk.Stats) statsMsg {
	recent := make([]reqLog, len(s.Recent))
	for i, r := range s.Recent {
		recent[i] = reqLog{Time: r.Time, Host: r.Host, Method: r.Method, Path: r.Path, Status: r.Status, Bytes: r.Bytes, Ms: r.Ms, Cost: r.Cost}
	}
	return statsMsg{
		Total: s.Total, Active: s.Active, Up: s.Up, Down: s.Down,
		S2xx: s.S2xx, S3xx: s.S3xx, S4xx: s.S4xx, S5xx: s.S5xx,
		Recent: recent, ExpiresIn: s.ExpiresIn,
		Access: s.Access, Price: s.Price, Budget: s.Budget, Spent: s.Spent,
		Allowed: s.Allowed, MaxRequests: s.MaxRequests, MaxBytes: s.MaxBytes,
		OneWay: s.OneWay, Sandbox: s.Sandbox,
	}
}

// runClient keeps a CLI tunnel alive: one attempt, then reconnect with
// backoff, except when the server closes the session for good.
func runClient(cfg clientConfig, logger *log.Logger, rep *reporter, input <-chan string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	backoff := time.Second
	for {
		started := time.Now()
		err := clientAttempt(ctx, cfg, logger, rep, input)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, sdk.ErrSessionLimit) {
			rep.Stop()
			logger.Printf("%v. Start a new tunnel to get a new session.", err)
			return nil
		}
		if errors.Is(err, sdk.ErrRefused) {
			rep.Stop()
			logger.Printf("%v", err)
			return nil
		}
		if time.Since(started) > 10*time.Second {
			backoff = time.Second
		}
		if err != nil {
			logger.Printf("disconnected: %v (reconnecting in %s)", err, backoff)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 15*time.Second {
			backoff *= 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
	}
}

// clientAttempt runs one tunnel session through the SDK until it ends.
func clientAttempt(ctx context.Context, cfg clientConfig, logger *log.Logger, rep *reporter, input <-chan string) error {
	ap := newApprover(rep, input)
	actx, acancel := context.WithCancel(ctx)
	defer acancel()
	go ap.run(actx)

	t, err := sdk.Listen(actx, sdk.Config{
		LocalAddr:   fmt.Sprintf("%s:%d", cfg.localHost, cfg.localPort),
		ServerURL:   cfg.serverURL,
		Token:       cfg.token,
		Name:        cfg.name,
		Domain:      cfg.domain,
		Access:      cfg.access,
		OneWay:      cfg.oneWay,
		Price:       cfg.price,
		Budget:      cfg.budget,
		MaxRequests: cfg.maxRequests,
		MaxBytes:    cfg.maxBytes,
		StripeKey:   cfg.stripeKey,
		Currency:    cfg.currency,
		UnitCents:   cfg.unitCents,
		OnAskAlways: ap.ask,
		OnAskDone:   ap.done,
		OnStats:     func(s sdk.Stats) { rep.Stats(convertStats(s)) },
		Logger:      logger,
	})
	if err != nil {
		return err
	}
	localURL := fmt.Sprintf("http://%s:%d", cfg.localHost, cfg.localPort)
	rep.Ready(t.URL, localURL, t.Sandbox, t.OneWay)
	<-t.Done()
	err = t.Err()
	if err == nil && ctx.Err() == nil {
		err = errors.New("tunnel closed")
	}
	return err
}
