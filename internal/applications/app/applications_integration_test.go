//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

func TestForm(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	f, err := h.svc.Form(ctx, a.asReader(), a.id, domain.KindSenderID)
	if err != nil {
		t.Fatal(err)
	}
	if f.CountryCode != "KE" || f.PaymentWindowDays != 7 ||
		!slices.Equal(f.Form.Networks, []string{"SAFARICOM", "AIRTEL_KE", "TELKOM_KE", "EQUITEL"}) ||
		!slices.Equal(f.Form.RequiredDocuments, []string{"incorporation_cert", "authorisation_letter"}) {
		t.Fatalf("KE's sender ID form %+v", f)
	}
	if _, err := h.svc.Form(ctx, a.asReader(), a.id, "keyword"); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a kind nobody offers: %v", err)
	}
	if _, err := h.svc.Form(ctx, app.Caller{User: uuid.New()}, a.id, domain.KindSenderID); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("a stranger: %v", err)
	}
	if _, err := h.svc.Form(ctx, a.asClient(app.EnvSandbox), a.id, domain.KindShortcode); err != nil {
		t.Fatalf("an API client: %v", err)
	}
}

func TestCreateAndRead(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")

	got, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != domain.KindSenderID || got.Environment != app.EnvLive || got.CountryCode != "KE" || got.Currency != "KES" ||
		*got.Name != "ACME" || got.Reference != nil || got.SubmittedAt != nil ||
		got.Status != (domain.Summary{State: domain.StateDraft}) || len(got.Items) != 2 ||
		got.Items[0].Network != "AIRTEL_KE" || got.Items[1].Network != "SAFARICOM" || got.Items[0].State != domain.StateDraft {
		t.Fatalf("created %+v", got)
	}
	read, err := h.svc.Get(ctx, a.asReader(), a.id, got.ID)
	if err != nil || read.ID != got.ID || len(read.Items) != 2 {
		t.Fatalf("read back %+v, %v", read, err)
	}

	t.Run("who", func(t *testing.T) {
		if _, err := h.svc.Create(ctx, a.asReader(), a.id, a.senderID()); !errors.Is(err, app.ErrPermissionDenied) {
			t.Errorf("a reader creating: %v", err)
		}
		if _, err := h.svc.Create(ctx, app.Caller{User: uuid.New()}, a.id, a.senderID()); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("a stranger creating: %v", err)
		}
		if _, err := h.svc.Get(ctx, app.Caller{User: uuid.New()}, a.id, got.ID); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("a stranger reading: %v", err)
		}
		other := h.newAccount("business")
		if _, err := h.svc.Get(ctx, other.asManager(), other.id, got.ID); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("another account reading it: %v", err)
		}
		if _, err := h.svc.Create(ctx, app.Caller{Client: uuid.New(), ClientTenant: other.id, Environment: app.EnvLive}, a.id, a.senderID()); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("another account's API client: %v", err)
		}
		h.accounts.FailWith(errors.New("accounts down"))
		_, err := h.svc.Get(ctx, a.asReader(), a.id, got.ID)
		h.accounts.FailWith(nil)
		if err == nil || errors.Is(err, app.ErrNotFound) {
			t.Errorf("accounts down: %v, want a failure", err)
		}
	})

	t.Run("refusals store nothing", func(t *testing.T) {
		before := h.count(t, `SELECT count(*) FROM applications`)
		bad := a.senderID()
		bad.Name = str("ACME&CO")
		_, err := h.svc.Create(ctx, a.asManager(), a.id, bad)
		wantCode(t, err, problem.VAL4000)
		bad = a.senderID()
		bad.Networks = []string{"VODACOM"}
		_, err = h.svc.Create(ctx, a.asManager(), a.id, bad)
		wantCode(t, err, problem.VAL4000)
		bad = a.senderID()
		bad.Environment = "staging"
		_, err = h.svc.Create(ctx, a.asManager(), a.id, bad)
		wantCode(t, err, problem.VAL4000)
		if n := h.count(t, `SELECT count(*) FROM applications`); n != before {
			t.Errorf("%d applications stored by refusals", n-before)
		}
	})

	t.Run("environments", func(t *testing.T) {
		sandbox := a.senderID()
		sandbox.Environment = app.EnvSandbox
		mine, err := h.svc.Create(ctx, a.asManager(), a.id, sandbox)
		if err != nil || mine.Environment != app.EnvSandbox {
			t.Fatalf("a dashboard user's sandbox draft: %+v, %v", mine, err)
		}
		client := a.asClient(app.EnvSandbox)
		asked := a.senderID()
		asked.Environment = app.EnvLive // a client's environment is its token's
		theirs, err := h.svc.Create(ctx, client, a.id, asked)
		if err != nil || theirs.Environment != app.EnvSandbox {
			t.Fatalf("a sandbox client's draft: %+v, %v", theirs, err)
		}
		if _, err := h.svc.Get(ctx, client, a.id, got.ID); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("a sandbox client reading a live application: %v", err)
		}
		if _, err := h.svc.Get(ctx, a.asClient(app.EnvLive), a.id, theirs.ID); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("a live client reading a sandbox application: %v", err)
		}
		page, err := h.svc.List(ctx, client, a.id, app.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range page.Applications {
			if x.Environment != app.EnvSandbox {
				t.Errorf("a sandbox client listed a %s application", x.Environment)
			}
		}
	})
}

