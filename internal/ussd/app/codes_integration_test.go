//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// outboxed are the outbox's events of a type, oldest first, as their data.
func (h *harness) outboxed(eventType string) []map[string]any {
	h.t.Helper()
	rows, err := h.super.Query(context.Background(),
		`SELECT payload FROM ussd.outbox_events WHERE event_type = $1 ORDER BY occurred_at, id`, eventType)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			h.t.Fatal(err)
		}
		var env struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, env.Data)
	}
	return out
}

// member lets the harness's user manage another account too.
func (h *harness) member(tenant uuid.UUID) {
	h.accounts.AddMember(tenant, h.user, app.PermRead, app.PermManage)
}

func (h *harness) claim(tenant uuid.UUID, env string, kind domain.Kind, parent string, ext int) (app.Code, error) {
	return h.apps.Claim(context.Background(), h.manager(), tenant, app.NewCode{Environment: env, Kind: kind, Parent: parent, Extension: ext})
}

func envelope(t *testing.T, eventType string, tenant uuid.UUID, data any) []byte {
	t.Helper()
	env, err := events.New(uuid.New(), eventType, 1, tenant, t0, "", data)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func billingEvent(t *testing.T, eventType string, tenant uuid.UUID, sourceType string, source uuid.UUID, kind domain.Kind) []byte {
	data := map[string]any{"tenant_id": tenant, "environment": "live", "asset_id": uuid.New(), "kind": kind, "label": "x",
		"source_type": sourceType, "source_id": source, "invoice_id": uuid.New(), "suspended_at": t0, "suspended_by": nil,
		"reactivated_at": t0, "released_on": "2026-12-14"}
	return envelope(t, eventType, tenant, data)
}

func applicationEvent(t *testing.T, tenant, item uuid.UUID, env, kind, network, label, to string) []byte {
	var l any = label
	if label == "" {
		l = nil
	}
	data := map[string]any{"tenant_id": tenant, "environment": env, "application_id": uuid.New(), "reference": "APP-000001",
		"item_id": item, "kind": kind, "network": network, "label": l, "from_state": "approved_awaiting_payment", "to_state": to,
		"event": "pay", "summary": map[string]any{"state": to, "partly": false}, "reason": nil, "changed_at": t0}
	return envelope(t, "application.status_changed", tenant, data)
}

func wantCode(t *testing.T, err error, code problem.Code, detail string) {
	t.Helper()
	wantProblem(t, err, code, detail)
}

// TestClaim_ChannelsAndRanges: a channel or an aligned range is the
// account's at once; live, billing is told (the pack's fee, monthly, no
// operator); every claim says so to the client (task 11.6).
func TestClaim_ChannelsAndRanges(t *testing.T) {
	h := newHarness(t)
	ch, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 12)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Status != domain.CodeActive || ch.Dialled != "*309*12#" || ch.From != 12 || ch.To != 12 || ch.TenantID != h.tenant ||
		ch.Source != "self_service" || !ch.AllocatedAt.Equal(t0) {
		t.Fatalf("the channel: %+v", ch)
	}
	rg, err := h.claim(h.tenant, "live", domain.KindExtensionRange, "309", 20)
	if err != nil {
		t.Fatal(err)
	}
	if rg.Dialled != "*309*20#-*309*29#" || rg.From != 20 || rg.To != 29 || rg.Kind != domain.KindExtensionRange {
		t.Fatalf("the range: %+v", rg)
	}
	sb, err := h.claim(h.tenant, "sandbox", domain.KindSharedChannel, "999", 12)
	if err != nil || sb.Environment != "sandbox" || sb.Dialled != "*999*12#" {
		t.Fatalf("a sandbox channel: %+v, %v", sb, err)
	}

	billed := h.outboxed("billable_asset.activated")
	if len(billed) != 2 {
		t.Fatalf("billed %d, want the two live claims only: %v", len(billed), billed)
	}
	want := map[string]any{"tenant_id": h.tenant.String(), "asset_type": "ussd_code", "source_id": ch.ID.String(),
		"kind": "ussd_shared_channel", "label": "*309*12#", "country_code": "KE", "operator_code": nil, "revenue_code": "ussd",
		"currency": "KES", "fee_minor": float64(150000), "prices_include_tax": false, "interval": "month", "billing_starts_on": "2026-12-14"}
	if !sameJSON(billed[0], want) {
		t.Fatalf("the channel's billing: %v\nwant %v", billed[0], want)
	}
	if billed[1]["kind"] != "ussd_extension_range" || billed[1]["fee_minor"] != float64(1200000) || billed[1]["label"] != "*309*20#-*309*29#" {
		t.Fatalf("the range's billing: %v", billed[1])
	}
	changed := h.outboxed("ussd_code.status_changed")
	if len(changed) != 3 || changed[0]["from_status"] != nil || changed[0]["to_status"] != "active" || changed[0]["code"] != "*309*12#" ||
		changed[0]["network"] != nil || changed[2]["environment"] != "sandbox" {
		t.Fatalf("status events: %v", changed)
	}

	got, err := h.apps.Codes(context.Background(), h.manager(), h.tenant, "live")
	if err != nil || len(got) != 2 || got[0].ID != ch.ID || got[1].ID != rg.ID {
		t.Fatalf("the account's live codes: %+v, %v", got, err)
	}
	if one, err := h.apps.Code(context.Background(), h.manager(), h.tenant, sb.ID); err != nil || one.ID != sb.ID {
		t.Fatalf("one code: %+v, %v", one, err)
	}
	if _, err := h.apps.Code(context.Background(), h.manager(), uuid.New(), sb.ID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("through another account: %v", err)
	}
}

