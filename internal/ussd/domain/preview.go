package domain

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// PreviewOnError is the choice that takes an api_call's on_error node in
// a preview (task 11.8).
const PreviewOnError = "on_error"

// PreviewChoice is one input a preview's api_call offers and the branch
// it takes.
type PreviewChoice struct {
	Input  string
	Branch string
}

// PreviewChoices are an api_call's branches in order, then its on_error
// if it has one, numbered from 1: a preview calls no URL, so the handset
// picks what the URL would have answered.
func PreviewChoices(n Node) []PreviewChoice {
	branches := make([]string, 0, len(n.Branches)+1)
	for b := range n.Branches {
		branches = append(branches, b)
	}
	slices.Sort(branches)
	if n.OnError != "" {
		branches = append(branches, PreviewOnError)
	}
	out := make([]PreviewChoice, len(branches))
	for i, b := range branches {
		out[i] = PreviewChoice{Input: strconv.Itoa(i + 1), Branch: b}
	}
	return out
}

// PreviewCallScreen is a preview's api_call screen: the URL it would
// call and its choices.
func PreviewCallScreen(n Node) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[preview] calls %s", n.URL)
	for _, c := range PreviewChoices(n) {
		fmt.Fprintf(&b, "\n%s. %s", c.Input, c.Branch)
	}
	return b.String()
}

// PreviewPick is the branch an input picks: ok false for on_error;
// valid false when it's none of the choices.
func PreviewPick(n Node, input string) (branch string, ok, valid bool) {
	for _, c := range PreviewChoices(n) {
		if c.Input == input {
			if c.Branch == PreviewOnError {
				return "", false, true
			}
			return c.Branch, true, true
		}
	}
	return "", false, false
}

// Placeholder is the screen a preview ends on at a node it can't run: a
// forward (its URL is never called) or a node kind that isn't available
// yet (a draft's checkout, survey question or reward).
func Placeholder(n Node) string {
	if n.Kind == NodeForward {
		return "[preview] forwards to " + n.URL
	}
	return fmt.Sprintf("[preview] %s isn't available yet", strings.ReplaceAll(string(n.Kind), "_", " "))
}
