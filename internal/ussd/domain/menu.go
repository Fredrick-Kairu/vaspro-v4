package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/gsm7"
)

// NodeKind is a menu node's kind (data model §14, task 11.4).
type NodeKind string

// The node kinds. Checkout, survey question and reward are defined, and
// refused at publish until their services exist (Phases 13, 14, later).
const (
	NodeMenu           NodeKind = "menu"
	NodeInput          NodeKind = "input"
	NodeAPICall        NodeKind = "api_call"
	NodeForward        NodeKind = "forward"
	NodeEnd            NodeKind = "end"
	NodeCheckout       NodeKind = "checkout"
	NodeSurveyQuestion NodeKind = "survey_question"
	NodeReward         NodeKind = "reward"
)

// Graph is a menu version's nodes.
type Graph struct {
	Start string          `json:"start"`
	Nodes map[string]Node `json:"nodes"`
}

// Node is one node.
type Node struct {
	Kind        NodeKind          `json:"kind"`
	Text        string            `json:"text,omitempty"`
	Options     []Option          `json:"options,omitempty"`
	Next        string            `json:"next,omitempty"`
	Validation  *Validation       `json:"validation,omitempty"`
	Error       string            `json:"error,omitempty"`
	URL         string            `json:"url,omitempty"`
	FailoverURL string            `json:"failover_url,omitempty"`
	Branches    map[string]string `json:"branches,omitempty"`
	OnError     string            `json:"on_error,omitempty"`
	Config      json.RawMessage   `json:"config,omitempty"`
}

// Option is a menu's numbered option.
type Option struct {
	Label string `json:"label"`
	Next  string `json:"next"`
}

// Validation is an input's rules.
type Validation struct {
	Type    string `json:"type"`
	MinLen  int    `json:"min_len,omitempty"`
	MaxLen  int    `json:"max_len"`
	Pattern string `json:"pattern,omitempty"`
	Min     *int64 `json:"min,omitempty"`
	Max     *int64 `json:"max,omitempty"`
}

// Limits are what a graph is checked against.
type Limits struct {
	ScreenChars     int
	ScreenCharsUCS2 int
	CheckURL        func(string) error
}

// GraphProblem is one thing wrong with a graph.
type GraphProblem struct{ Node, Field, Reason string }

// GraphError lists everything wrong with a graph.
type GraphError struct{ Problems []GraphProblem }

func (e *GraphError) Error() string {
	if len(e.Problems) == 0 {
		return "ussd: the menu isn't valid"
	}
	p := e.Problems[0]
	return fmt.Sprintf("ussd: the menu isn't valid: node %q %s: %s (and %d more)", p.Node, p.Field, p.Reason, len(e.Problems)-1)
}

// Is makes a GraphError naming a node kind not available yet
// ErrUnavailableNode, so publish can refuse it as VAL-4037.
func (e *GraphError) Is(target error) bool { return target == ErrUnavailableNode && e.unavailable() }

func (e *GraphError) unavailable() bool {
	for _, p := range e.Problems {
		if p.Field == "kind" && strings.HasPrefix(p.Reason, notAvailable) {
			return true
		}
	}
	return false
}

var (
	// ErrUnavailableNode: publish refused, a node kind isn't available yet.
	ErrUnavailableNode = errors.New("ussd: a node kind isn't available yet")
	// ErrNoOnError: an api_call failed and has no on_error node: the
	// default message.
	ErrNoOnError = errors.New("ussd: the api_call failed and has no on_error node")
	// ErrBadNode: a node a published graph can't run (a bug or a corrupt
	// version).
	ErrBadNode = errors.New("ussd: a node the menu can't run")
)

// The graph's limits (data model §14).
const (
	MaxNodes      = 200
	MaxOptions    = 9
	MaxInputLen   = 160
	MaxPattern    = 200
	MaxBranches   = 20
	notAvailable  = "not available yet"
	outboundLater = "leads to an outbound node (api_call or forward): a step makes one call"
)

var (
	nodeID    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	branchKey = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	integer   = regexp.MustCompile(`^-?[0-9]+$`)
	digits    = regexp.MustCompile(`^[0-9]*$`)
)

// fields are the node fields each kind uses; any other set is refused.
var fields = map[NodeKind][]string{
	NodeMenu:           {"text", "options"},
	NodeInput:          {"text", "next", "validation", "error"},
	NodeAPICall:        {"url", "branches", "on_error"},
	NodeForward:        {"url", "failover_url"},
	NodeEnd:            {"text"},
	NodeCheckout:       {"next", "config", "text"},
	NodeSurveyQuestion: {"next", "config", "text"},
	NodeReward:         {"next", "config", "text"},
}

// available are the kinds a published version may use today.
var available = map[NodeKind]bool{NodeMenu: true, NodeInput: true, NodeAPICall: true, NodeForward: true, NodeEnd: true}