// TestClaim_OneWinnerPerChannel: ten accounts racing for one channel, one
// wins; a range over a taken channel is refused.
func TestClaim_OneWinnerPerChannel(t *testing.T) {
	h := newHarness(t)
	// Five rounds, each ten accounts racing for one channel: every loser
	// is told it's taken (a deadlock between racing inserts would be v4's
	// own error).
	for _, ext := range []int{31, 41, 51, 61, 71} {
		var wg sync.WaitGroup
		results := make([]error, 10)
		for i := range results {
			tenant := uuid.New()
			h.member(tenant)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, results[i] = h.claim(tenant, "live", domain.KindSharedChannel, "309", ext)
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range results {
			var p *problem.Problem
			switch {
			case err == nil:
				won++
			case errors.As(err, &p) && p.Code == problem.VAL4036:
			default:
				t.Fatalf("extension %d, a loser's error: %v", ext, err)
			}
		}
		if won != 1 {
			t.Fatalf("extension %d: %d won", ext, won)
		}
	}
	_, err := h.claim(h.tenant, "live", domain.KindExtensionRange, "309", 30)
	wantCode(t, err, problem.VAL4036, "taken")
	if n := len(h.outboxed("billable_asset.activated")); n != 5 {
		t.Fatalf("billed %d times, want once per channel", n)
	}
}

// TestClaim_Refusals: what can't be claimed, and why.
func TestClaim_Refusals(t *testing.T) {
	h := newHarness(t)
	closed, noFee := *h.apps, *h.apps
	closedPack, noFeePack := *h.apps.Pack, *h.apps.Pack
	cu, fu := *closedPack.USSD, *noFeePack.USSD
	cu.SelfServiceOpen, fu.ExtensionRangeFeeMinor = false, nil
	closedPack.USSD, noFeePack.USSD = &cu, &fu
	closed.Pack, noFee.Pack = &closedPack, &noFeePack
	ctx := context.Background()
	claim := func(a *app.Apps, env string, kind domain.Kind, parent string, ext int) error {
		_, err := a.Claim(ctx, h.manager(), h.tenant, app.NewCode{Environment: env, Kind: kind, Parent: parent, Extension: ext})
		return err
	}
	wantCode(t, claim(&closed, "live", domain.KindSharedChannel, "309", 12), problem.VAL4036, "self-service")
	if err := claim(&closed, "sandbox", domain.KindSharedChannel, "999", 12); err != nil {
		t.Fatalf("the sandbox is open while live is closed: %v", err)
	}
	wantCode(t, claim(&noFee, "live", domain.KindExtensionRange, "309", 20), problem.VAL4036, "fee")
	wantCode(t, claim(h.apps, "live", domain.KindSharedChannel, "555", 12), problem.VAL4036, "parent")
	wantCode(t, claim(h.apps, "live", domain.KindSharedChannel, "999", 13), problem.VAL4036, "parent")
	wantCode(t, claim(h.apps, "sandbox", domain.KindSharedChannel, "309", 13), problem.VAL4036, "parent")
	wantCode(t, claim(h.apps, "live", domain.KindExtensionRange, "309", 21), problem.VAL4000, "multiple of 10")
	wantCode(t, claim(h.apps, "live", domain.KindSharedChannel, "309", 9), problem.VAL4000, "10 to 999")
	wantCode(t, claim(h.apps, "live", domain.KindSharedChannel, "309", 1000), problem.VAL4000, "10 to 999")
	wantCode(t, claim(h.apps, "live", domain.KindExtensionRange, "309", 990+10), problem.VAL4000, "10 to 999")
	wantCode(t, claim(h.apps, "live", domain.KindDedicated, "309", 14), problem.VAL4000, "kind")
	wantCode(t, claim(h.apps, "staging", domain.KindSharedChannel, "309", 14), problem.VAL4000, "environment")
	for ext := 20; ext < 24; ext++ { // 12 above and 4 more: the cap of 5
		if err := claim(h.apps, "sandbox", domain.KindSharedChannel, "999", ext); err != nil {
			t.Fatal(err)
		}
	}
	wantCode(t, claim(h.apps, "sandbox", domain.KindSharedChannel, "999", 30), problem.VAL4036, "at most 5")

	reader := uuid.New()
	h.accounts.AddMember(h.tenant, reader, app.PermRead)
	if _, err := h.apps.Claim(ctx, app.Caller{User: reader}, h.tenant, app.NewCode{Environment: "live", Kind: domain.KindSharedChannel,
		Parent: "309", Extension: 40}); !errors.Is(err, app.ErrPermissionDenied) {
		t.Fatalf("a reader claiming: %v", err)
	}
	// An API client claims in its own environment only.
	sandboxClient := app.Caller{Client: uuid.New(), ClientTenant: h.tenant, Environment: "sandbox"}
	_, err := h.apps.Claim(ctx, sandboxClient, h.tenant, app.NewCode{Kind: domain.KindSharedChannel, Parent: "999", Extension: 40})
	wantCode(t, err, problem.VAL4036, "at most 5")
	if _, err := h.apps.Claim(ctx, sandboxClient, h.tenant, app.NewCode{Environment: "live", Kind: domain.KindSharedChannel,
		Parent: "309", Extension: 40}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a sandbox client claiming live: %v", err)
	}
}

// TestPool_ReservedNeverOffered: a channel kept for its v3 owner is never
// offered nor claimed, and keeps its block out of the ranges.
func TestPool_ReservedNeverOffered(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	v3Owner := uuid.New()
	if err := h.super.WithTenantTx(ctx, v3Owner, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).CreateCode(ctx, store.CreateCodeParams{ID: uuid.New(), TenantID: v3Owner, Environment: "live",
			Kind: store.UssdCodeKindUssdSharedChannel, Status: store.UssdCodeStatusReserved, Parent: pgtype.Text{String: "309", Valid: true},
			ExtensionFrom: pgtype.Int4{Int32: 47, Valid: true}, ExtensionTo: pgtype.Int4{Int32: 47, Valid: true},
			Source: "v3", SourceRef: pgtype.Text{String: "v3:309*47", Valid: true}, At: t0})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 12); err != nil {
		t.Fatal(err)
	}
	channels, err := h.apps.FreeCodes(ctx, h.manager(), h.tenant, "live", "309", domain.KindSharedChannel, 40, 10)
	if err != nil || len(channels) != 10 || channels[0].From != 41 || channels[6].From != 48 {
		t.Fatalf("channels after 40: %v, %v (47 is reserved)", channels, err)
	}
	all, _ := h.apps.FreeCodes(ctx, h.manager(), h.tenant, "live", "309", domain.KindSharedChannel, 0, 1000)
	for _, c := range all {
		if c.From == 47 || c.From == 12 {
			t.Fatalf("%d offered", c.From)
		}
	}
	if len(all) != 990-2 {
		t.Fatalf("%d channels free, want 988", len(all))
	}
	ranges, err := h.apps.FreeCodes(ctx, h.manager(), h.tenant, "live", "309", domain.KindExtensionRange, 0, 4)
	if err != nil || len(ranges) != 4 || ranges[0].From != 20 || ranges[1].From != 30 || ranges[2].From != 50 || ranges[3].From != 60 {
		t.Fatalf("ranges: %v, %v (10-19 has 12, 40-49 has the reserved 47)", ranges, err)
	}
	_, err = h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 47)
	wantCode(t, err, problem.VAL4036, "taken")
	_, err = h.claim(h.tenant, "live", domain.KindExtensionRange, "309", 40)
	wantCode(t, err, problem.VAL4036, "taken")
	if _, err := h.apps.FreeCodes(ctx, h.manager(), h.tenant, "live", "555", domain.KindSharedChannel, 0, 10); err == nil {
		t.Fatal("the pool of a parent that isn't VASPRO's")
	}
}

