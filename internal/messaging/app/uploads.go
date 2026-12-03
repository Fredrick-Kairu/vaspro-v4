package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/uploads"
)

// MaxUploadRows is the most recipients one file may name (as contacts'
// imports, data model §10).
const MaxUploadRows = 1_000_000

// Upload is a campaign recipient file as the API shows it.
type Upload struct {
	ID          uuid.UUID
	Status      string
	FileName    string
	ContentType string
	SizeBytes   int64
	RowsValid   *int
	RowsInvalid *int
	ReasonCode  string
	ExpiresAt   time.Time // the upload form's end
	DeleteAfter time.Time // zero while a campaign holds it
	Deleted     bool
	CreatedAt   time.Time
}

func toUpload(r store.MessagingUpload) Upload {
	u := Upload{
		ID: r.ID, Status: r.Status, FileName: r.FileName, ContentType: r.ContentType, SizeBytes: r.SizeBytes.Int64,
		ReasonCode: r.ReasonCode.String, ExpiresAt: r.UploadExpiresAt, DeleteAfter: r.DeleteAfter.Time,
		Deleted: r.DeletedAt.Valid, CreatedAt: r.CreatedAt,
	}
	if r.RowsValid.Valid {
		v, i := int(r.RowsValid.Int32), int(r.RowsInvalid.Int32)
		u.RowsValid, u.RowsInvalid = &v, &i
	}
	return u
}

// UploadTicket is a new upload and the signed form its file goes to.
type UploadTicket struct {
	Upload   Upload
	URL      string
	Fields   map[string]string
	MaxBytes int64
}

func (s *Service) uploadRetention() time.Duration {
	if s.Uploads == nil {
		return 48 * time.Hour
	}
	return s.Uploads.DeleteAfter(uploads.Transient, time.Time{}).Sub(time.Time{})
}

// CreateUpload issues a signed form for one recipient file (CSV or XLSX)
// to the quarantine (data model §8). Nothing is read until the client
// confirms it.
func (s *Service) CreateUpload(ctx context.Context, c Caller, tenant uuid.UUID, fileName, contentType string) (UploadTicket, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return UploadTicket{}, err
	}
	if s.Uploads == nil {
		return UploadTicket{}, fmt.Errorf("%w: recipient uploads aren't available here", ErrValidation)
	}
	fileName = strings.TrimSpace(fileName)
	if fileName == "" || utf8.RuneCountInString(fileName) > 255 || !utf8.ValidString(fileName) {
		return UploadTicket{}, fmt.Errorf("%w: a file_name of 1 to 255 characters", ErrValidation)
	}
	if ct := uploads.ContentType(contentType); ct != uploads.CSV && ct != uploads.XLSX {
		return UploadTicket{}, fmt.Errorf("%w: content_type is text/csv or the XLSX type", ErrValidation)
	}
	id, err := ids.New()
	if err != nil {
		return UploadTicket{}, err
	}
	issued, err := s.Uploads.IssueUpload(ctx, tenant, id)
	if err != nil {
		return UploadTicket{}, fmt.Errorf("app: issuing the upload form: %w", err)
	}
	p := store.CreateUploadParams{
		ID: id, TenantID: tenant, FileName: fileName, ContentType: contentType,
		ObjectKey: uploads.FileKey(uploads.Transient, tenant, id), UploadExpiresAt: issued.ExpiresAt,
		DeleteAfter: timestamp(issued.DeleteAfter),
	}
	if c.IsClient() {
		p.ApiClientID = uuidOf(c.Client)
	} else {
		p.CreatedBy = uuidOf(c.User)
	}
	var row store.MessagingUpload
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		row, err = store.New(tx).CreateUpload(ctx, p)
		return err
	})
	if err != nil {
		return UploadTicket{}, fmt.Errorf("app: recording the upload: %w", err)
	}
	return UploadTicket{Upload: toUpload(row), URL: issued.Form.URL, Fields: issued.Form.Fields, MaxBytes: issued.MaxBytes}, nil
}

// ConfirmUpload says the file is uploaded: it's then scanned and counted.
// Only while the form works (VAL-4028 otherwise).
func (s *Service) ConfirmUpload(ctx context.Context, c Caller, tenant, id uuid.UUID) (Upload, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Upload{}, err
	}
	now := s.Clock.Now()
	var row store.MessagingUpload
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		u, err := q.GetUploadForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if u.Status != "awaiting_upload" || !now.Before(u.UploadExpiresAt) {
			return fmt.Errorf("%w: the upload is %s", ErrConflict, u.Status)
		}
		if err := q.ConfirmUpload(ctx, id); err != nil {
			return err
		}
		row, err = q.GetUpload(ctx, id)
		return err
	})
	if err != nil {
		return Upload{}, fmt.Errorf("app: confirming the upload: %w", err)
	}
	return toUpload(row), nil
}

