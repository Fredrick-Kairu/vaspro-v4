package app

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// CheckLine is one line of a ticket's document checklist.
type CheckLine struct {
	DocumentType string
	Verified     *bool // nil until checked
	Note         *string
	CheckedBy    *uuid.UUID
	CheckedAt    *time.Time
}

// Batch is staff's filing of networks with an operator.
type Batch struct {
	ID               uuid.UUID
	Network          string
	Kind             string
	CreatedBy        uuid.UUID
	CreatedAt        time.Time
	ResultsAppliedAt *time.Time
	Items            int
}

// BatchPage is one page of batches.
type BatchPage struct {
	Batches    []Batch
	NextCursor string
}

// batchFound, for tests only, runs after CreateBatch finds its networks
// and before it takes them.
var batchFound atomic.Pointer[func()]

// SetBatchHook sets batchFound (nil clears it): tests use it to let
// another batch take the networks first.
func SetBatchHook(f func()) {
	if f == nil {
		batchFound.Store(nil)
		return
	}
	batchFound.Store(&f)
}

// filingHeader is a batch's filing CSV's header (the operator's own format
// is to be confirmed: OQ-56).
var filingHeader = []string{"reference", "network", "kind", "name_or_code", "purpose", "account_id", "operator_reference"}

// SetCheck records one checklist line: a document the pack requires for
// the kind, verified, or not and why (task 10.7b, OQ-56).
func (s *Service) SetCheck(ctx context.Context, st Staff, app uuid.UUID, docType string, verified bool, note string) (Ticket, error) {
	note = strings.TrimSpace(note)
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		if !slices.Contains(m.docs, docType) {
			return refuse(problem.VAL4000, "a %s application's checklist doesn't have %q", m.app.Kind, docType)
		}
		if (!verified && note == "") || utf8.RuneCountInString(note) > maxReason {
			return refuse(problem.VAL4000, "a note is 1 to %d characters, and says why a document isn't verified", maxReason)
		}
		tk, err := m.q.GetTicketByApplication(ctx, app)
		if err != nil {
			return fmt.Errorf("app: reading the ticket: %w", err)
		}
		var n pgtype.Text
		if note != "" {
			n = pgtype.Text{String: note, Valid: true}
		}
		if _, err := m.q.SetCheck(ctx, store.SetCheckParams{ID: newID(), TenantID: m.app.TenantID, TicketID: tk.ID, DocumentType: docType,
			Verified: verified, Note: n, CheckedBy: st.User, CheckedAt: m.now}); err != nil {
			return fmt.Errorf("app: recording the check: %w", err)
		}
		return nil
	})
}

// CreateBatch takes every live network of a kind on one operator that's
// in applying and in no batch yet (up to domain.MaxBatch, longest waiting
// first) into a new batch to file with the operator. None to file is
// VAL-4035. Two at once share the networks out, each in one batch.
func (s *Service) CreateBatch(ctx context.Context, st Staff, network, kind string) (Batch, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return Batch{}, err
	}
	if !validKind(domain.Kind(kind)) {
		return Batch{}, refuse(problem.VAL4000, "unknown kind %q", kind)
	}
	var found []store.ListBatchCandidatesRow
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		found, err = store.New(tx).ListBatchCandidates(ctx, store.ListBatchCandidatesParams{Network: network,
			Kind: store.ApplicationsKind(kind), Max: domain.MaxBatch})
		return err
	})
	if err != nil {
		return Batch{}, fmt.Errorf("app: finding networks to file: %w", err)
	}
	if len(found) == 0 {
		return Batch{}, refuse(problem.VAL4035, "no live %s on %s is applying and unbatched", kind, network)
	}
	if h := batchFound.Load(); h != nil {
		(*h)()
	}
	now := s.Clock.Now().UTC()
	b := Batch{ID: newID(), Network: network, Kind: kind, CreatedBy: st.User, CreatedAt: now}
	err = s.Pool.WithTenantTx(ctx, found[0].TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.CreateBatch(ctx, store.CreateBatchParams{ID: b.ID, Network: network, Kind: store.ApplicationsKind(kind),
			CreatedBy: st.User, CreatedAt: now}); err != nil {
			return fmt.Errorf("app: creating the batch: %w", err)
		}
		for _, f := range found {
			if err := vasdb.SwitchTenant(ctx, tx, f.TenantID); err != nil {
				return err
			}
			if _, err := q.AddBatchItem(ctx, store.AddBatchItemParams{BatchID: b.ID, TenantID: f.TenantID, ItemID: f.ID}); errors.Is(err, pgx.ErrNoRows) {
				continue // another batch took it
			} else if err != nil {
				return fmt.Errorf("app: filing a network: %w", err)
			}
			b.Items++
		}
		if b.Items == 0 {
			return refuse(problem.VAL4035, "another batch took every %s on %s", kind, network)
		}
		return nil
	})
	if err != nil {
		return Batch{}, err
	}
	return b, nil
}