// TestRelease_Once: a channel released is released once: one billing
// event, one status event; it blocks running sessions; a dedicated code
// isn't released here.
func TestRelease_Once(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ch, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 12)
	if err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(time.Hour)
	got, err := h.apps.Release(ctx, h.manager(), h.tenant, ch.ID)
	if err != nil || got.Status != domain.CodeReleased || got.ReleasedAt == nil || !got.ReleasedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("released: %+v, %v", got, err)
	}
	again, err := h.apps.Release(ctx, h.manager(), h.tenant, ch.ID)
	if err != nil || again.Status != domain.CodeReleased || !again.ReleasedAt.Equal(*got.ReleasedAt) {
		t.Fatalf("released again: %+v, %v", again, err)
	}
	if r := h.outboxed("billable_asset.released"); len(r) != 1 || r[0]["source_id"] != ch.ID.String() ||
		r[0]["asset_type"] != "ussd_code" || r[0]["released_on"] != "2026-12-14" {
		t.Fatalf("billing told: %v", r)
	}
	if c := h.outboxed("ussd_code.status_changed"); len(c) != 2 || c[1]["from_status"] != "active" || c[1]["to_status"] != "released" {
		t.Fatalf("status events: %v", c)
	}
	if blocked, err := h.blocked.Blocked(ctx, ch.ID); err != nil || !blocked {
		t.Fatalf("not blocked: %v, %v", blocked, err)
	}

	sb, _ := h.claim(h.tenant, "sandbox", domain.KindSharedChannel, "999", 12)
	if _, err := h.apps.Release(ctx, h.manager(), h.tenant, sb.ID); err != nil {
		t.Fatal(err)
	}
	if r := h.outboxed("billable_asset.released"); len(r) != 1 {
		t.Fatalf("a sandbox release billed: %v", r)
	}

	item := uuid.New()
	if err := h.apps.HandleApplicationEvent(ctx, applicationEvent(t, h.tenant, item, "live", "ussd_code", "SAFARICOM", "*483*55#", "active")); err != nil {
		t.Fatal(err)
	}
	codes, _ := h.apps.Codes(ctx, h.manager(), h.tenant, "live")
	var dedicated app.Code
	for _, c := range codes {
		if c.Kind == domain.KindDedicated {
			dedicated = c
		}
	}
	_, err = h.apps.Release(ctx, h.manager(), h.tenant, dedicated.ID)
	wantCode(t, err, problem.VAL4036, "application")
}

