// Command vaspro-all runs every VASPRO service in one process — the
// default `make run` target, used locally and in CI (ROADMAP §2.1).
// Each `make new-service` run (tools/scaffold) adds one import and one
// registration block between the sentinel comments below; nothing else
// in this file should need to change as services are added.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sync/errgroup"
	// vaspro-all:imports-begin
	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/contacts"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/gateway"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/identity"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks"
	// vaspro-all:imports-end
)

// runner is anything cmd/vaspro-all can run and gracefully stop.
type runner interface {
	Run(ctx context.Context) error
}

func main() {
	logger := slog.Default()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var services []runner
	// vaspro-all:services-begin
	if svc, err := identity.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: identity: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := accounts.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: accounts: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := ledger.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: ledger: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := applications.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: applications: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := ussd.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: ussd: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := billing.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: billing: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := payments.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: payments: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := webhooks.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: webhooks: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := contacts.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: contacts: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := messaging.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: messaging: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	if svc, err := gateway.Bootstrap(ctx); err != nil {
		logger.Error("vaspro-all: gateway: bootstrap", "error", err)
		os.Exit(1)
	} else {
		services = append(services, svc)
	}
	// vaspro-all:services-end

	if len(services) == 0 {
		logger.InfoContext(ctx, "vaspro-all: no services registered yet; idling until shutdown")
	}

	g, gctx := errgroup.WithContext(ctx)
	for _, svc := range services { //nolint:gosec // services is a plain slice; ranging over it empty or nil is always safe, this isn't an index access
		g.Go(func() error { return svc.Run(gctx) })
	}
	g.Go(func() error {
		<-gctx.Done()
		return nil
	})

	if err := g.Wait(); err != nil {
		logger.Error("vaspro-all: exited with error", "error", err)
		os.Exit(1)
	}
}