// Batches is staff's batches, newest first.
func (s *Service) Batches(ctx context.Context, st Staff, cur string, limit int) (BatchPage, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return BatchPage{}, err
	}
	if limit == 0 {
		limit = defaultPageSize
	}
	if limit < 1 || limit > maxPageSize {
		return BatchPage{}, refuse(problem.VAL4000, "limit is 1 to %d", maxPageSize)
	}
	p := store.ListBatchesParams{Max: int32(limit + 1)} //nolint:gosec // limit is 1 to 100
	if cur != "" {
		at, id, err := parseCursor(cur)
		if err != nil {
			return BatchPage{}, refuse(problem.VAL4000, "the cursor isn't one this list gave")
		}
		p.BeforeAt = pgtype.Timestamptz{Time: at, Valid: true}
		p.BeforeID = pgtype.UUID{Bytes: id, Valid: true}
	}
	var page BatchPage
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListBatches(ctx, p)
		if err != nil {
			return fmt.Errorf("app: reading batches: %w", err)
		}
		if len(rows) > limit {
			rows = rows[:limit]
			last := rows[limit-1]
			page.NextCursor = cursor(last.CreatedAt, last.ID)
		}
		for _, r := range rows {
			page.Batches = append(page.Batches, Batch{ID: r.ID, Network: r.Network, Kind: string(r.Kind), CreatedBy: r.CreatedBy,
				CreatedAt: r.CreatedAt, ResultsAppliedAt: when(r.ResultsAppliedAt), Items: int(r.Items)})
		}
		return nil
	})
	return page, err
}

// BatchFiling is a batch as a CSV for the operator: a row per network.
// Cells a spreadsheet would run as formulas are written as text.
func (s *Service) BatchFiling(ctx context.Context, st Staff, id uuid.UUID) ([]byte, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return nil, err
	}
	rows, err := s.batchRows(ctx, id)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(filingHeader)
	for _, r := range rows {
		_ = w.Write([]string{domain.Reference(r.TicketNumber), r.Network, string(r.Kind), domain.CSVCell(r.Label.String),
			domain.CSVCell(r.Purpose), r.TenantID.String(), domain.CSVCell(r.MnoReference.String)})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("app: writing the filing: %w", err)
	}
	return buf.Bytes(), nil
}

// batchRows is a batch's networks, read across clients; an unknown batch
// is ErrNotFound.
func (s *Service) batchRows(ctx context.Context, id uuid.UUID) ([]store.ListBatchRowsRow, error) {
	var rows []store.ListBatchRowsRow
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.GetBatch(ctx, id); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("app: reading the batch: %w", err)
		}
		var err error
		rows, err = q.ListBatchRows(ctx, id)
		return err
	})
	return rows, err
}

// ApplyBatchResults applies the operator's results for a batch, all or
// nothing, as a bulk update (OQ-56): each row's operator reference
// recorded, then its network approved or rejected. A row for a network
// not in the batch is VAL-4000; a rejection needs a fresh step-up. The
// batch records when results were last applied.
func (s *Service) ApplyBatchResults(ctx context.Context, st Staff, id uuid.UUID, file []byte) ([]BulkResult, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return nil, err
	}
	results, err := domain.ParseBatchResults(bytes.NewReader(file))
	if err != nil {
		return nil, refuse(problem.VAL4000, "%s", strings.TrimPrefix(err.Error(), "domain: "))
	}
	rows, err := s.batchRows(ctx, id)
	if err != nil {
		return nil, err
	}
	type key struct {
		n   int64
		net string
	}
	inBatch := map[key]uuid.UUID{}
	for _, r := range rows {
		inBatch[key{r.TicketNumber, r.Network}] = r.ApplicationID
	}
	var ops []bulkOp
	var outside []string
	rejects := false
	for _, r := range results {
		app, ok := inBatch[key{r.Number, r.Network}]
		if !ok {
			outside = append(outside, domain.Reference(r.Number)+" "+r.Network)
			continue
		}
		item := BulkItem{Application: app, Network: r.Network}
		if r.MNOReference != "" {
			ops = append(ops, bulkOp{item: BulkItem{Application: app, Network: r.Network, MNOReference: r.MNOReference}, action: "set_mno_reference"})
		}
		if r.Approved {
			ops = append(ops, bulkOp{item: item, action: "approve"})
		} else {
			rejects = true
			ops = append(ops, bulkOp{item: item, action: "reject", reason: r.Reason})
		}
	}
	if len(outside) > 0 {
		return nil, refuse(problem.VAL4000, "not in this batch: %s", strings.Join(outside, "; "))
	}
	if rejects {
		if err := s.requireStepUp(ctx, st); err != nil {
			return nil, err
		}
	}
	at := s.Clock.Now().UTC()
	return s.applyOps(ctx, st, ops, func(ctx context.Context, q *store.Queries) error {
		return q.MarkBatchResults(ctx, store.MarkBatchResultsParams{At: at, ID: id})
	})
}