// TestCooloff: a released channel is kept for its previous owner for the
// pack's days: nobody else may claim it, nor see it in the pool; dialled,
// it says it's no longer available; its owner may reclaim it once
// billing says nothing is owed on it.
func TestCooloff(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	other := uuid.New()
	h.member(other)
	ch, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 33)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.apps.Release(ctx, h.manager(), h.tenant, ch.ID); err != nil {
		t.Fatal(err)
	}

	_, err = h.claim(other, "live", domain.KindSharedChannel, "309", 33)
	wantCode(t, err, problem.VAL4036, "cooling off")
	_, err = h.claim(other, "live", domain.KindExtensionRange, "309", 30)
	wantCode(t, err, problem.VAL4036, "cooling off")
	theirs, _ := h.apps.FreeCodes(ctx, h.manager(), other, "live", "309", domain.KindSharedChannel, 32, 1)
	mine, _ := h.apps.FreeCodes(ctx, h.manager(), h.tenant, "live", "309", domain.KindSharedChannel, 32, 1)
	if len(theirs) != 1 || theirs[0].From != 34 || len(mine) != 1 || mine[0].From != 33 {
		t.Fatalf("the pool: another's %v, the owner's %v", theirs, mine)
	}
	if got := h.step(form("gw-c1", "*309*33#", "")); got != end("This service is no longer available.") {
		t.Fatalf("dialled while cooling off: %+v", got)
	}

	h.billing.SetUnpaid(ch.ID, 1)
	_, err = h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 33)
	wantCode(t, err, problem.VAL4036, "unpaid")
	h.billing.SetUnpaid(ch.ID, 0)
	back, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 33)
	if err != nil || back.ID == ch.ID || back.Status != domain.CodeActive {
		t.Fatalf("reclaimed: %+v, %v", back, err)
	}
	if blocked, _ := h.blocked.Blocked(ctx, back.ID); blocked {
		t.Fatal("the reclaimed code is blocked")
	}

	// After the cool-off, anyone; billing isn't asked for a stranger.
	other2 := uuid.New()
	h.member(other2)
	c2, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 35)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.apps.Release(ctx, h.manager(), h.tenant, c2.ID); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(30*24*time.Hour - time.Second)
	_, err = h.claim(other2, "live", domain.KindSharedChannel, "309", 35)
	wantCode(t, err, problem.VAL4036, "cooling off")
	h.clk.Advance(time.Second)
	asked := h.billing.Asked()
	if _, err := h.claim(other2, "live", domain.KindSharedChannel, "309", 35); err != nil {
		t.Fatalf("after the cool-off: %v", err)
	}
	if h.billing.Asked() != asked {
		t.Fatal("billing asked about another account's old channel")
	}
	h.billing.FailWith(errors.New("billing down"))
	c3, _ := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 36)
	_, _ = h.apps.Release(ctx, h.manager(), h.tenant, c3.ID)
	if _, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 36); err == nil {
		t.Fatal("reclaimed while billing couldn't say: it must fail closed")
	}
}