func TestList(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	var made []uuid.UUID
	for i := range 5 {
		req := a.senderID()
		if i == 2 {
			req = app.NewApplication{}
			req.Kind, req.Networks, req.Purpose = domain.KindShortcode, []string{"SAFARICOM"}, "Meter readings"
		}
		x, err := h.svc.Create(ctx, a.asManager(), a.id, req)
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, x.ID)
		h.clock.Advance(time.Minute)
	}
	slices.Reverse(made)
	var seen []uuid.UUID
	f := app.ListFilter{Limit: 2}
	for page := 0; ; page++ {
		p, err := h.svc.List(ctx, a.asReader(), a.id, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range p.Applications {
			seen = append(seen, x.ID)
			if len(x.Items) == 0 {
				t.Errorf("%s listed with no items", x.ID)
			}
		}
		if p.NextCursor == "" {
			break
		}
		if page > 5 {
			t.Fatal("paging never ends")
		}
		f.Cursor = p.NextCursor
	}
	if !slices.Equal(seen, made) {
		t.Fatalf("pages gave %v, want newest first %v", seen, made)
	}
	codes, err := h.svc.List(ctx, a.asReader(), a.id, app.ListFilter{Kind: domain.KindShortcode})
	if err != nil || len(codes.Applications) != 1 || codes.Applications[0].ID != made[2] {
		t.Fatalf("by kind: %+v, %v", codes, err)
	}
	sandbox, err := h.svc.List(ctx, a.asReader(), a.id, app.ListFilter{Environment: app.EnvSandbox})
	if err != nil || len(sandbox.Applications) != 0 {
		t.Fatalf("sandbox only: %+v, %v", sandbox, err)
	}
	_, err = h.svc.List(ctx, a.asReader(), a.id, app.ListFilter{Cursor: "nope"})
	wantCode(t, err, problem.VAL4000)
	_, err = h.svc.List(ctx, a.asReader(), a.id, app.ListFilter{Limit: 101})
	wantCode(t, err, problem.VAL4000)
	_, err = h.svc.List(ctx, a.asReader(), a.id, app.ListFilter{Environment: "staging"})
	wantCode(t, err, problem.VAL4000)
}