// ParseGraph reads a graph strictly: no unknown field, nothing after it.
func ParseGraph(raw []byte) (Graph, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var g Graph
	if err := dec.Decode(&g); err != nil {
		return Graph{}, fmt.Errorf("ussd: the menu isn't readable: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Graph{}, errors.New("ussd: the menu isn't readable: data after it")
	}
	return g, nil
}

// ValidateDraft is the check at save: the shape, every reference a node,
// URLs the egress guard allows, every screen within the pack's length by
// its encoding. Its error is a *GraphError listing every problem.
func ValidateDraft(g Graph, l Limits) error {
	var ps []GraphProblem
	add := func(node, field, format string, a ...any) {
		ps = append(ps, GraphProblem{Node: node, Field: field, Reason: fmt.Sprintf(format, a...)})
	}
	switch {
	case len(g.Nodes) == 0:
		add("", "nodes", "a menu needs nodes")
	case len(g.Nodes) > MaxNodes:
		add("", "nodes", "at most %d nodes", MaxNodes)
	}
	if _, ok := g.Nodes[g.Start]; !ok {
		add("", "start", "the start must be one of the nodes")
	}
	for _, id := range sortedIDs(g) {
		checkNode(g, id, g.Nodes[id], l, add)
	}
	if len(ps) > 0 {
		return &GraphError{Problems: ps}
	}
	return nil
}

// ValidatePublish is the check at publish: everything save checks, every
// node reachable from the start, no kind not available yet, and an
// api_call's branches and on_error lead to a screen (menu, input, end),
// so a step makes at most one call within its budget.
func ValidatePublish(g Graph, l Limits) error {
	var ps []GraphProblem
	var ge *GraphError
	if err := ValidateDraft(g, l); errors.As(err, &ge) {
		ps = ge.Problems
	}
	reached := reachable(g)
	for _, id := range sortedIDs(g) {
		n := g.Nodes[id]
		if !reached[id] {
			ps = append(ps, GraphProblem{Node: id, Field: "", Reason: "no path from the start can reach it"})
		}
		if _, known := fields[n.Kind]; known && !available[n.Kind] {
			ps = append(ps, GraphProblem{Node: id, Field: "kind", Reason: fmt.Sprintf("%s: %s nodes", notAvailable, n.Kind)})
		}
		if n.Kind == NodeAPICall {
			for _, target := range append(sortedValues(n.Branches), n.OnError) {
				if t, ok := g.Nodes[target]; ok && (t.Kind == NodeAPICall || t.Kind == NodeForward) {
					ps = append(ps, GraphProblem{Node: id, Field: "branches", Reason: fmt.Sprintf("%q %s", target, outboundLater)})
				}
			}
		}
	}
	if len(ps) > 0 {
		return &GraphError{Problems: ps}
	}
	return nil
}

func checkNode(g Graph, id string, n Node, l Limits, add func(node, field, format string, a ...any)) {
	if !nodeID.MatchString(id) {
		add(id, "", "a node ID is a lower-case letter, then up to 31 lower-case letters, digits or _")
	}
	used, known := fields[n.Kind]
	if !known {
		add(id, "kind", "unknown kind %q", n.Kind)
		return
	}
	for name, set := range setFields(n) {
		if set && !slices.Contains(used, name) {
			add(id, name, "%s isn't used by a %s node", name, n.Kind)
		}
	}
	ref := func(field, target string) {
		if _, ok := g.Nodes[target]; !ok {
			add(id, field, "%q isn't a node", target)
		}
	}
	screen := func(field, text string) {
		if reason := ScreenProblem(text, l); reason != "" {
			add(id, field, "%s", reason)
		}
	}
	url := func(field, u string, required bool) {
		switch {
		case u == "" && required:
			add(id, field, "a %s node needs a url", n.Kind)
		case u != "":
			if err := l.CheckURL(u); err != nil {
				add(id, field, "%v", err)
			}
		}
	}
	switch n.Kind {
	case NodeMenu:
		if n.Text == "" {
			add(id, "text", "a menu needs text")
		}
		if len(n.Options) == 0 || len(n.Options) > MaxOptions {
			add(id, "options", "a menu has 1 to %d options", MaxOptions)
		}
		for _, o := range n.Options {
			if o.Label == "" {
				add(id, "options", "every option needs a label")
			}
			ref("options", o.Next)
		}
		screen("text", RenderMenu(n))
	case NodeInput:
		if n.Text == "" {
			add(id, "text", "an input needs a prompt (text)")
		}
		if n.Error == "" {
			add(id, "error", "an input needs an error screen")
		}
		if n.Next == "" {
			add(id, "next", "an input needs a next node")
		} else {
			ref("next", n.Next)
		}
		screen("text", n.Text)
		screen("error", n.Error)
		checkValidation(id, n.Validation, add)
	case NodeAPICall:
		url("url", n.URL, true)
		if len(n.Branches) == 0 || len(n.Branches) > MaxBranches {
			add(id, "branches", "an api_call has 1 to %d branches", MaxBranches)
		}
		for _, k := range sortedKeys(n.Branches) {
			if !branchKey.MatchString(k) {
				add(id, "branches", "a branch key is 1 to 32 lower-case letters, digits or _")
			}
			ref("branches", n.Branches[k])
		}
		if n.OnError != "" {
			ref("on_error", n.OnError)
		}
	case NodeForward:
		url("url", n.URL, true)
		url("failover_url", n.FailoverURL, false)
	case NodeEnd:
		screen("text", n.Text)
	default: // checkout, survey_question, reward: defined, refused at publish
		if n.Next == "" {
			add(id, "next", "a %s node needs a next node", n.Kind)
		} else {
			ref("next", n.Next)
		}
		if len(n.Config) > 0 && !bytes.HasPrefix(bytes.TrimSpace(n.Config), []byte("{")) {
			add(id, "config", "config is an object")
		}
		screen("text", n.Text)
	}
}

func checkValidation(id string, v *Validation, add func(node, field, format string, a ...any)) {
	if v == nil {
		add(id, "validation", "an input needs validation")
		return
	}
	if v.Type != "text" && v.Type != "digits" && v.Type != "number" {
		add(id, "validation", "the type is text, digits or number")
	}
	if v.MaxLen < 1 || v.MaxLen > MaxInputLen {
		add(id, "validation", "max_len is 1 to %d", MaxInputLen)
	}
	if v.MinLen < 0 || v.MinLen > v.MaxLen {
		add(id, "validation", "min_len is 0 to max_len")
	}
	if (v.Min != nil || v.Max != nil) && v.Type != "number" {
		add(id, "validation", "min and max are for a number input")
	}
	if v.Min != nil && v.Max != nil && *v.Min > *v.Max {
		add(id, "validation", "min is above max")
	}
	if len(v.Pattern) > MaxPattern {
		add(id, "validation", "a pattern is at most %d characters", MaxPattern)
	} else if v.Pattern != "" {
		if _, err := regexp.Compile(v.Pattern); err != nil {
			add(id, "validation", "the pattern doesn't compile")
		}
	}
}

// ScreenProblem is why a screen can't be shown, "" when it can: a control
// character (but a newline), or more than the pack's length for its
// encoding.
func ScreenProblem(text string, l Limits) string {
	for _, r := range text {
		if r == utf8.RuneError || (r < 0x20 && r != '\n') || r == 0x7f {
			return "a screen may not contain a control character"
		}
	}
	units := gsm7.Units(text)
	if gsm7.Fits(text) {
		if units > l.ScreenChars {
			return fmt.Sprintf("the screen is %d GSM-7 characters; at most %d", units, l.ScreenChars)
		}
		return ""
	}
	if units > l.ScreenCharsUCS2 {
		return fmt.Sprintf("the screen is %d UCS-2 characters; at most %d", units, l.ScreenCharsUCS2)
	}
	return ""
}

// RenderMenu is a menu's screen: its text, then each option numbered.
func RenderMenu(n Node) string {
	var b strings.Builder
	b.WriteString(n.Text)
	for i, o := range n.Options {
		fmt.Fprintf(&b, "\n%d. %s", i+1, o.Label)
	}
	return b.String()
}

func setFields(n Node) map[string]bool {
	return map[string]bool{
		"text": n.Text != "", "options": len(n.Options) > 0, "next": n.Next != "", "validation": n.Validation != nil,
		"error": n.Error != "", "url": n.URL != "", "failover_url": n.FailoverURL != "", "branches": len(n.Branches) > 0,
		"on_error": n.OnError != "", "config": len(n.Config) > 0,
	}
}

// Targets are the nodes n can lead to.
func Targets(n Node) []string {
	var ts []string
	for _, o := range n.Options {
		ts = append(ts, o.Next)
	}
	ts = append(ts, sortedValues(n.Branches)...)
	for _, t := range []string{n.Next, n.OnError} {
		if t != "" {
			ts = append(ts, t)
		}
	}
	return ts
}

func reachable(g Graph) map[string]bool {
	seen := map[string]bool{}
	queue := []string{g.Start}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		n, ok := g.Nodes[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		queue = append(queue, Targets(n)...)
	}
	return seen
}

func sortedIDs(g Graph) []string { return sortedKeys(g.Nodes) }

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

func sortedValues(m map[string]string) []string {
	vs := make([]string, 0, len(m))
	for _, k := range sortedKeys(m) {
		vs = append(vs, m[k])
	}
	return vs
}

// OutcomeKind is what running a node asks of the service.
type OutcomeKind int

// The outcomes: a screen to send, a call to the node's URL (api_call),
// or the rest of the session handed to the node's URL (forward).
const (
	OutScreen OutcomeKind = iota + 1
	OutCall
	OutForward
	// OutGated: a node kind that isn't available yet (checkout, survey
	// question, reward), in a draft the simulator runs (task 11.8):
	// published versions never hold one.
	OutGated
)

// Outcome is where running the menu got to.
type Outcome struct {
	Kind OutcomeKind
	// Node is the node now current.
	Node     string
	Screen   string
	Continue bool
	// Input is the value an input node (or an api_call's reply) took, ""
	// otherwise.
	Input string
}

// Enter runs the node entered: a menu or input shows its screen, an end
// ends with its own, an api_call or forward asks the service to call.
func Enter(g Graph, id string) (Outcome, error) {
	n, ok := g.Nodes[id]
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %q isn't a node", ErrBadNode, id)
	}
	switch n.Kind {
	case NodeMenu:
		return Outcome{Kind: OutScreen, Node: id, Screen: RenderMenu(n), Continue: true}, nil
	case NodeInput:
		return Outcome{Kind: OutScreen, Node: id, Screen: n.Text, Continue: true}, nil
	case NodeEnd:
		return Outcome{Kind: OutScreen, Node: id, Screen: n.Text}, nil
	case NodeAPICall:
		return Outcome{Kind: OutCall, Node: id}, nil
	case NodeForward:
		return Outcome{Kind: OutForward, Node: id}, nil
	case NodeCheckout, NodeSurveyQuestion, NodeReward:
		return Outcome{Kind: OutGated, Node: id}, nil
	}
	return Outcome{}, fmt.Errorf("%w: %q is a %s node", ErrBadNode, id, n.Kind)
}