// TestBillingSuspension_EndsSessionsWithTheCodesMessage: billing's
// suspension ends a running session at its next step with the code's
// unavailable message, refuses new ones, and reactivation serves again.
func TestBillingSuspension_EndsSessionsWithTheCodesMessage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	client := newClientApp(t, script("CON Menu\n1. Balance", "CON never", "CON Welcome back"))
	a, _, err := h.apps.Create(ctx, h.manager(), h.tenant, app.NewApp{Environment: "live", Name: "External", Mode: "external",
		URL: client.URL, DefaultMessage: "Try again later", UnavailableMessage: "Paused for now"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 12)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.apps.AttachApp(ctx, h.manager(), h.tenant, ch.ID, &a.ID); err != nil {
		t.Fatal(err)
	}
	if got := h.step(form("gw-s1", "*309*12#", "")); got != cont("Menu\n1. Balance") {
		t.Fatalf("the start: %+v", got)
	}
	suspend := billingEvent(t, "asset.suspended", h.tenant, "ussd_code", ch.ID, domain.KindSharedChannel)
	if err := h.apps.HandleBillingEvent(ctx, suspend); err != nil {
		t.Fatal(err)
	}
	if err := h.apps.HandleBillingEvent(ctx, suspend); err != nil { // redelivered: once
		t.Fatal(err)
	}
	if got := h.step(form("gw-s1", "*309*12#", "1")); got != end("Paused for now") || client.calls() != 1 {
		t.Fatalf("the running session's next step: %+v, %d calls", got, client.calls())
	}
	if got := h.step(form("gw-s2", "*309*12#", "")); got != end("Paused for now") || client.calls() != 1 {
		t.Fatalf("a new session: %+v", got)
	}
	if c, _ := h.apps.Code(ctx, h.manager(), h.tenant, ch.ID); c.Status != domain.CodeSuspended {
		t.Fatalf("the code: %+v", c)
	}
	if err := h.apps.HandleBillingEvent(ctx, billingEvent(t, "asset.reactivated", h.tenant, "ussd_code", ch.ID, domain.KindSharedChannel)); err != nil {
		t.Fatal(err)
	}
	if got := h.step(form("gw-s3", "*309*12#", "")); got != cont("never") {
		t.Fatalf("after reactivation: %+v", got)
	}
	// The suspension redelivered after the reactivation changes nothing:
	// each event applies once, in its turn.
	if err := h.apps.HandleBillingEvent(ctx, suspend); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.apps.Code(ctx, h.manager(), h.tenant, ch.ID); c.Status != domain.CodeActive {
		t.Fatalf("a redelivered suspension after the reactivation: %+v", c)
	}
	// An event naming another account for this code is ignored.
	if err := h.apps.HandleBillingEvent(ctx, billingEvent(t, "asset.suspended", uuid.New(), "ussd_code", ch.ID, domain.KindSharedChannel)); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.apps.Code(ctx, h.manager(), h.tenant, ch.ID); c.Status != domain.CodeActive {
		t.Fatalf("another account's event moved the code: %+v", c)
	}
	changed := h.outboxed("ussd_code.status_changed")
	if len(changed) != 3 || changed[1]["to_status"] != "suspended" || changed[2]["from_status"] != "suspended" || changed[2]["to_status"] != "active" {
		t.Fatalf("status events: %v", changed)
	}
	if e := h.ended(); len(e) < 2 || e[0]["reason"] != "unavailable" {
		t.Fatalf("the sessions' endings: %v", e)
	}

	// Billing's release: released, blocked, not told back to billing.
	if err := h.apps.HandleBillingEvent(ctx, billingEvent(t, "asset.released", h.tenant, "ussd_code", ch.ID, domain.KindSharedChannel)); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.apps.Code(ctx, h.manager(), h.tenant, ch.ID); c.Status != domain.CodeReleased {
		t.Fatalf("after billing's release: %+v", c)
	}
	if b, err := h.blocked.Blocked(ctx, ch.ID); err != nil || !b {
		t.Fatalf("released by billing but not blocked: %v, %v", b, err)
	}
	if r := h.outboxed("billable_asset.released"); len(r) != 0 {
		t.Fatalf("billing's own release echoed: %v", r)
	}
	// An event for an asset that isn't ussd's is left alone.
	if err := h.apps.HandleBillingEvent(ctx, billingEvent(t, "asset.suspended", h.tenant, "sender_id", uuid.New(), "sender_id")); err != nil {
		t.Fatalf("another service's asset: %v", err)
	}
}

