package domain_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

func span(from, to int) domain.Span { return domain.Span{From: from, To: to} }

// TestClaimSpan: a channel is one extension; a range is size extensions
// from a multiple of the size (task 11.6).
func TestClaimSpan(t *testing.T) {
	for _, c := range []struct {
		kind domain.Kind
		ext  int
		want domain.Span
	}{
		{domain.KindSharedChannel, 12, span(12, 12)},
		{domain.KindSharedChannel, 20, span(20, 20)},
		{domain.KindExtensionRange, 20, span(20, 29)},
		{domain.KindExtensionRange, 990, span(990, 999)},
	} {
		if got, err := domain.ClaimSpan(c.kind, c.ext, 10); err != nil || got != c.want {
			t.Errorf("%s at %d: %+v, %v; want %+v", c.kind, c.ext, got, err, c.want)
		}
	}
	for _, ext := range []int{21, 25, 29, 1} {
		if _, err := domain.ClaimSpan(domain.KindExtensionRange, ext, 10); !errors.Is(err, domain.ErrNotAligned) {
			t.Errorf("a range at %d: %v, want ErrNotAligned", ext, err)
		}
	}
	if _, err := domain.ClaimSpan(domain.KindDedicated, 12, 10); err == nil {
		t.Error("a dedicated code isn't claimed from the pool")
	}
}

// TestPool: free channels; ranges only where every extension of an
// aligned block is free and none is held, a v3 channel inside a block
// included; within the bounds; paged after an extension.
func TestPool(t *testing.T) {
	bounds := span(10, 59)
	// Held: a client's channel at 12, a range at 30-39, a v3 channel kept
	// for its owner at 47 (unaligned, inside the 40-49 block).
	held := []domain.Span{span(12, 12), span(30, 39), span(47, 47)}
	channels := domain.Pool(bounds, held, domain.KindSharedChannel, 10, 0, 100)
	if len(channels) != 50-1-10-1 || channels[0] != span(10, 10) || channels[1] != span(11, 11) || channels[2] != span(13, 13) {
		t.Fatalf("channels: %d, first %v", len(channels), channels[:3])
	}
	for _, c := range channels {
		if c.From == 12 || (c.From >= 30 && c.From <= 39) || c.From == 47 || c.From < 10 || c.From > 59 || c.To != c.From {
			t.Fatalf("%v offered", c)
		}
	}
	ranges := domain.Pool(bounds, held, domain.KindExtensionRange, 10, 0, 100)
	if !slices.Equal(ranges, []domain.Span{span(20, 29), span(50, 59)}) {
		t.Fatalf("ranges: %v; want 20-29 and 50-59 (10-19 has 12, 30-39 is taken, 40-49 has v3's 47)", ranges)
	}
	if got := domain.Pool(bounds, held, domain.KindSharedChannel, 10, 13, 3); !slices.Equal(got, []domain.Span{span(14, 14), span(15, 15), span(16, 16)}) {
		t.Fatalf("a page after 13: %v", got)
	}
	if got := domain.Pool(bounds, held, domain.KindExtensionRange, 10, 20, 5); !slices.Equal(got, []domain.Span{span(50, 59)}) {
		t.Fatalf("ranges after 20: %v", got)
	}
	// Bounds that don't start on a block: only whole blocks inside them.
	if got := domain.Pool(span(15, 44), nil, domain.KindExtensionRange, 10, 0, 10); !slices.Equal(got, []domain.Span{span(20, 29), span(30, 39)}) {
		t.Fatalf("ranges in 15-44: %v", got)
	}
	if got := domain.Pool(span(10, 12), []domain.Span{span(1, 100)}, domain.KindSharedChannel, 10, 0, 10); len(got) != 0 {
		t.Fatalf("everything held: %v", got)
	}
	if got := domain.Pool(bounds, nil, domain.KindDedicated, 10, 0, 10); len(got) != 0 {
		t.Fatalf("a dedicated pool: %v", got)
	}
}

// TestNormaliseCode: a dedicated code's label, as staff typed it, read
// as dialled; anything else refused, never guessed.
func TestNormaliseCode(t *testing.T) {
	for in, want := range map[string]string{
		"*483*55#":  "*483*55#",
		"483*55":    "*483*55#",
		"*483*55":   "*483*55#",
		"483*55#":   "*483*55#",
		"*483#":     "*483#",
		"483":       "*483#",
		"*100*2*3#": "*100*2*3#",
	} {
		if got, ok := domain.NormaliseCode(in); !ok || got != want {
			t.Errorf("%q: %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "*1*2*3#", "*#", "#", "**483#", "*483**55#", "*483*#", "483 55", "*483*55# ", "*48a#", "4", "*12345678901234567890123456789*1#", "*1234567890*1234567890*1234567890#", "*483*55##"} {
		if got, ok := domain.NormaliseCode(bad); ok {
			t.Errorf("%q read as %q", bad, got)
		}
	}
}

// TestReclaimAllowed: during the cool-off only the previous owner; after
// it anyone; no cool-off, anyone at once.
func TestReclaimAllowed(t *testing.T) {
	owner, other := uuid.New(), uuid.New()
	released := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name   string
		tenant uuid.UUID
		at     time.Time
		days   int
		want   bool
	}{
		{"the owner, at once", owner, released, 30, true},
		{"another, at once", other, released, 30, false},
		{"another, a second before the end", other, released.Add(30*24*time.Hour - time.Second), 30, false},
		{"another, at the end", other, released.Add(30 * 24 * time.Hour), 30, true},
		{"the owner, after it", owner, released.Add(31 * 24 * time.Hour), 30, true},
		{"another, no cool-off", other, released, 0, true},
	} {
		if got := domain.ReclaimAllowed(owner, c.tenant, released, c.at, c.days); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
