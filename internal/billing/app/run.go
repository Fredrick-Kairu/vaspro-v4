package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

// RunSummary says what one billing run did.
type RunSummary struct {
	// Ran: this call claimed the day (or took over a run that died);
	// otherwise another run has it and nothing was done.
	Ran bool
	// Finished: this run recorded its end; false when another took it over.
	Finished        bool
	RunID           uuid.UUID
	RunDate         time.Time
	ClientsBilled   int
	ClientsFailed   int
	InvoicesCreated int
}

// clientError is one client the run couldn't bill, in billing_runs.errors.
type clientError struct {
	TenantID uuid.UUID `json:"tenant_id"`
	Error    string    `json:"error"`
}

// RunBilling is the daily billing run at an instant (data model §6,
// OQ-45, OQ-47). One run per UTC date across replicas: the one that
// claims the date runs it, and one that died is taken over after an
// hour. Each due client is billed in its own transaction under a lock,
// and every write is unique by its key, so a run repeated, taken over
// or racing another day's bills nothing twice. A client that fails is
// recorded and the rest carry on; the next run bills what's left. A
// cancelled context stops the run with its row left running.
func (s *Service) RunBilling(ctx context.Context, at time.Time) (RunSummary, error) {
	runDate := time.Date(at.UTC().Year(), at.UTC().Month(), at.UTC().Day(), 0, 0, 0, 0, time.UTC)
	sum := RunSummary{RunDate: runDate}
	id, err := ids.New()
	if err != nil {
		return sum, err
	}
	run, err := store.New(s.pool).ClaimBillingRun(ctx, store.ClaimBillingRunParams{
		ID: id, RunDate: pgDate(runDate), StartedAt: at,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sum, nil
	}
	if err != nil {
		return sum, fmt.Errorf("app: claiming the billing run for %s: %w", runDate.Format(time.DateOnly), err)
	}
	sum.Ran, sum.RunID = true, run.ID

	var due []uuid.UUID
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		due, err = store.New(tx).ListDueClients(ctx, at)
		return err
	}); err != nil {
		return sum, fmt.Errorf("app: finding clients due: %w", err)
	}

	failures := []clientError{}
	for _, tenant := range due {
		created, err := s.billClientChecked(ctx, tenant, at)
		if ctx.Err() != nil {
			return sum, fmt.Errorf("app: billing run cut short: %w", ctx.Err())
		}
		if err != nil {
			sum.ClientsFailed++
			failures = append(failures, clientError{TenantID: tenant, Error: err.Error()})
			s.logger.WarnContext(ctx, "billing a client failed; the next run retries",
				"tenant_id", tenant, "run_id", run.ID, "error", err)
			continue
		}
		sum.ClientsBilled++
		sum.InvoicesCreated += created
	}

	// Each ended month's usage invoice, once due (task 9.5).
	usage, usageFailures, err := s.issueUsageInvoices(ctx, at)
	if ctx.Err() != nil {
		return sum, fmt.Errorf("app: billing run cut short: %w", ctx.Err())
	}
	if err != nil {
		return sum, err
	}
	sum.InvoicesCreated += usage
	sum.ClientsFailed += len(usageFailures)
	failures = append(failures, usageFailures...)

	finished, err := s.finishRun(ctx, run, sum, failures, at)
	sum.Finished = finished
	if err != nil {
		return sum, err
	}
	// The run's invoices go to the ledger now they've committed (task
	// 9.6), then auto-pay (9.7); what fails is logged and left to the
	// sweeper.
	if s.ledger != nil {
		_, _ = s.PostInvoices(ctx)
		// Then auto-pay what's posted (task 9.7).
		_, _ = s.AutoPayInvoices(ctx)
	}
	return sum, nil
}

func (s *Service) billClientChecked(ctx context.Context, tenant uuid.UUID, at time.Time) (int, error) {
	if s.beforeClient != nil {
		if err := s.beforeClient(ctx, tenant); err != nil {
			return 0, err
		}
	}
	return s.billClient(ctx, tenant, at)
}

// finishRun records the run's end and billing.run_completed together.
// A run that was taken over finds its row gone and writes nothing.
func (s *Service) finishRun(ctx context.Context, run store.BillingBillingRun, sum RunSummary, failures []clientError, at time.Time) (bool, error) {
	finishedAt := s.clock.Now().UTC()
	if finishedAt.Before(at) {
		finishedAt = at
	}
	errs, err := json.Marshal(failures)
	if err != nil {
		return false, err
	}
	finished := false
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		row, err := store.New(tx).FinishBillingRun(ctx, store.FinishBillingRunParams{
			Status: "completed", InvoicesCreated: int32(sum.InvoicesCreated), Errors: errs, //nolint:gosec // G115: a day's invoices fit
			FinishedAt: pgtype.Timestamptz{Time: finishedAt, Valid: true}, ID: run.ID, StartedAt: run.StartedAt,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			s.logger.InfoContext(ctx, "billing run taken over by another; not finishing it", "run_id", run.ID)
			return nil
		}
		if err != nil {
			return err
		}
		finished = true
		eventID, err := ids.New()
		if err != nil {
			return err
		}
		env, err := events.New(eventID, "billing.run_completed", 1, uuid.Nil, finishedAt, "", map[string]any{
			"run_id": row.ID, "run_date": sum.RunDate.Format(time.DateOnly), "invoices_created": sum.InvoicesCreated,
			"clients_billed": sum.ClientsBilled, "clients_failed": sum.ClientsFailed,
			"started_at": row.StartedAt.UTC().Format(time.RFC3339), "finished_at": finishedAt.UTC().Format(time.RFC3339),
		})
		if err != nil {
			return err
		}
		return outbox.Write(ctx, tx, "billing_run", row.ID, env)
	})
	if err != nil {
		return false, fmt.Errorf("app: finishing billing run %s: %w", run.ID, err)
	}
	return finished, nil
}
