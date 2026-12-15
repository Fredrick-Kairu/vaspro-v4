package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// limits are KE's screen lengths, and a URL check that refuses anything
// but https://client.example.com/... (the app layer passes egress's).
var limits = domain.Limits{ScreenChars: 182, ScreenCharsUCS2: 80, CheckURL: func(u string) error {
	if !strings.HasPrefix(u, "https://client.example.com/") {
		return errors.New("https only")
	}
	return nil
}}

func i64(v int64) *int64 { return &v }

// sample is a menu using every node kind that runs today.
func sample() domain.Graph {
	return domain.Graph{Start: "main", Nodes: map[string]domain.Node{
		"main": {Kind: domain.NodeMenu, Text: "Welcome", Options: []domain.Option{
			{Label: "Balance", Next: "balance"}, {Label: "Top up", Next: "amount"}, {Label: "Agent", Next: "agent"}}},
		"amount": {Kind: domain.NodeInput, Text: "Amount?", Next: "confirm", Error: "Enter 10 to 1000",
			Validation: &domain.Validation{Type: "number", MaxLen: 4, Min: i64(10), Max: i64(1000)}},
		"confirm": {Kind: domain.NodeEnd, Text: "Thank you"},
		"balance": {Kind: domain.NodeAPICall, URL: "https://client.example.com/balance",
			Branches: map[string]string{"ok": "done", "retry": "main"}, OnError: "sorry"},
		"done":  {Kind: domain.NodeEnd},
		"sorry": {Kind: domain.NodeEnd, Text: "Try later"},
		"agent": {Kind: domain.NodeForward, URL: "https://client.example.com/ussd", FailoverURL: "https://client.example.com/backup"},
	}}
}

func edit(fn func(g *domain.Graph)) domain.Graph {
	g := sample()
	fn(&g)
	return g
}

func setNode(id string, n domain.Node) func(*domain.Graph) {
	return func(g *domain.Graph) { g.Nodes[id] = n }
}

func change(id string, fn func(n *domain.Node)) func(*domain.Graph) {
	return func(g *domain.Graph) { n := g.Nodes[id]; fn(&n); g.Nodes[id] = n }
}

func wantProblem(t *testing.T, err error, node, reason string) {
	t.Helper()
	var ge *domain.GraphError
	if !errors.As(err, &ge) {
		t.Fatalf("%v, want a GraphError naming %q: %q", err, node, reason)
	}
	for _, p := range ge.Problems {
		if p.Node == node && strings.Contains(p.Reason, reason) {
			return
		}
	}
	t.Fatalf("problems %+v, want %q: %q", ge.Problems, node, reason)
}

