package server

import (
	"log/slog"
	"testing"

	"github.com/calnode/calnode/internal/config"
	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/mailer"
)

// The webhook redirect rule follows MULTI_TENANT through the worker the server actually
// builds: https-only redirects multi-tenant, upstream's behaviour single-tenant.
func TestNewWorkerRedirectRuleFollowsMultiTenant(t *testing.T) {
	database := dbtest.Open(t)
	logger := slog.New(slog.DiscardHandler)
	h := handler.New(database, logger)
	for _, multi := range []bool{false, true} {
		cfg := &config.Config{MultiTenant: multi, BaseURL: "http://localhost:3000"}
		w := newWorker(cfg, database, nil, logger, &mailer.Noop{}, h)
		if got := w.HTTPSOnlyRedirects(); got != multi {
			t.Errorf("MultiTenant=%v: HTTPSOnlyRedirects() = %v, want %v", multi, got, multi)
		}
	}
}

// The refund sweep follows REFUND_SWEEP_ENABLED through the worker the server builds:
// report-only unless the operator switches it on.
func TestNewWorkerRefundSweepFollowsConfig(t *testing.T) {
	database := dbtest.Open(t)
	logger := slog.New(slog.DiscardHandler)
	h := handler.New(database, logger)
	for _, on := range []bool{false, true} {
		cfg := &config.Config{RefundSweepEnabled: on, BaseURL: "http://localhost:3000"}
		w := newWorker(cfg, database, nil, logger, &mailer.Noop{}, h)
		if got := w.RefundSweep(); got != on {
			t.Errorf("RefundSweepEnabled=%v: RefundSweep() = %v, want %v", on, got, on)
		}
	}
}
