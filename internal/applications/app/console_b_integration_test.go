//go:build integration

package app_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// verified marks every document the application's kind requires verified
// (the checklist approval needs, task 10.7b).
func (h *harness) verified(t *testing.T, st app.Staff, x uuid.UUID) {
	t.Helper()
	tk, err := h.svc.Ticket(context.Background(), st, x)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range tk.Checklist {
		if _, err := h.svc.SetCheck(context.Background(), st, x, l.DocumentType, true, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// TestChecklist: one line per document the pack requires for the kind;
// approving needs every line verified (OQ-56).
func TestChecklist(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st := h.newStaff()
	a := h.newAccount("business")
	x := h.submittedSenderID(t, a)
	tk, err := h.svc.Ticket(ctx, st, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tk.Checklist) != 2 || tk.Checklist[0].DocumentType != "incorporation_cert" || tk.Checklist[1].DocumentType != "authorisation_letter" ||
		tk.Checklist[0].Verified != nil {
		t.Fatalf("checklist %+v", tk.Checklist)
	}
	for name, err := range map[string]error{
		"a type the kind doesn't need": func() error {
			_, err := h.svc.SetCheck(ctx, st, x.ID, "tax_certificate", true, "")
			return err
		}(),
		"not verified with no why": func() error { _, err := h.svc.SetCheck(ctx, st, x.ID, "incorporation_cert", false, " "); return err }(),
		"a note over 500": func() error {
			_, err := h.svc.SetCheck(ctx, st, x.ID, "incorporation_cert", false, strings.Repeat("x", 501))
			return err
		}(),
	} {
		if codeOf(err) != problem.VAL4000 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := h.svc.SetCheck(ctx, app.Staff{User: a.manager}, x.ID, "incorporation_cert", true, ""); !errors.Is(err, app.ErrStaffOnly) {
		t.Fatalf("not staff: %v", err)
	}
	tk, err = h.svc.SetCheck(ctx, st, x.ID, "incorporation_cert", false, "A photocopy, not certified.")
	if err != nil || tk.Checklist[0].Verified == nil || *tk.Checklist[0].Verified || *tk.Checklist[0].Note != "A photocopy, not certified." ||
		*tk.Checklist[0].CheckedBy != st.User {
		t.Fatalf("not verified: %+v, %v", tk.Checklist, err)
	}
	opt := app.OptionInput{Code: "ACME", Interval: "month", PricesIncludeTax: true}
	if _, err := h.svc.StartApplying(ctx, st, x.ID, "SAFARICOM", opt); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.Approve(ctx, st, x.ID, "SAFARICOM")
	if codeOf(err) != problem.VAL4035 || !strings.Contains(err.Error(), "incorporation_cert") || !strings.Contains(err.Error(), "authorisation_letter") {
		t.Fatalf("approved with the checklist open: %v", err)
	}
	if _, err := h.svc.SetCheck(ctx, st, x.ID, "incorporation_cert", true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = h.svc.Approve(ctx, st, x.ID, "SAFARICOM"); codeOf(err) != problem.VAL4035 || strings.Contains(err.Error(), "incorporation_cert") {
		t.Fatalf("one left: %v", err)
	}
	if _, err := h.svc.SetCheck(ctx, st, x.ID, "authorisation_letter", true, ""); err != nil {
		t.Fatal(err)
	}
	if tk, err = h.svc.Approve(ctx, st, x.ID, "SAFARICOM"); err != nil || item(t, tk.Application, "SAFARICOM").State != domain.StateActive {
		t.Fatalf("with every line verified: %v", err)
	}
	// A bulk approval with one ticket's checklist open moves none.
	b := h.newAccount("business")
	y := h.applyingCode(t, b)
	c := h.newAccount("business")
	z := h.applyingCodeOpen(t, c)
	_, err = h.svc.Bulk(ctx, st, app.BulkRequest{Action: "approve", Items: []app.BulkItem{{Application: y.ID, Network: "SAFARICOM"}, {Application: z.ID, Network: "SAFARICOM"}}})
	if codeOf(err) != problem.VAL4035 || !strings.Contains(err.Error(), *z.Reference) || strings.Contains(err.Error(), *y.Reference) {
		t.Fatalf("bulk with one open: %v", err)
	}
}

// TestBatches: a batch takes a network's live items of a kind in applying,
// once; its filing CSV; the operator's results applied all or nothing
// (OQ-56).
func TestBatches(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st := h.newStaff()
	opt := app.OptionInput{Code: "ACME", Interval: "month", PricesIncludeTax: true}
	var ids []app.Application
	for i := range 3 {
		a := h.newAccount("business")
		req := a.senderID()
		req.Networks = []string{"SAFARICOM"}
		if i == 2 {
			req.Purpose = "=HYPERLINK(\"x\")"
		}
		x, err := h.svc.Create(ctx, a.asManager(), a.id, req)
		if err != nil {
			t.Fatal(err)
		}
		if x, err = h.svc.Submit(ctx, a.asManager(), a.id, x.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.StartApplying(ctx, st, x.ID, "SAFARICOM", opt); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, x)
	}
	// Not taken: a shortcode, a sender ID on Airtel, one not yet applying.
	h.applyingCode(t, h.newAccount("business"))
	airtel := h.submittedSenderID(t, h.newAccount("business"))
	if _, err := h.svc.StartApplying(ctx, st, airtel.ID, "AIRTEL_KE", opt); err != nil {
		t.Fatal(err)
	}

	if _, err := h.svc.CreateBatch(ctx, app.Staff{User: uuid.New()}, "SAFARICOM", "sender_id"); !errors.Is(err, app.ErrStaffOnly) {
		t.Fatalf("not staff: %v", err)
	}
	b, err := h.svc.CreateBatch(ctx, st, "SAFARICOM", "sender_id")
	if err != nil || b.Items != 3 || b.Network != "SAFARICOM" || b.Kind != "sender_id" || b.CreatedBy != st.User {
		t.Fatalf("batch %+v, %v", b, err)
	}
	if _, err := h.svc.CreateBatch(ctx, st, "SAFARICOM", "sender_id"); codeOf(err) != problem.VAL4035 {
		t.Fatalf("none left: %v", err)
	}
	if page, err := h.svc.Batches(ctx, st, "", 0); err != nil || len(page.Batches) != 1 || page.Batches[0].ID != b.ID || page.Batches[0].Items != 3 {
		t.Fatalf("batches %+v, %v", page, err)
	}

	filing, err := h.svc.BatchFiling(ctx, st, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(filing)), "\n")
	if len(lines) != 4 || lines[0] != "reference,network,kind,name_or_code,purpose,account_id,operator_reference" {
		t.Fatalf("filing:\n%s", filing)
	}
	for _, x := range ids {
		if !strings.Contains(string(filing), *x.Reference+",SAFARICOM,sender_id,ACME,") {
			t.Errorf("%s not filed:\n%s", *x.Reference, filing)
		}
	}
	if !strings.Contains(string(filing), `"'=HYPERLINK(""x"")"`) {
		t.Errorf("a formula not made text:\n%s", filing)
	}
	if _, err := h.svc.BatchFiling(ctx, st, uuid.New()); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("an unknown batch: %v", err)
	}

	results := func(rows ...string) []byte {
		return []byte("reference,network,result,operator_reference,reason\n" + strings.Join(rows, "\n") + "\n")
	}
	ok := results(*ids[0].Reference+",SAFARICOM,approved,SAF-1,", *ids[1].Reference+",SAFARICOM,approved,SAF-2,",
		*ids[2].Reference+",SAFARICOM,rejected,,The name is taken.")
	before := h.count(t, `SELECT count(*) FROM state_changes`)
	for name, c := range map[string]struct {
		st   app.Staff
		file []byte
		code problem.Code
		err  error
	}{
		"no step-up for a rejection": {app.Staff{User: st.User, Session: uuid.New()}, ok, "", app.ErrStepUpRequired},
		"unreadable":                 {st, []byte("nope"), problem.VAL4000, nil},
		"a network not in the batch": {st, results(*airtel.Reference + ",AIRTEL_KE,approved,,"), problem.VAL4000, nil},
		"the checklists not done":    {st, ok, problem.VAL4035, nil},
	} {
		_, err := h.svc.ApplyBatchResults(ctx, c.st, b.ID, c.file)
		if (c.err != nil && !errors.Is(err, c.err)) || (c.err == nil && codeOf(err) != c.code) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if h.count(t, `SELECT count(*) FROM state_changes`) != before {
		t.Fatal("a refused file moved something")
	}
	for _, x := range ids {
		h.verified(t, st, x.ID)
	}
	res, err := h.svc.ApplyBatchResults(ctx, st, b.ID, ok)
	if err != nil {
		t.Fatal(err)
	}
	byRef := map[string]domain.State{}
	for _, r := range res {
		byRef[r.Reference] = r.State
	}
	if len(res) != 3 || byRef[*ids[0].Reference] != domain.StateActive || byRef[*ids[1].Reference] != domain.StateActive ||
		byRef[*ids[2].Reference] != domain.StateRejected {
		t.Fatalf("results %+v", res)
	}
	tk, _ := h.svc.Ticket(ctx, st, ids[0].ID)
	if it := item(t, tk.Application, "SAFARICOM"); it.MNOReference == nil || *it.MNOReference != "SAF-1" {
		t.Fatalf("the operator's reference %+v", it)
	}
	if page, _ := h.svc.Batches(ctx, st, "", 0); page.Batches[0].ResultsAppliedAt == nil {
		t.Fatal("results not recorded on the batch")
	}

	t.Run("two at once: each network in one batch", func(t *testing.T) {
		for range 4 {
			a := h.newAccount("business")
			x := h.submittedSenderID(t, a)
			if _, err := h.svc.StartApplying(ctx, st, x.ID, "AIRTEL_KE", opt); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		got := make([]int, 2)
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if b, err := h.svc.CreateBatch(ctx, st, "AIRTEL_KE", "sender_id"); err == nil {
					got[i] = b.Items
				} else if codeOf(err) != problem.VAL4035 {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if got[0]+got[1] != 5 { // the earlier Airtel sender ID too
			t.Fatalf("batched %v, want 5 networks between them", got)
		}
	})
	t.Run("one that finds its networks taken keeps no batch", func(t *testing.T) {
		for range 2 {
			x := h.submittedSenderID(t, h.newAccount("business"))
			if _, err := h.svc.StartApplying(ctx, st, x.ID, "AIRTEL_KE", opt); err != nil {
				t.Fatal(err)
			}
		}
		before, _ := h.svc.Batches(ctx, st, "", 100)
		var fired atomic.Bool
		app.SetBatchHook(func() {
			if !fired.CompareAndSwap(false, true) {
				return // the other's own call
			}
			// The first, holding, lets another take everything.
			if b, err := h.svc.CreateBatch(ctx, st, "AIRTEL_KE", "sender_id"); err != nil || b.Items != 2 {
				t.Errorf("the other: %+v, %v", b, err)
			}
		})
		defer app.SetBatchHook(nil)
		if _, err := h.svc.CreateBatch(ctx, st, "AIRTEL_KE", "sender_id"); codeOf(err) != problem.VAL4035 {
			t.Fatalf("found them taken: %v", err)
		}
		if after, _ := h.svc.Batches(ctx, st, "", 100); len(after.Batches) != len(before.Batches)+1 {
			t.Fatalf("%d batches, want one more", len(after.Batches)-len(before.Batches))
		}
	})
}

// TestQueue_Filters: staff find tickets by reference (closed too),
// account, kind, network and state (task 10.7b).
func TestQueue_Filters(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st := h.newStaff()
	a, b := h.newAccount("business"), h.newAccount("business")
	sender := h.submittedSenderID(t, a)
	code := h.submittedCode(t, b, "shortcode")
	closed, _ := h.activeShortcode(t, h.newAccount("business")) // its ticket closes once active
	refs := func(f app.QueueFilter) string {
		t.Helper()
		p, err := h.svc.Queue(ctx, st, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, tk := range p.Tickets {
			out = append(out, tk.Reference)
		}
		return strings.Join(out, ",")
	}
	if got := refs(app.QueueFilter{}); got != *sender.Reference+","+*code.Reference {
		t.Errorf("the open queue: %s", got)
	}
	if got := refs(app.QueueFilter{Reference: *closed.Reference}); got != *closed.Reference {
		t.Errorf("by reference, closed: %s", got)
	}
	if got := refs(app.QueueFilter{Tenant: &b.id}); got != *code.Reference {
		t.Errorf("by account: %s", got)
	}
	if got := refs(app.QueueFilter{Kind: domain.KindSenderID}); got != *sender.Reference {
		t.Errorf("by kind: %s", got)
	}
	if _, err := h.svc.StartSourcing(ctx, st, code.ID, "AIRTEL_KE"); err != nil {
		t.Fatal(err)
	}
	if got := refs(app.QueueFilter{Network: "AIRTEL_KE", State: domain.StateSourcingOptions}); got != *code.Reference {
		t.Errorf("by network and state: %s", got)
	}
	if got := refs(app.QueueFilter{State: domain.StateSubmitted}); got != *sender.Reference+","+*code.Reference {
		t.Errorf("by state (Safaricom still submitted): %s", got)
	}
	for name, f := range map[string]app.QueueFilter{
		"a bad reference": {Reference: "APP-1"}, "an unknown kind": {Kind: "pager"}, "an unknown state": {State: "pending"},
	} {
		if _, err := h.svc.Queue(ctx, st, f); codeOf(err) != problem.VAL4000 {
			t.Errorf("%s: %v", name, err)
		}
	}
}
