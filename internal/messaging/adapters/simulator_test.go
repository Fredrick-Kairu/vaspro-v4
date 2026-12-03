package adapters_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

func keSandbox(t *testing.T) *packs.Sandbox {
	t.Helper()
	s, err := packs.LoadSandbox("../../../packs/sandbox.schema.json", "../../../packs/ke/sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// describeReports is a script as "type@seconds value", in order.
func describeReports(rs []adapters.SandboxReport, from time.Time) string {
	var out []string
	for _, r := range rs {
		out = append(out, fmt.Sprintf("%d@%ds %s", r.Type, int(r.Due.Sub(from).Seconds()), r.Value))
	}
	return strings.Join(out, "; ")
}

func TestSimulator_ScriptsEachOutcome(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	var got []adapters.SandboxReport
	sim := adapters.NewSimulator(keSandbox(t), clock.NewFake(now), func(_ context.Context, rs []adapters.SandboxReport) error {
		got = append(got, rs...)
		return nil
	})
	c, _ := domain.NewCorrelator(100000000000042)
	for number, want := range map[string]string{
		"+254700000001": "8@1s ACK/; 1@2s id:18ecc70aa83aa000 sub:001 dlvrd:001 stat:DELIVRD err:000",
		"+254700000050": "8@1s ACK/; 2@2s id:18ecc70aa83aa000 sub:001 dlvrd:000 stat:UNDELIV err:001",
		"+254700000060": "8@1s ACK/; 2@2s id:18ecc70aa83aa000 sub:001 dlvrd:000 stat:UNDELIV err:002",
		"+254700000070": "16@1s id:18ecc70aa83aa000 sub:001 dlvrd:000 stat:REJECTD err:088",
		"+254700000080": "8@1s ACK/; 1@60s id:18ecc70aa83aa000 sub:001 dlvrd:001 stat:DELIVRD err:000",
		"+254700000090": "",
	} {
		got = nil
		q, err := sim.HandOffQuick(context.Background(), adapters.QuickHandOff{Correlator: c, Recipient: number, Sandbox: true})
		if err != nil || q != adapters.QueueSandbox {
			t.Fatalf("%s: %s %v", number, q, err)
		}
		if d := describeReports(got, now); d != want {
			t.Errorf("%s:\n got  %s\n want %s", number, d, want)
		}
		for _, r := range got {
			if r.Correlator != c {
				t.Errorf("%s: a report for %s", number, r.Correlator)
			}
		}
	}

	t.Run("a hand-off again gets reports of its own", func(t *testing.T) {
		clk := clock.NewFake(now)
		var reports []adapters.SandboxReport
		again := adapters.NewSimulator(keSandbox(t), clk, func(_ context.Context, rs []adapters.SandboxReport) error {
			reports = append(reports, rs...)
			return nil
		})
		h := adapters.QuickHandOff{Correlator: c, Recipient: "+254700000070", Sandbox: true}
		_, _ = again.HandOffQuick(context.Background(), h)
		clk.Advance(time.Minute)
		_, _ = again.HandOffQuick(context.Background(), h)
		if len(reports) != 2 || reports[0].Value == reports[1].Value {
			t.Fatalf("%+v", reports)
		}
	})

	t.Run("a batch scripts every item", func(t *testing.T) {
		got = nil
		c2, _ := domain.NewCorrelator(100000000000043)
		n, err := sim.HandOffBatch(context.Background(), 9_000_000_001, []adapters.BatchItem{
			{Correlator: c, Recipient: "+254700000001", Sandbox: true},
			{Correlator: c2, Recipient: "+254700000070", Sandbox: true},
		})
		if err != nil || n != 2 || len(got) != 3 {
			t.Fatalf("%d %v %+v", n, err, got)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		got = nil
		if _, err := sim.HandOffQuick(context.Background(), adapters.QuickHandOff{Correlator: c, Recipient: "+254712000001", Sandbox: true}); !errors.Is(err, adapters.ErrInvalidHandOff) {
			t.Errorf("a number that isn't reserved: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("refusals scheduled %d reports", len(got))
		}
	})
	t.Run("a scheduling error is the hand-off's", func(t *testing.T) {
		failing := adapters.NewSimulator(keSandbox(t), clock.NewFake(now), func(context.Context, []adapters.SandboxReport) error { return errors.New("down") })
		if _, err := failing.HandOffQuick(context.Background(), adapters.QuickHandOff{Correlator: c, Recipient: "+254700000001", Sandbox: true}); err == nil {
			t.Fatal("no error")
		}
	})
}

// TestSimulator_RefusesLiveMessages is the sandbox side of the SMS
// engine's environment split (task 8.2a): a live message, alone or in a
// batch, is refused and nothing is scheduled.
func TestSimulator_RefusesLiveMessages(t *testing.T) {
	scheduled := 0
	sim := adapters.NewSimulator(keSandbox(t), clock.NewFake(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)), func(_ context.Context, rs []adapters.SandboxReport) error {
		scheduled += len(rs)
		return nil
	})
	c, _ := domain.NewCorrelator(100000000000042)
	if _, err := sim.HandOffQuick(context.Background(), adapters.QuickHandOff{Correlator: c, Recipient: "+254700000001"}); !errors.Is(err, adapters.ErrWrongEnvironment) || !errors.Is(err, environment.ErrWrong) {
		t.Errorf("a live message: %v", err)
	}
	if _, err := sim.HandOffBatch(context.Background(), 1, []adapters.BatchItem{{Correlator: c, Recipient: "+254700000001", Sandbox: true}, {Correlator: c, Recipient: "+254700000002"}}); !errors.Is(err, adapters.ErrWrongEnvironment) || !errors.Is(err, environment.ErrWrong) {
		t.Errorf("a batch with a live message: %v", err)
	}
	if scheduled != 0 {
		t.Fatalf("refusals scheduled %d reports", scheduled)
	}
}