// TestDedicated_FromApplications: a dedicated code that goes active is
// registered, its label read as dialled; one that can't be read, or is
// already someone's on that network, is dead-lettered, never guessed nor
// overwritten; expiry releases it; billing's suspension reaches it by
// its application item.
func TestDedicated_FromApplications(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	item := uuid.New()
	if err := h.apps.HandleApplicationEvent(ctx, applicationEvent(t, h.tenant, item, "live", "ussd_code", "SAFARICOM", "483*55", "active")); err != nil {
		t.Fatal(err)
	}
	codes, _ := h.apps.Codes(ctx, h.manager(), h.tenant, "live")
	if len(codes) != 1 || codes[0].Dialled != "*483*55#" || codes[0].Network != "SAFARICOM" || codes[0].Kind != domain.KindDedicated ||
		codes[0].Source != "application_item" || codes[0].Status != domain.CodeActive {
		t.Fatalf("registered: %+v", codes)
	}
	if err := h.apps.HandleApplicationEvent(ctx, applicationEvent(t, h.tenant, item, "live", "ussd_code", "SAFARICOM", "483*55", "active")); err != nil {
		t.Fatalf("the same item again: %v", err)
	}
	if c := h.outboxed("ussd_code.status_changed"); len(c) != 1 || c[0]["network"] != "SAFARICOM" || c[0]["code"] != "*483*55#" {
		t.Fatalf("status events: %v", c)
	}
	if b := h.outboxed("billable_asset.activated"); len(b) != 0 {
		t.Fatalf("a dedicated code billed by ussd: %v", b)
	}

	for name, raw := range map[string][]byte{
		"a label that isn't a code":        applicationEvent(t, h.tenant, uuid.New(), "live", "ussd_code", "SAFARICOM", "Code 483", "active"),
		"no label":                         applicationEvent(t, h.tenant, uuid.New(), "live", "ussd_code", "SAFARICOM", "", "active"),
		"the code already on that network": applicationEvent(t, uuid.New(), uuid.New(), "live", "ussd_code", "SAFARICOM", "*483*55#", "active"),
	} {
		if err := h.apps.HandleApplicationEvent(ctx, raw); !errors.Is(err, bus.ErrDeadLetter) {
			t.Errorf("%s: %v, want a dead letter", name, err)
		}
	}
	// The same code on another network is another code.
	if err := h.apps.HandleApplicationEvent(ctx, applicationEvent(t, h.tenant, uuid.New(), "live", "ussd_code", "AIRTEL_KE", "*483*55#", "active")); err != nil {
		t.Fatalf("another network: %v", err)
	}
	// Other kinds and other states are applications' business only.
	for _, raw := range [][]byte{
		applicationEvent(t, h.tenant, uuid.New(), "live", "sender_id", "SAFARICOM", "ACME", "active"),
		applicationEvent(t, h.tenant, uuid.New(), "live", "ussd_code", "SAFARICOM", "*484#", "applying"),
	} {
		if err := h.apps.HandleApplicationEvent(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}

	if err := h.apps.HandleBillingEvent(ctx, billingEvent(t, "asset.suspended", h.tenant, "application_item", item, domain.KindDedicated)); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.apps.Code(ctx, h.manager(), h.tenant, codes[0].ID); c.Status != domain.CodeSuspended {
		t.Fatalf("suspended by billing through its item: %+v", c)
	}
	if err := h.apps.HandleApplicationEvent(ctx, applicationEvent(t, h.tenant, item, "live", "ussd_code", "SAFARICOM", "*483*55#", "expired")); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.apps.Code(ctx, h.manager(), h.tenant, codes[0].ID); c.Status != domain.CodeReleased {
		t.Fatalf("expired: %+v", c)
	}
	// Released, its network is free for the next registration.
	if err := h.apps.HandleApplicationEvent(ctx, applicationEvent(t, uuid.New(), uuid.New(), "live", "ussd_code", "SAFARICOM", "*483*55#", "active")); err != nil {
		t.Fatalf("registered again after the release: %v", err)
	}
}

// TestCodes_AttachApp: a code takes an app of its own account and
// environment, or none.
func TestCodes_AttachApp(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	live, sandbox := h.menuApp("Live"), app.App{}
	var err error
	if sandbox, _, err = h.apps.Create(ctx, h.manager(), h.tenant, app.NewApp{Environment: "sandbox", Name: "Sandbox", Mode: "menu", DefaultMessage: "x"}); err != nil {
		t.Fatal(err)
	}
	ch, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 12)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.apps.AttachApp(ctx, h.manager(), h.tenant, ch.ID, &live.ID)
	if err != nil || got.AppID == nil || *got.AppID != live.ID {
		t.Fatalf("attached: %+v, %v", got, err)
	}
	_, err = h.apps.AttachApp(ctx, h.manager(), h.tenant, ch.ID, &sandbox.ID)
	wantCode(t, err, problem.VAL4000, "environment")
	other := uuid.New()
	h.member(other)
	theirs, _, _ := h.apps.Create(ctx, h.manager(), other, app.NewApp{Environment: "live", Name: "Theirs", Mode: "menu", DefaultMessage: "x"})
	_, err = h.apps.AttachApp(ctx, h.manager(), h.tenant, ch.ID, &theirs.ID)
	wantCode(t, err, problem.VAL4000, "app")
	if got, err := h.apps.AttachApp(ctx, h.manager(), h.tenant, ch.ID, nil); err != nil || got.AppID != nil {
		t.Fatalf("detached: %+v, %v", got, err)
	}
	if _, err := h.apps.Release(ctx, h.manager(), h.tenant, ch.ID); err != nil {
		t.Fatal(err)
	}
	_, err = h.apps.AttachApp(ctx, h.manager(), h.tenant, ch.ID, &live.ID)
	wantCode(t, err, problem.VAL4036, "released")
}

