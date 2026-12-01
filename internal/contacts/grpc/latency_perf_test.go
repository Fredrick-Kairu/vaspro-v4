//go:build integration && perf

package grpc_test

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	contactsv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/contacts/v1"
)

// Timing checks run alone with `make test-perf` (24 Nov), never inside
// make check, where other packages' load skews them.

// TestCheckConsent_Latency is the phase's exit-gate check: 10,000
// numbers answered with p95 under 200ms (data model §10, OQ-26), in an
// account with 200,000 recorded consents and 20,000 suppressions.
func TestCheckConsent_Latency(t *testing.T) {
	if testing.Short() {
		t.Skip("200,000 consents")
	}
	ctx := context.Background()
	h := newHarness(t)
	_, tenant := h.manager()
	// Numbers under country code 999, which no country has.
	if _, err := h.super.Exec(ctx, `
		INSERT INTO consents (tenant_id, phone_e164, channel, purpose, status, actor, source, recorded_by, recorded_at)
		SELECT $1, '+999' || lpad(i::text, 9, '0'), 'sms', p,
		       CASE WHEN i % 3 = 0 THEN 'withdrawn' ELSE 'granted' END, 'client', 'api', gen_random_uuid(), now()
		FROM generate_series(1, 100000) i, unnest(ARRAY['transactional', 'promotional']::contacts.purpose[]) p`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := h.super.Exec(ctx, `
		INSERT INTO suppressions (tenant_id, phone_e164, channel, reason, created_by)
		SELECT $1, '+999' || lpad((i * 5)::text, 9, '0'), CASE WHEN i % 2 = 0 THEN NULL ELSE 'sms'::contacts.channel END, 'other', gen_random_uuid()
		FROM generate_series(1, 20000) i`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := h.super.Exec(ctx, `ANALYZE consents; ANALYZE suppressions`); err != nil {
		t.Fatal(err)
	}
	numbers := make([]string, 10000)
	for i := range numbers {
		numbers[i] = fmt.Sprintf("+999%09d", i*7+1) // spread over the consents
	}
	req := &contactsv1.CheckConsentRequest{TenantId: tenant.String(), Channel: "sms", Purpose: "promotional", Numbers: numbers}
	for range 3 { // warm up
		if _, err := h.client.CheckConsent(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	var took []time.Duration
	var res *contactsv1.CheckConsentResponse
	for range 50 {
		start := time.Now()
		var err error
		res, err = h.client.CheckConsent(ctx, req)
		took = append(took, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	p50, p95 := took[24], took[47]
	reasons := map[string]int{}
	for _, a := range res.GetAnswers() {
		reasons[a.GetReason()]++
	}
	t.Logf("10,000 numbers over gRPC, 50 calls: p50 %v, p95 %v, max %v; answers %v", p50, p95, took[49], reasons)
	if reasons[""] == 0 || reasons["opted_out"] == 0 || reasons["suppressed"] == 0 {
		t.Fatalf("the data didn't reach every outcome: %v", reasons)
	}
	if p95 > 200*time.Millisecond {
		t.Fatalf("p95 %v, over 200ms", p95)
	}
}