func TestUpdate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")
	x, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
	if err != nil {
		t.Fatal(err)
	}
	purpose := "  Order and payment alerts "
	docs := []uuid.UUID{a.cert}
	got, err := h.svc.Update(ctx, a.asManager(), a.id, x.ID, app.Patch{Purpose: &purpose, DocumentIDs: &docs})
	if err != nil || got.Purpose != "Order and payment alerts" || !slices.Equal(got.DocumentIDs, docs) || *got.Name != "ACME" {
		t.Fatalf("updated %+v, %v", got, err)
	}
	_, err = h.svc.Update(ctx, a.asManager(), a.id, x.ID, app.Patch{Preference: str("short")})
	wantCode(t, err, problem.VAL4000)
	if _, err := h.svc.Update(ctx, a.asReader(), a.id, x.ID, app.Patch{Purpose: &purpose}); !errors.Is(err, app.ErrPermissionDenied) {
		t.Fatalf("a reader: %v", err)
	}
	if _, err := h.svc.Update(ctx, a.asManager(), a.id, uuid.New(), app.Patch{Purpose: &purpose}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown application: %v", err)
	}
	all := []uuid.UUID{a.cert, a.letter}
	if _, err := h.svc.Update(ctx, a.asManager(), a.id, x.ID, app.Patch{DocumentIDs: &all}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Submit(ctx, a.asManager(), a.id, x.ID); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.Update(ctx, a.asManager(), a.id, x.ID, app.Patch{Purpose: &purpose})
	wantCode(t, err, problem.VAL4035)
}