// TestBlockedSet: rebuilt from the database (a missed event can't leave a
// code wrongly serving or wrongly blocked); without Redis, running
// sessions go on, counted for the alert, and new ones are still checked
// against the database.
func TestBlockedSet(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	client := newClientApp(t, script("CON Menu", "CON Next", "CON Again", "CON More"))
	h.seed(appSpec{mode: store.UssdAppModeExternal, url: client.URL, unavailable: "Paused"}, channel(12))
	h.step(form("gw-b1", "*309*12#", ""))
	var codeID string
	if err := h.super.QueryRow(ctx, `SELECT id FROM ussd.codes WHERE extension_from = 12`).Scan(&codeID); err != nil {
		t.Fatal(err)
	}
	id := uuid.MustParse(codeID)
	// Suspended in the database with no event (a missed one), and a
	// stray block on a code that serves.
	if _, err := h.super.Exec(ctx, `UPDATE ussd.codes SET status = 'suspended', reason = 'by hand' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	stray := uuid.New()
	if err := h.blocked.Block(ctx, stray); err != nil {
		t.Fatal(err)
	}
	if err := h.apps.ReconcileBlocked(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := h.blocked.Blocked(ctx, id); !b {
		t.Fatal("a suspended code isn't blocked after the reconcile")
	}
	if b, _ := h.blocked.Blocked(ctx, stray); b {
		t.Fatal("a stray block survived the reconcile")
	}
	if got := h.step(form("gw-b1", "*309*12#", "1")); got != end("Paused") {
		t.Fatalf("the running session after the reconcile: %+v", got)
	}
	// A code released lately stays blocked through the reconcile, for as
	// long as a session could still be running on it.
	rel, err := h.claim(h.tenant, "live", domain.KindSharedChannel, "309", 77)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.apps.Release(ctx, h.manager(), h.tenant, rel.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.blocked.Replace(ctx, nil); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(5 * time.Minute)
	if err := h.apps.ReconcileBlocked(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := h.blocked.Blocked(ctx, rel.ID); !b {
		t.Fatal("a code released 5 minutes ago isn't blocked after the reconcile")
	}

	// Redis gone: a running session goes on and the failure is counted.
	if _, err := h.super.Exec(ctx, `UPDATE ussd.codes SET status = 'active', reason = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := h.apps.ReconcileBlocked(ctx); err != nil {
		t.Fatal(err)
	}
	h.step(form("gw-b2", "*309*12#", ""))
	h.svc.Blocked = failingBlocked{}
	if got := h.step(form("gw-b2", "*309*12#", "1")); !got.Answer.Continue {
		t.Fatalf("fail open: %+v", got)
	}
	if h.metrics.blocked != 1 {
		t.Fatalf("counted %d", h.metrics.blocked)
	}
	// New sessions are still checked against the database.
	if _, err := h.super.Exec(ctx, `UPDATE ussd.codes SET status = 'suspended', reason = 'by hand' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if got := h.step(form("gw-b3", "*309*12#", "")); got != end("Paused") {
		t.Fatalf("a new session without Redis: %+v", got)
	}
	if !strings.Contains(codeID, "-") {
		t.Fatal(codeID)
	}
}

// failingBlocked is a blocked set that can't be reached.
type failingBlocked struct{}

var errRedisDown = errors.New("redis: connection refused")

func (failingBlocked) Block(context.Context, uuid.UUID) error           { return errRedisDown }
func (failingBlocked) Unblock(context.Context, uuid.UUID) error         { return errRedisDown }
func (failingBlocked) Blocked(context.Context, uuid.UUID) (bool, error) { return false, errRedisDown }
func (failingBlocked) Replace(context.Context, []uuid.UUID) error       { return errRedisDown }

func sameJSON(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
