package adapters_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
)

// recordingEngine records what reached it.
type recordingEngine struct {
	quick []adapters.QuickHandOff
	batch [][]adapters.BatchItem
}

func (r *recordingEngine) HandOffQuick(_ context.Context, h adapters.QuickHandOff) (adapters.QueueName, error) {
	r.quick = append(r.quick, h)
	return adapters.QueueName("VASPRO_QUICK"), nil
}

func (r *recordingEngine) HandOffBatch(_ context.Context, _ int64, items []adapters.BatchItem) (int, error) {
	r.batch = append(r.batch, items)
	return len(items), nil
}

// Reserved, never-assigned test numbers, not real subscribers.
const (
	listed   = "254700000001"
	unlisted = "254700000002"
)

func allowlisted(t *testing.T, next adapters.SMSEngine) *adapters.Allowlisted {
	t.Helper()
	numbers, err := adapters.ParseAllowlist(" +" + listed + ", 254700000003 ")
	if err != nil {
		t.Fatal(err)
	}
	a, err := adapters.NewAllowlisted(next, numbers)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAllowlisted_QuickPassesAListedNumber(t *testing.T) {
	rec := &recordingEngine{}
	q, err := allowlisted(t, rec).HandOffQuick(context.Background(), adapters.QuickHandOff{Recipient: listed})
	if err != nil || q != "VASPRO_QUICK" {
		t.Fatalf("HandOffQuick = %q, %v", q, err)
	}
	if len(rec.quick) != 1 {
		t.Fatalf("engine got %d messages, want 1", len(rec.quick))
	}
}

func TestAllowlisted_QuickRefusesAnUnlistedNumber(t *testing.T) {
	rec := &recordingEngine{}
	_, err := allowlisted(t, rec).HandOffQuick(context.Background(), adapters.QuickHandOff{Recipient: unlisted})
	if !errors.Is(err, adapters.ErrNotAllowlisted) || !errors.Is(err, adapters.ErrInvalidHandOff) {
		t.Fatalf("err = %v, want ErrNotAllowlisted (an ErrInvalidHandOff)", err)
	}
	if strings.Contains(err.Error(), unlisted) {
		t.Errorf("the error names the number: %v", err)
	}
	if len(rec.quick) != 0 {
		t.Fatal("an unlisted number reached the engine")
	}
}

// A batch with one unlisted number is refused whole, before the engine.
func TestAllowlisted_BatchRefusedWhole(t *testing.T) {
	rec := &recordingEngine{}
	n, err := allowlisted(t, rec).HandOffBatch(context.Background(), 1,
		[]adapters.BatchItem{{Recipient: listed}, {Recipient: unlisted}})
	if n != 0 || !errors.Is(err, adapters.ErrNotAllowlisted) {
		t.Fatalf("HandOffBatch = %d, %v; want 0, ErrNotAllowlisted", n, err)
	}
	if len(rec.batch) != 0 {
		t.Fatal("a batch with an unlisted number reached the engine")
	}
}

func TestAllowlisted_BatchOfListedNumbers(t *testing.T) {
	rec := &recordingEngine{}
	n, err := allowlisted(t, rec).HandOffBatch(context.Background(), 1,
		[]adapters.BatchItem{{Recipient: listed}, {Recipient: "254700000003"}})
	if n != 2 || err != nil {
		t.Fatalf("HandOffBatch = %d, %v", n, err)
	}
	if len(rec.batch) != 1 {
		t.Fatalf("engine got %d batches, want 1", len(rec.batch))
	}
}

func TestParseAllowlist(t *testing.T) {
	got, err := adapters.ParseAllowlist("+254700000001,254700000003\n 254700000004")
	if err != nil || len(got) != 3 || got[0] != "254700000001" {
		t.Fatalf("ParseAllowlist = %q, %v", got, err)
	}
	for _, bad := range []string{"0700000001", "2547000000a1", "+", "254 700 000 001"} {
		if _, err := adapters.ParseAllowlist(bad); err == nil {
			t.Errorf("ParseAllowlist(%q) accepted it", bad)
		}
	}
	if got, err := adapters.ParseAllowlist("  "); err != nil || len(got) != 0 {
		t.Errorf("ParseAllowlist(blank) = %q, %v; want none", got, err)
	}
}

func TestNewAllowlisted_RefusesAnEmptyList(t *testing.T) {
	if _, err := adapters.NewAllowlisted(&recordingEngine{}, nil); err == nil {
		t.Fatal("an empty allowlist was accepted; it would refuse every message")
	}
}