func TestSubmit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("below Business", func(t *testing.T) {
		a := h.newAccount("starter")
		x, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.svc.Submit(ctx, a.asManager(), a.id, x.ID)
		wantCode(t, err, problem.KYC4020)
		if got, _ := h.svc.Get(ctx, a.asReader(), a.id, x.ID); got.Reference != nil || got.Items[0].State != domain.StateDraft {
			t.Fatalf("a refused submission changed it: %+v", got)
		}
	})

	t.Run("documents missing", func(t *testing.T) {
		a := h.newAccount("business")
		other := h.newAccount("business")
		rejected := h.accounts.AddDocument(a.id, "authorisation_letter", "rejected")
		req := a.senderID()
		req.DocumentIDs = []uuid.UUID{a.cert, rejected, other.letter}
		x, err := h.svc.Create(ctx, a.asManager(), a.id, req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.svc.Submit(ctx, a.asManager(), a.id, x.ID)
		wantCode(t, err, problem.VAL4000)
		var p *problem.Problem
		if errors.As(err, &p); p == nil || !strings.Contains(p.Detail, "authorisation_letter") {
			t.Fatalf("the refusal doesn't name what's missing: %v", err)
		}
		if n := h.count(t, `SELECT count(*) FROM ops_tickets WHERE application_id = $1`, x.ID); n != 0 {
			t.Fatalf("%d tickets opened by a refused submission", n)
		}
	})

	t.Run("submitted", func(t *testing.T) {
		a := h.newAccount("business")
		x, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
		if err != nil {
			t.Fatal(err)
		}
		before := len(h.events(t, "application.status_changed"))
		h.clock.Advance(5 * time.Minute)
		got, err := h.svc.Submit(ctx, a.asManager(), a.id, x.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Reference == nil || !validReference(*got.Reference) || got.SubmittedAt == nil || !got.SubmittedAt.Equal(h.clock.Now()) ||
			got.Status != (domain.Summary{State: domain.StateSubmitted}) {
			t.Fatalf("submitted %+v", got)
		}
		for _, it := range got.Items {
			if it.State != domain.StateSubmitted || !it.StateChangedAt.Equal(h.clock.Now()) {
				t.Errorf("item %+v", it)
			}
		}
		if n := h.count(t, `SELECT count(*) FROM state_changes c JOIN application_items i ON i.id = c.item_id
			WHERE i.application_id = $1 AND c.event = 'submit' AND c.actor = 'client' AND c.actor_id = $2`, x.ID, a.manager); n != 2 {
			t.Fatalf("%d history rows naming the submitter", n)
		}
		evs := h.events(t, "application.status_changed")[before:]
		if len(evs) != 2 {
			t.Fatalf("%d events for two networks", len(evs))
		}
		for _, e := range evs {
			assertEventValid(t, e)
			var d struct {
				Reference string `json:"reference"`
				From      string `json:"from_state"`
				To        string `json:"to_state"`
				Summary   struct {
					State string `json:"state"`
				} `json:"summary"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			if e.TenantID != a.id || d.Reference != *got.Reference || d.From != "draft" || d.To != "submitted" {
				t.Errorf("event %s", e.Data)
			}
		}
		_, err = h.svc.Submit(ctx, a.asManager(), a.id, x.ID)
		wantCode(t, err, problem.VAL4035)
		if _, err := h.svc.Submit(ctx, a.asReader(), a.id, x.ID); !errors.Is(err, app.ErrPermissionDenied) {
			t.Fatalf("a reader submitting: %v", err)
		}
	})

	t.Run("sandbox needs neither the tier nor documents", func(t *testing.T) {
		a := h.newAccount("sandbox")
		req := a.senderID()
		req.DocumentIDs = nil
		x, err := h.svc.Create(ctx, a.asClient(app.EnvSandbox), a.id, req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.Submit(ctx, a.asClient(app.EnvSandbox), a.id, x.ID); err != nil {
			t.Fatalf("a sandbox submission: %v", err)
		}
	})

	t.Run("ten at once: one submission, one ticket", func(t *testing.T) {
		a := h.newAccount("business")
		x, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := h.svc.Submit(ctx, a.asManager(), a.id, x.ID)
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		ok := 0
		for err := range errs {
			if err == nil {
				ok++
				continue
			}
			wantCode(t, err, problem.VAL4035)
		}
		if ok != 1 {
			t.Fatalf("%d submissions succeeded", ok)
		}
		if n := h.count(t, `SELECT count(*) FROM ops_tickets WHERE application_id = $1`, x.ID); n != 1 {
			t.Fatalf("%d tickets", n)
		}
	})
}

func TestWithdraw(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.newAccount("business")

	t.Run("one network, then the rest", func(t *testing.T) {
		x, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.Submit(ctx, a.asManager(), a.id, x.ID); err != nil {
			t.Fatal(err)
		}
		got, err := h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, []string{"AIRTEL_KE"}, " Safaricom only for now ")
		if err != nil {
			t.Fatal(err)
		}
		if got.Items[0].State != domain.StateWithdrawn || *got.Items[0].Reason != "Safaricom only for now" ||
			got.Items[1].State != domain.StateSubmitted || got.Status != (domain.Summary{State: domain.StateSubmitted, Partly: true}) {
			t.Fatalf("one withdrawn %+v", got)
		}
		_, err = h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, []string{"AIRTEL_KE"}, "")
		wantCode(t, err, problem.VAL4035)
		_, err = h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, []string{"TELKOM_KE"}, "")
		wantCode(t, err, problem.VAL4000)
		got, err = h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, nil, "")
		if err != nil || got.Status != (domain.Summary{State: domain.StateWithdrawn}) || got.Items[1].Reason != nil {
			t.Fatalf("the rest %+v, %v", got, err)
		}
		_, err = h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, nil, "")
		wantCode(t, err, problem.VAL4035)
	})

	t.Run("a draft, with no reference yet", func(t *testing.T) {
		x, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
		if err != nil {
			t.Fatal(err)
		}
		before := len(h.events(t, "application.status_changed"))
		if _, err := h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, nil, ""); err != nil {
			t.Fatal(err)
		}
		evs := h.events(t, "application.status_changed")[before:]
		if len(evs) != 2 {
			t.Fatalf("%d events", len(evs))
		}
		for _, e := range evs {
			assertEventValid(t, e)
		}
		_, err = h.svc.Submit(ctx, a.asManager(), a.id, x.ID)
		wantCode(t, err, problem.VAL4035)
	})

	t.Run("a reason too long, and a reader", func(t *testing.T) {
		x, err := h.svc.Create(ctx, a.asManager(), a.id, a.senderID())
		if err != nil {
			t.Fatal(err)
		}
		long := make([]byte, 501)
		for i := range long {
			long[i] = 'x'
		}
		_, err = h.svc.Withdraw(ctx, a.asManager(), a.id, x.ID, nil, string(long))
		wantCode(t, err, problem.VAL4000)
		if _, err := h.svc.Withdraw(ctx, a.asReader(), a.id, x.ID, nil, ""); !errors.Is(err, app.ErrPermissionDenied) {
			t.Fatalf("a reader: %v", err)
		}
	})
}

func validReference(r string) bool {
	if len(r) < 10 || r[:4] != "APP-" {
		return false
	}
	for _, c := range r[4:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