// Answer runs the user's input at the current node: a menu's choice (any
// other shows the menu again), an input's value (an invalid one shows the
// error screen), or a reply to an api_call's screen (called again).
func Answer(g Graph, current, input string) (Outcome, error) {
	n, ok := g.Nodes[current]
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %q isn't a node", ErrBadNode, current)
	}
	switch n.Kind {
	case NodeMenu:
		if len(input) == 1 && input[0] >= '1' && int(input[0]-'0') <= len(n.Options) {
			return Enter(g, n.Options[input[0]-'1'].Next)
		}
		return Enter(g, current)
	case NodeInput:
		if n.Validation == nil || !n.Validation.Accepts(input) {
			return Outcome{Kind: OutScreen, Node: current, Screen: n.Error, Continue: true}, nil
		}
		o, err := Enter(g, n.Next)
		o.Input = input
		return o, err
	case NodeAPICall:
		return Outcome{Kind: OutCall, Node: current, Input: input}, nil
	}
	return Outcome{}, fmt.Errorf("%w: no input is answered at a %s node", ErrBadNode, n.Kind)
}

// AfterCall follows an api_call's answer: a declared branch's node, or,
// on a failure (ok false, or a branch the node doesn't declare), its
// on_error node; ErrNoOnError when it has none (the default message).
func AfterCall(g Graph, current, branch string, ok bool) (Outcome, error) {
	n, found := g.Nodes[current]
	if !found || n.Kind != NodeAPICall {
		return Outcome{}, fmt.Errorf("%w: %q isn't an api_call", ErrBadNode, current)
	}
	if target, declared := n.Branches[branch]; ok && declared {
		return Enter(g, target)
	}
	if n.OnError == "" {
		return Outcome{}, ErrNoOnError
	}
	return Enter(g, n.OnError)
}

// Accepts reports whether input passes the rules: its length in
// characters, its type, the pattern (the whole input), a number's range.
func (v Validation) Accepts(input string) bool {
	n := utf8.RuneCountInString(input)
	if n < v.MinLen || n > v.MaxLen {
		return false
	}
	switch v.Type {
	case "digits":
		if input == "" || !digits.MatchString(input) {
			return false
		}
	case "number":
		if !integer.MatchString(input) {
			return false
		}
		x, err := strconv.ParseInt(input, 10, 64)
		if err != nil || (v.Min != nil && x < *v.Min) || (v.Max != nil && x > *v.Max) {
			return false
		}
	case "text":
	default:
		return false
	}
	if v.Pattern != "" {
		re, err := wholePattern(v.Pattern)
		if err != nil || !re.MatchString(input) {
			return false
		}
	}
	return true
}

// patterns caches inputs' patterns, compiled to match the whole input: a
// published version never changes, so neither do they.
var patterns sync.Map

func wholePattern(p string) (*regexp.Regexp, error) {
	if re, ok := patterns.Load(p); ok {
		return re.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(`^(?:` + p + `)$`)
	if err != nil {
		return nil, err
	}
	patterns.Store(p, re)
	return re, nil
}