func TestParseGraph(t *testing.T) {
	g, err := domain.ParseGraph([]byte(`{"start":"m","nodes":{"m":{"kind":"end","text":"Hi"}}}`))
	if err != nil || g.Start != "m" || g.Nodes["m"].Text != "Hi" {
		t.Fatalf("%+v, %v", g, err)
	}
	for name, raw := range map[string]string{
		"not JSON":              `{`,
		"an unknown field":      `{"start":"m","nodes":{"m":{"kind":"end","colour":"red"}}}`,
		"an unknown top field":  `{"start":"m","nodes":{},"x":1}`,
		"trailing data":         `{"start":"m","nodes":{}} {}`,
		"an array":              `[]`,
		"nodes not an object":   `{"start":"m","nodes":[]}`,
		"a misspelt kind field": `{"start":"m","nodes":{"m":{"knd":"end"}}}`,
	} {
		if _, err := domain.ParseGraph([]byte(raw)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// TestValidateDraft: what save refuses, each named on its node.
func TestValidateDraft(t *testing.T) {
	if err := domain.ValidateDraft(sample(), limits); err != nil {
		t.Fatalf("the sample: %v", err)
	}
	fits := strings.Repeat("a", 182)
	ucs2 := strings.Repeat("ж", 80)
	for _, ok := range []struct {
		name string
		g    domain.Graph
	}{
		{"an end at exactly 182 GSM-7", edit(change("confirm", func(n *domain.Node) { n.Text = fits }))},
		{"an end at exactly 80 UCS-2", edit(change("confirm", func(n *domain.Node) { n.Text = ucs2 }))},
		{"an extension character counts two: 91 of them", edit(change("confirm", func(n *domain.Node) { n.Text = strings.Repeat("€", 91) }))},
		{"a menu rendered at exactly 182", edit(change("main", func(n *domain.Node) {
			// "\n1. Balance\n2. Top up\n3. Agent" is 30.
			n.Text = strings.Repeat("a", 152)
		}))},
		{"an end with no screen", edit(change("confirm", func(n *domain.Node) { n.Text = "" }))},
		{"a checkout at save", edit(func(g *domain.Graph) {
			g.Nodes["pay"] = domain.Node{Kind: domain.NodeCheckout, Next: "confirm"}
		})},
		{"an unreachable node at save", edit(setNode("orphan", domain.Node{Kind: domain.NodeEnd, Text: "x"}))},
		{"an input with a pattern", edit(change("amount", func(n *domain.Node) {
			n.Validation = &domain.Validation{Type: "text", MaxLen: 10, Pattern: "[A-Z]+"}
		}))},
		{"nine options", edit(change("main", func(n *domain.Node) {
			for len(n.Options) < 9 {
				n.Options = append(n.Options, domain.Option{Label: "x", Next: "confirm"})
			}
		}))},
	} {
		if err := domain.ValidateDraft(ok.g, limits); err != nil {
			t.Errorf("%s: %v", ok.name, err)
		}
	}

	for _, bad := range []struct {
		name, node, reason string
		g                  domain.Graph
	}{
		{"no start", "", "start", edit(func(g *domain.Graph) { g.Start = "" })},
		{"a start that isn't a node", "", "start", edit(func(g *domain.Graph) { g.Start = "nowhere" })},
		{"no nodes", "", "nodes", domain.Graph{Start: "m"}},
		{"a bad node ID", "Main", "ID", edit(setNode("Main", domain.Node{Kind: domain.NodeEnd}))},
		{"an ID too long", strings.Repeat("a", 33), "ID", edit(setNode(strings.Repeat("a", 33), domain.Node{Kind: domain.NodeEnd}))},
		{"an unknown kind", "main", "kind", edit(change("main", func(n *domain.Node) { n.Kind = "ivr" }))},
		{"an end one over 182 GSM-7", "confirm", "screen", edit(change("confirm", func(n *domain.Node) { n.Text = fits + "a" }))},
		{"an end one over 80 UCS-2", "confirm", "screen", edit(change("confirm", func(n *domain.Node) { n.Text = ucs2 + "a" }))},
		{"92 extension characters", "confirm", "screen", edit(change("confirm", func(n *domain.Node) { n.Text = strings.Repeat("€", 92) }))},
		{"a menu rendered one over", "main", "screen", edit(change("main", func(n *domain.Node) { n.Text = strings.Repeat("a", 153) }))},
		{"a menu with no text", "main", "text", edit(change("main", func(n *domain.Node) { n.Text = "" }))},
		{"a menu with no options", "main", "option", edit(change("main", func(n *domain.Node) { n.Options = nil }))},
		{"ten options", "main", "option", edit(change("main", func(n *domain.Node) {
			for len(n.Options) < 10 {
				n.Options = append(n.Options, domain.Option{Label: "x", Next: "confirm"})
			}
		}))},
		{"an option with no label", "main", "label", edit(change("main", func(n *domain.Node) { n.Options[0].Label = "" }))},
		{"an option to nowhere", "main", "nowhere", edit(change("main", func(n *domain.Node) { n.Options[0].Next = "nowhere" }))},
		{"a menu with a URL", "main", "url", edit(change("main", func(n *domain.Node) { n.URL = "https://client.example.com/x" }))},
		{"an input with no prompt", "amount", "text", edit(change("amount", func(n *domain.Node) { n.Text = "" }))},
		{"an input with no error screen", "amount", "error", edit(change("amount", func(n *domain.Node) { n.Error = "" }))},
		{"an input's error screen too long", "amount", "screen", edit(change("amount", func(n *domain.Node) { n.Error = fits + "a" }))},
		{"an input with no next", "amount", "next", edit(change("amount", func(n *domain.Node) { n.Next = "" }))},
		{"an input to nowhere", "amount", "nowhere", edit(change("amount", func(n *domain.Node) { n.Next = "nowhere" }))},
		{"an input with no validation", "amount", "validation", edit(change("amount", func(n *domain.Node) { n.Validation = nil }))},
		{"an unknown input type", "amount", "type", edit(change("amount", func(n *domain.Node) { n.Validation.Type = "email" }))},
		{"no max_len", "amount", "max_len", edit(change("amount", func(n *domain.Node) { n.Validation.MaxLen = 0 }))},
		{"max_len over 160", "amount", "max_len", edit(change("amount", func(n *domain.Node) { n.Validation.MaxLen = 161 }))},
		{"min_len over max_len", "amount", "min_len", edit(change("amount", func(n *domain.Node) { n.Validation.MinLen = 5 }))},
		{"a negative min_len", "amount", "min_len", edit(change("amount", func(n *domain.Node) { n.Validation.MinLen = -1 }))},
		{"min over max", "amount", "min", edit(change("amount", func(n *domain.Node) { n.Validation.Min = i64(2000) }))},
		{"a range on text", "amount", "number", edit(change("amount", func(n *domain.Node) { n.Validation.Type = "text" }))},
		{"a pattern that doesn't compile", "amount", "pattern", edit(change("amount", func(n *domain.Node) {
			n.Validation = &domain.Validation{Type: "text", MaxLen: 10, Pattern: "("}
		}))},
		{"a pattern too long", "amount", "pattern", edit(change("amount", func(n *domain.Node) {
			n.Validation = &domain.Validation{Type: "text", MaxLen: 10, Pattern: strings.Repeat("a", 201)}
		}))},
		{"an api_call with no URL", "balance", "url", edit(change("balance", func(n *domain.Node) { n.URL = "" }))},
		{"an api_call to a refused URL", "balance", "https only", edit(change("balance", func(n *domain.Node) { n.URL = "http://10.0.0.1/x" }))},
		{"an api_call with no branches", "balance", "branch", edit(change("balance", func(n *domain.Node) { n.Branches = nil }))},
		{"a bad branch key", "balance", "branch", edit(change("balance", func(n *domain.Node) { n.Branches = map[string]string{"OK!": "done"} }))},
		{"a branch to nowhere", "balance", "nowhere", edit(change("balance", func(n *domain.Node) { n.Branches["ok"] = "nowhere" }))},
		{"on_error to nowhere", "balance", "nowhere", edit(change("balance", func(n *domain.Node) { n.OnError = "nowhere" }))},
		{"a forward with no URL", "agent", "url", edit(change("agent", func(n *domain.Node) { n.URL = "" }))},
		{"a forward to a refused URL", "agent", "https only", edit(change("agent", func(n *domain.Node) { n.URL = "http://localhost/x" }))},
		{"a refused failover", "agent", "https only", edit(change("agent", func(n *domain.Node) { n.FailoverURL = "http://localhost/x" }))},
		{"a forward with a next", "agent", "next", edit(change("agent", func(n *domain.Node) { n.Next = "main" }))},
		{"an end with a next", "confirm", "next", edit(change("confirm", func(n *domain.Node) { n.Next = "main" }))},
		{"a checkout to nowhere", "pay", "nowhere", edit(setNode("pay", domain.Node{Kind: domain.NodeCheckout, Next: "nowhere"}))},
		{"a reward with config not an object", "gift", "config", edit(setNode("gift", domain.Node{Kind: domain.NodeReward, Next: "confirm", Config: []byte(`[1]`)}))},
		{"a screen with a control character", "confirm", "control", edit(change("confirm", func(n *domain.Node) { n.Text = "a\x00b" }))},
	} {
		t.Run(bad.name, func(t *testing.T) { wantProblem(t, domain.ValidateDraft(bad.g, limits), bad.node, bad.reason) })
	}

	t.Run("over 200 nodes", func(t *testing.T) {
		g := sample()
		for i := 0; len(g.Nodes) <= 200; i++ {
			g.Nodes["n"+strings.Repeat("x", i%30)+string(rune('a'+i/30))] = domain.Node{Kind: domain.NodeEnd}
		}
		wantProblem(t, domain.ValidateDraft(g, limits), "", "200")
	})
}

// TestValidatePublish: what save allows and publish refuses.
func TestValidatePublish(t *testing.T) {
	if err := domain.ValidatePublish(sample(), limits); err != nil {
		t.Fatalf("the sample: %v", err)
	}
	t.Run("everything save refuses", func(t *testing.T) {
		wantProblem(t, domain.ValidatePublish(edit(change("confirm", func(n *domain.Node) { n.Text = strings.Repeat("a", 183) })), limits), "confirm", "screen")
	})
	t.Run("an unreachable node", func(t *testing.T) {
		wantProblem(t, domain.ValidatePublish(edit(setNode("orphan", domain.Node{Kind: domain.NodeEnd})), limits), "orphan", "reach")
	})
	t.Run("reachable only through on_error", func(t *testing.T) {
		if err := domain.ValidatePublish(sample(), limits); err != nil { // sorry is on_error's
			t.Fatal(err)
		}
	})
	for _, kind := range []domain.NodeKind{domain.NodeCheckout, domain.NodeSurveyQuestion, domain.NodeReward} {
		t.Run(string(kind)+" isn't available yet", func(t *testing.T) {
			g := edit(func(g *domain.Graph) {
				g.Nodes["later"] = domain.Node{Kind: kind, Next: "confirm"}
				g.Nodes["main"].Options[0].Next = "later"
			})
			err := domain.ValidatePublish(g, limits)
			if !errors.Is(err, domain.ErrUnavailableNode) {
				t.Fatalf("%v, want ErrUnavailableNode", err)
			}
			wantProblem(t, err, "later", "not available")
		})
	}
	for _, target := range []string{"balance", "agent"} {
		t.Run("an api_call's branch to an outbound node: "+target, func(t *testing.T) {
			g := edit(change("balance", func(n *domain.Node) { n.Branches["again"] = target }))
			wantProblem(t, domain.ValidatePublish(g, limits), "balance", "outbound")
		})
		t.Run("an api_call's on_error to an outbound node: "+target, func(t *testing.T) {
			g := edit(change("balance", func(n *domain.Node) { n.OnError = target }))
			wantProblem(t, domain.ValidatePublish(g, limits), "balance", "outbound")
		})
	}
}

func screen(node, text string, cont bool) domain.Outcome {
	return domain.Outcome{Kind: domain.OutScreen, Node: node, Screen: text, Continue: cont}
}

// TestRun: entering each kind, the user's answers, and an api_call's
// branches and failure.
func TestRun(t *testing.T) {
	g := sample()
	mainScreen := "Welcome\n1. Balance\n2. Top up\n3. Agent"
	for _, c := range []struct {
		name string
		got  func() (domain.Outcome, error)
		want domain.Outcome
	}{
		{"entering a menu shows it", func() (domain.Outcome, error) { return domain.Enter(g, "main") }, screen("main", mainScreen, true)},
		{"entering an input prompts", func() (domain.Outcome, error) { return domain.Enter(g, "amount") }, screen("amount", "Amount?", true)},
		{"entering an end ends", func() (domain.Outcome, error) { return domain.Enter(g, "confirm") }, screen("confirm", "Thank you", false)},
		{"entering an api_call calls", func() (domain.Outcome, error) { return domain.Enter(g, "balance") }, domain.Outcome{Kind: domain.OutCall, Node: "balance"}},
		{"entering a forward forwards", func() (domain.Outcome, error) { return domain.Enter(g, "agent") }, domain.Outcome{Kind: domain.OutForward, Node: "agent"}},
		{"a menu choice goes on", func() (domain.Outcome, error) { return domain.Answer(g, "main", "2") }, screen("amount", "Amount?", true)},
		{"a menu choice may call", func() (domain.Outcome, error) { return domain.Answer(g, "main", "1") }, domain.Outcome{Kind: domain.OutCall, Node: "balance"}},
		{"a choice not offered shows the menu again", func() (domain.Outcome, error) { return domain.Answer(g, "main", "4") }, screen("main", mainScreen, true)},
		{"a choice of zero", func() (domain.Outcome, error) { return domain.Answer(g, "main", "0") }, screen("main", mainScreen, true)},
		{"a choice with a space", func() (domain.Outcome, error) { return domain.Answer(g, "main", " 1") }, screen("main", mainScreen, true)},
		{"an empty choice", func() (domain.Outcome, error) { return domain.Answer(g, "main", "") }, screen("main", mainScreen, true)},
		{"a valid input is kept and goes on", func() (domain.Outcome, error) { return domain.Answer(g, "amount", "500") },
			domain.Outcome{Kind: domain.OutScreen, Node: "confirm", Screen: "Thank you", Input: "500"}},
		{"the range's low end", func() (domain.Outcome, error) { return domain.Answer(g, "amount", "10") },
			domain.Outcome{Kind: domain.OutScreen, Node: "confirm", Screen: "Thank you", Input: "10"}},
		{"the range's high end", func() (domain.Outcome, error) { return domain.Answer(g, "amount", "1000") },
			domain.Outcome{Kind: domain.OutScreen, Node: "confirm", Screen: "Thank you", Input: "1000"}},
		{"below the range", func() (domain.Outcome, error) { return domain.Answer(g, "amount", "9") }, screen("amount", "Enter 10 to 1000", true)},
		{"above the range", func() (domain.Outcome, error) { return domain.Answer(g, "amount", "1001") }, screen("amount", "Enter 10 to 1000", true)},
		{"not a number", func() (domain.Outcome, error) { return domain.Answer(g, "amount", "1e3") }, screen("amount", "Enter 10 to 1000", true)},
		{"too long", func() (domain.Outcome, error) { return domain.Answer(g, "amount", "00500") }, screen("amount", "Enter 10 to 1000", true)},
		{"the user's reply to an api_call's screen calls again", func() (domain.Outcome, error) { return domain.Answer(g, "balance", "1") },
			domain.Outcome{Kind: domain.OutCall, Node: "balance", Input: "1"}},
		{"a branch goes on", func() (domain.Outcome, error) { return domain.AfterCall(g, "balance", "retry", true) }, screen("main", mainScreen, true)},
		{"a branch to an end ends", func() (domain.Outcome, error) { return domain.AfterCall(g, "balance", "ok", true) }, screen("done", "", false)},
		{"a failure goes to on_error", func() (domain.Outcome, error) { return domain.AfterCall(g, "balance", "", false) }, screen("sorry", "Try later", false)},
		{"an undeclared branch is a failure", func() (domain.Outcome, error) { return domain.AfterCall(g, "balance", "nope", true) }, screen("sorry", "Try later", false)},
		{"a failure goes to on_error even naming a declared branch", func() (domain.Outcome, error) { return domain.AfterCall(g, "balance", "ok", false) }, screen("sorry", "Try later", false)},
	} {
		got, err := c.got()
		if err != nil || got != c.want {
			t.Errorf("%s: %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}

	t.Run("input validation by type", func(t *testing.T) {
		for _, c := range []struct {
			v      domain.Validation
			in     string
			passes bool
		}{
			{domain.Validation{Type: "digits", MaxLen: 4}, "0123", true},
			{domain.Validation{Type: "digits", MaxLen: 4}, "12a", false},
			{domain.Validation{Type: "digits", MaxLen: 4}, "", false},
			{domain.Validation{Type: "digits", MaxLen: 4, MinLen: 4}, "123", false},
			{domain.Validation{Type: "digits", MaxLen: 4}, "12345", false},
			{domain.Validation{Type: "text", MaxLen: 5}, "héllo", true},
			{domain.Validation{Type: "text", MaxLen: 4}, "héllo", false},
			{domain.Validation{Type: "text", MaxLen: 10}, "", true},
			{domain.Validation{Type: "text", MaxLen: 10, MinLen: 1}, "", false},
			{domain.Validation{Type: "text", MaxLen: 10, Pattern: "[A-Z]{2}[0-9]+"}, "KE42", true},
			{domain.Validation{Type: "text", MaxLen: 10, Pattern: "[A-Z]{2}[0-9]+"}, "xKE42", false},
			{domain.Validation{Type: "text", MaxLen: 10, Pattern: "[A-Z]{2}[0-9]+"}, "KE42x", false},
			{domain.Validation{Type: "text", MaxLen: 10, Pattern: "a|b"}, "ab", false},
			{domain.Validation{Type: "number", MaxLen: 5}, "-12", true},
			{domain.Validation{Type: "number", MaxLen: 5}, "+12", false},
			{domain.Validation{Type: "number", MaxLen: 5}, "1.5", false},
			{domain.Validation{Type: "number", MaxLen: 5, Min: i64(0)}, "-1", false},
			{domain.Validation{Type: "number", MaxLen: 30}, "99999999999999999999", false},
		} {
			v := c.v
			g := domain.Graph{Start: "q", Nodes: map[string]domain.Node{
				"q":   {Kind: domain.NodeInput, Text: "?", Error: "no", Next: "end", Validation: &v},
				"end": {Kind: domain.NodeEnd, Text: "ok"},
			}}
			got, err := domain.Answer(g, "q", c.in)
			if err != nil || (got.Node == "end") != c.passes {
				t.Errorf("%+v with %q: %+v, %v; want passes %v", c.v, c.in, got, err, c.passes)
			}
		}
	})

	t.Run("a failure with no on_error", func(t *testing.T) {
		g := edit(change("balance", func(n *domain.Node) { n.OnError = "" }))
		if _, err := domain.AfterCall(g, "balance", "", false); !errors.Is(err, domain.ErrNoOnError) {
			t.Fatalf("%v, want ErrNoOnError", err)
		}
		if _, err := domain.AfterCall(g, "balance", "nope", true); !errors.Is(err, domain.ErrNoOnError) {
			t.Fatalf("undeclared: %v, want ErrNoOnError", err)
		}
	})
	t.Run("nodes a published graph can't run", func(t *testing.T) {
		g := edit(setNode("pay", domain.Node{Kind: domain.NodeCheckout, Next: "confirm"}))
		for name, run := range map[string]func() (domain.Outcome, error){
			"a missing node": func() (domain.Outcome, error) { return domain.Enter(g, "nowhere") },
			// Entering a checkout is a placeholder since 11.8 (TestPreview).
			"an answer at a checkout": func() (domain.Outcome, error) { return domain.Answer(g, "pay", "1") },
			"an answer at an end":     func() (domain.Outcome, error) { return domain.Answer(g, "confirm", "1") },
			"an answer at a forward":  func() (domain.Outcome, error) { return domain.Answer(g, "agent", "1") },
			"after a call at a menu":  func() (domain.Outcome, error) { return domain.AfterCall(g, "main", "ok", true) },
			"an answer at a missing":  func() (domain.Outcome, error) { return domain.Answer(g, "nowhere", "1") },
		} {
			if _, err := run(); !errors.Is(err, domain.ErrBadNode) {
				t.Errorf("%s: %v, want ErrBadNode", name, err)
			}
		}
	})
}
