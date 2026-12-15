package domain_test

import (
	"slices"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// TestPreview (task 11.8): a preview's api_call lists its branches, in
// order, then its on_error, for the handset to pick; the pick follows
// the branch or the failure; a gated node is a placeholder in a draft.
func TestPreview(t *testing.T) {
	g := sample()
	n := g.Nodes["balance"]
	choices := domain.PreviewChoices(n)
	want := []domain.PreviewChoice{{Input: "1", Branch: "ok"}, {Input: "2", Branch: "retry"}, {Input: "3", Branch: domain.PreviewOnError}}
	if !slices.Equal(choices, want) {
		t.Fatalf("choices %+v", choices)
	}
	if got := domain.PreviewCallScreen(n); got != "[preview] calls https://client.example.com/balance\n1. ok\n2. retry\n3. on_error" {
		t.Fatalf("screen %q", got)
	}
	for _, c := range []struct {
		input  string
		branch string
		ok     bool
		valid  bool
	}{
		{"1", "ok", true, true},
		{"2", "retry", true, true},
		{"3", "", false, true},
		{"4", "", false, false},
		{"", "", false, false},
		{"ok", "", false, false},
	} {
		branch, ok, valid := domain.PreviewPick(n, c.input)
		if branch != c.branch || ok != c.ok || valid != c.valid {
			t.Errorf("%q: %q %v %v", c.input, branch, ok, valid)
		}
	}
	noErr := n
	noErr.OnError = ""
	if got := domain.PreviewChoices(noErr); len(got) != 2 {
		t.Fatalf("no on_error: %+v", got)
	}

	gated := edit(setNode("pay", domain.Node{Kind: domain.NodeCheckout, Next: "done", Text: "Pay"}))
	if out, err := domain.Enter(gated, "pay"); err != nil || out != (domain.Outcome{Kind: domain.OutGated, Node: "pay"}) {
		t.Fatalf("a checkout node: %+v, %v", out, err)
	}
	if got := domain.Placeholder(gated.Nodes["pay"]); got != "[preview] checkout isn't available yet" {
		t.Fatalf("%q", got)
	}
	if got := domain.Placeholder(g.Nodes["agent"]); got != "[preview] forwards to https://client.example.com/ussd" {
		t.Fatalf("%q", got)
	}
}