// GetUpload reads one upload.
func (s *Service) GetUpload(ctx context.Context, c Caller, tenant, id uuid.UUID) (Upload, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return Upload{}, err
	}
	var row store.MessagingUpload
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		row, err = store.New(tx).GetUpload(ctx, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Upload{}, ErrNotFound
	}
	if err != nil {
		return Upload{}, fmt.Errorf("app: reading the upload: %w", err)
	}
	return toUpload(row), nil
}

// uploadFailures maps platform/uploads' refusals to an upload's code.
var uploadFailures = []struct {
	err  error
	code problem.Code
}{
	{uploads.ErrWrongType, problem.VAL4007},
	{uploads.ErrTooLarge, problem.VAL4008},
	{uploads.ErrEmpty, problem.VAL4008},
	{uploads.ErrInfected, problem.VAL4009},
	{uploads.ErrChanged, problem.VAL4022},
	{uploads.ErrNotUploaded, problem.VAL4022},
	{uploads.ErrUnreadable, problem.VAL4022},
	{domain.ErrNoNumberColumn, problem.VAL4022},
	{errTooManyRows, problem.VAL4022},
}

var errTooManyRows = fmt.Errorf("a recipient file has at most %d rows", MaxUploadRows)

// ProcessUploads scans, stores and counts confirmed uploads (data model
// §8's scanning step), as messaging_system: ready with its valid and
// invalid rows counted, or failed with its code. One whose scanner can't
// answer waits for the next pass. It returns how many it finished.
func (s *Service) ProcessUploads(ctx context.Context, batch int) (int, error) {
	if s.Uploads == nil {
		return 0, nil
	}
	var todo []store.ListUploadsToScanRow
	if err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		todo, err = store.New(tx).ListUploadsToScan(ctx, int32(batch)) //nolint:gosec // a configured batch
		return err
	}); err != nil {
		return 0, fmt.Errorf("app: listing uploads to scan: %w", err)
	}
	done := 0
	for _, u := range todo {
		ok, err := s.processUpload(ctx, u.ID, u.TenantID)
		if err != nil {
			s.Logger.ErrorContext(ctx, "messaging: processing an upload", "upload_id", u.ID, "tenant_id", u.TenantID, "error", err)
		}
		if ok {
			done++
		}
	}
	return done, nil
}

func (s *Service) processUpload(ctx context.Context, id, tenant uuid.UUID) (bool, error) {
	var row store.MessagingUpload
	if err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		row, err = store.New(tx).GetUpload(ctx, id)
		return err
	}); err != nil {
		return false, err
	}
	file, err := s.Uploads.Finalize(ctx, uploads.Transient, tenant, id, uploads.ContentType(row.ContentType))
	switch {
	case errors.Is(err, uploads.ErrScanUnavailable):
		s.Logger.WarnContext(ctx, "messaging: an upload waits for the virus scanner", "upload_id", id, "error", err)
		return false, nil
	case errors.Is(err, uploads.ErrAlreadyFinalized):
		// Stored by a pass that stopped before recording it.
	case err != nil:
		return s.failUpload(ctx, id, err)
	}
	valid, invalid, err := s.countRows(ctx, row)
	if err != nil {
		return s.failUpload(ctx, id, err)
	}
	now := s.Clock.Now()
	p := store.MarkUploadReadyParams{
		ID: id, RowsValid: pgtype.Int4{Int32: int32(valid), Valid: true}, RowsInvalid: pgtype.Int4{Int32: int32(invalid), Valid: true}, At: now, //nolint:gosec // at most MaxUploadRows
		DeleteAfter: now.Add(s.uploadRetention()),
	}
	if file.Size > 0 {
		p.SizeBytes, p.Sha256 = pgtype.Int8{Int64: file.Size, Valid: true}, file.SHA256
	}
	return true, s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		return store.New(tx).MarkUploadReady(ctx, p)
	})
}

