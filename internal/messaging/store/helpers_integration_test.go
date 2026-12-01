//go:build integration

package store_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

const migrationsDir = "../../../migrations/messaging"

const systemRole = "messaging_system"

const (
	firstCorrelator = int64(100_000_000_000_000)
	lastCorrelator  = int64(9_999_999_999_999_999)
)

// messagingDB is one migrated Postgres with two pools: super (the
// migration-running superuser and table owner, which bypasses RLS but not
// CHECKs) and app (messaging_app, a login role whose only privileges come
// from messaging_service, as the service will connect). RLS and grants
// apply to app.
type messagingDB struct {
	pg    *testkit.Postgres
	super *vasdb.Pool
	app   *vasdb.Pool
}

func newMessagingDB(t *testing.T) messagingDB {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations(migrationsDir))
	if _, err := pg.Pool.Exec(ctx, `
		CREATE ROLE messaging_app LOGIN PASSWORD 'messaging_app';
		GRANT messaging_service TO messaging_app;
	`); err != nil {
		t.Fatalf("failed to set up messaging_app: %v", err)
	}
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=messaging,public")
	if err != nil {
		t.Fatalf("failed to connect as superuser: %v", err)
	}
	t.Cleanup(super.Close)
	app, err := vasdb.NewPool(ctx, pg.RoleDSN("messaging_app", "messaging_app")+"&search_path=messaging,public")
	if err != nil {
		t.Fatalf("failed to connect as messaging_app: %v", err)
	}
	t.Cleanup(app.Close)
	return messagingDB{pg: pg, super: super, app: app}
}

type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// wantCode checks err has SQLSTATE code; "" means success.
func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if code == "" {
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("expected SQLSTATE %s, got success", code)
	}
	if got := pgCode(err); got != code {
		t.Fatalf("expected SQLSTATE %s, got %q: %v", code, got, err)
	}
}

func count(ctx context.Context, q querier, query string, args ...any) int {
	var n int
	if err := q.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		panic(fmt.Sprintf("count %q: %v", query, err))
	}
	return n
}

func newID() uuid.UUID { return uuid.Must(ids.New()) }

// row is one row to insert, by column. Test-only: table and column names
// are this file's constants, never input.
type row map[string]any

var drop = &struct{}{}

// with copies base and applies changes; a change to drop removes it.
func with(base row, changes row) row {
	r := maps.Clone(base)
	for k, v := range changes {
		if v == drop {
			delete(r, k)
			continue
		}
		r[k] = v
	}
	return r
}

func insert(ctx context.Context, q querier, table string, r row) error {
	cols := slices.Sorted(maps.Keys(r))
	args := make([]any, len(cols))
	marks := make([]string, len(cols))
	for i, c := range cols {
		args[i] = r[c]
		marks[i] = fmt.Sprintf("$%d", i+1)
	}
	_, err := q.Exec(ctx, fmt.Sprintf("INSERT INTO messaging.%s (%s) VALUES (%s)",
		table, strings.Join(cols, ", "), strings.Join(marks, ", ")), args...)
	return err
}

func mustInsert(t *testing.T, ctx context.Context, q querier, table string, r row) {
	t.Helper()
	if err := insert(ctx, q, table, r); err != nil {
		t.Fatalf("insert into %s: %v", table, err)
	}
}

// The base rows: valid as given.

func campaignRow(tenant uuid.UUID) row {
	return row{
		"id": newID(), "tenant_id": tenant, "name": "November launch", "status": "draft",
		"audience_type": "group", "audience_id": newID(), "sender_id": "VASPRO",
		"text": "Karibu", "purpose": "promotional", "encoding": "gsm7", "segments": 1,
	}
}

// startedCampaign is a campaign the up-front check has passed.
func startedCampaign(tenant uuid.UUID) row {
	return with(campaignRow(tenant), row{"status": "expanding", "started_at": time.Now(), "planned": 10})
}

func uploadRow(tenant uuid.UUID) row {
	id := newID()
	return row{
		"id": id, "tenant_id": tenant, "file_name": "recipients.csv", "content_type": "text/csv",
		"object_key":        "uploads/transient/" + tenant.String() + "/" + id.String(),
		"upload_expires_at": time.Now().Add(15 * time.Minute), "delete_after": time.Now().Add(49 * time.Hour),
	}
}

// readyUpload is a scanned and counted upload a campaign holds.
func readyUpload(tenant uuid.UUID) row {
	return with(uploadRow(tenant), row{"status": "ready", "finished_at": time.Now(), "rows_valid": 9, "rows_invalid": 1, "delete_after": drop})
}

func sandboxReportRow(tenant uuid.UUID) row {
	return row{"id": newID(), "tenant_id": tenant, "correlator": int64(100000000000001), "report_type": 1, "dlrvalue": "stat:DELIVRD err:000", "due_at": time.Now()}
}

func batchRow(tenant, campaign uuid.UUID) row {
	return row{"id": newID(), "tenant_id": tenant, "campaign_id": campaign, "messages": 2, "tokens": "2", "status": "held"}
}

// Test numbers are in the reserved block (ROADMAP §8.4).
func messageRow(tenant uuid.UUID) row {
	return row{
		"id": newID(), "tenant_id": tenant, "recipient": "+254700000001", "recipient_hash": []byte{1, 2, 3},
		"network": "SAFARICOM", "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional",
		"encoding": "gsm7", "segments": 1, "tokens": "1", "status": "accepted", "expires_at": time.Now().Add(48 * time.Hour),
	}
}

func handoffRow(tenant, message uuid.UUID) row {
	return row{"id": newID(), "tenant_id": tenant, "message_id": message, "queue": "VASPRO_QUICK_1", "attempt": 1, "outcome": "confirmed"}
}

// hash32 is a made-up SHA-256: 32 bytes from one value.
func hash32(b byte) []byte {
	h := make([]byte, 32)
	h[0] = b
	return h
}

// reportRow is a report matched to a v4 message (task 7.9).
func reportRow(tenant, message uuid.UUID) row {
	return row{
		"id": newID(), "tenant_id": tenant, "message_id": message, "source": "kannel_v3", "correlator": firstCorrelator,
		"report_type": 1, "outcome": "delivered", "stat": "DELIVRD", "err": "000", "effect": "delivered", "value_hash": hash32(1),
		"raw": "type=1&message_id=100000000000000",
	}
}

// unmatchedRow is a report with no v4 message.
func unmatchedRow() row {
	return row{
		"id": newID(), "source": "kannel_v3", "reason": "unknown", "correlator": "100000000009999", "report_type": 1,
		"value_hash": hash32(1), "raw": "type=1&message_id=100000000009999",
	}
}

func limitRow(tenant uuid.UUID) row {
	return row{"id": newID(), "tenant_id": tenant, "scope": "account", "metric": "messages", "period": "day", "value": "1000", "updated_by": newID()}
}