func (s *Service) failUpload(ctx context.Context, id uuid.UUID, cause error) (bool, error) {
	code := problem.Code("")
	for _, f := range uploadFailures {
		if errors.Is(cause, f.err) {
			code = f.code
			break
		}
	}
	if code == "" {
		return false, cause
	}
	now := s.Clock.Now()
	return true, s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		return store.New(tx).FailUpload(ctx, store.FailUploadParams{
			ID: id, ReasonCode: text(string(code)), At: now, DeleteAfter: now.Add(s.uploadRetention()),
		})
	})
}

// countRows reads the stored file's recipients: a row with a number v4
// can send to is valid, any other non-blank row invalid.
func (s *Service) countRows(ctx context.Context, u store.MessagingUpload) (valid, invalid int, err error) {
	rows, closer, err := s.openRecipients(ctx, u.ObjectKey, u.ContentType, 0)
	if err != nil {
		return 0, 0, err
	}
	defer closer()
	for {
		number, err := rows.next()
		if errors.Is(err, io.EOF) {
			return valid, invalid, nil
		}
		if err != nil {
			return 0, 0, err
		}
		if valid+invalid == MaxUploadRows {
			return 0, 0, errTooManyRows
		}
		if _, err := domain.ParseRecipient(number); err == nil {
			valid++
		} else {
			invalid++
		}
	}
}

// recipientRows reads a recipient file's numbers, one row at a time.
type recipientRows struct {
	rows   uploads.Rows
	column int
	read   int // data rows read, blank ones included: the cursor
}

// next is the next non-blank row's number cell ("" when the row has
// none), or io.EOF.
func (r *recipientRows) next() (string, error) {
	for {
		rec, err := r.rows.Next()
		if err != nil {
			return "", err
		}
		r.read++
		if blank(rec) {
			continue
		}
		if r.column < len(rec) {
			return strings.TrimSpace(rec[r.column]), nil
		}
		return "", nil
	}
}

func blank(rec []string) bool {
	for _, c := range rec {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

// openRecipients opens a stored recipient file at its header, then skips
// skip data rows (a resumed campaign's cursor).
func (s *Service) openRecipients(ctx context.Context, key, contentType string, skip int) (*recipientRows, func(), error) {
	body, err := s.Uploads.Open(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	closer := func() { _ = body.Close() }
	rows, err := uploads.OpenRows(uploads.ContentType(contentType), body)
	if err != nil {
		closer()
		return nil, nil, err
	}
	header, err := rows.Next()
	if errors.Is(err, io.EOF) {
		closer()
		return nil, nil, domain.ErrNoNumberColumn
	}
	if err != nil {
		closer()
		return nil, nil, err
	}
	column, err := domain.NumberColumn(header)
	if err != nil {
		closer()
		return nil, nil, err
	}
	r := &recipientRows{rows: rows, column: column}
	for r.read < skip {
		if _, err := rows.Next(); err != nil {
			closer()
			return nil, nil, fmt.Errorf("app: resuming a recipient file at row %d: %w", skip, err)
		}
		r.read++
	}
	return r, closer, nil
}

// SweepUploads expires uploads never sent through their form, then
// deletes the files of uploads past delete_after (data model §8): 2 days
// after a campaign expanded them, or after they were refused or left
// unused.
func (s *Service) SweepUploads(ctx context.Context, batch int) (uploads.SweepResult, error) {
	if s.Uploads == nil {
		return uploads.SweepResult{}, nil
	}
	if err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).ExpireUploads(ctx, s.Clock.Now())
		return err
	}); err != nil {
		return uploads.SweepResult{}, fmt.Errorf("app: expiring uploads: %w", err)
	}
	return s.Uploads.Sweep(ctx, uploadTarget{s}, batch)
}

type uploadTarget struct{ s *Service }

func (t uploadTarget) Due(ctx context.Context, now time.Time, limit int) ([]uploads.Due, error) {
	var out []uploads.Due
	err := t.s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).DueUploadFiles(ctx, store.DueUploadFilesParams{Now: now, BatchSize: int32(limit)}) //nolint:gosec // a configured batch
		for _, r := range rows {
			out = append(out, uploads.Due{ID: r.ID, Keys: []string{uploads.QuarantineKey(r.TenantID, r.ID), r.ObjectKey}})
		}
		return err
	})
	return out, err
}

func (t uploadTarget) MarkDeleted(ctx context.Context, id uuid.UUID, at time.Time) error {
	return t.s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		return store.New(tx).MarkUploadFilesDeleted(ctx, store.MarkUploadFilesDeletedParams{ID: id, At: at})
	})
}
