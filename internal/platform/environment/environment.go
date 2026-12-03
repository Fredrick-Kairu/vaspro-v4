// Package environment is live and sandbox (data model §12): which one a
// credential works in, and the check an adapter makes so it only ever
// serves its own (task 8.2a).
package environment

import (
	"errors"
	"fmt"
)

// Environment is live or sandbox.
type Environment string

const (
	Live    Environment = "live"
	Sandbox Environment = "sandbox"
)

var (
	// ErrUnknown is a value that's neither live nor sandbox.
	ErrUnknown = errors.New("environment: unknown")
	// ErrWrong is work from one environment given to an adapter that
	// serves the other: a real engine, rail or vendor given sandbox work,
	// or a fake given live work.
	ErrWrong = errors.New("environment: work from the other environment")
)

// Parse reads an environment exactly as written ("live" or "sandbox").
func Parse(s string) (Environment, error) {
	switch e := Environment(s); e {
	case Live, Sandbox:
		return e, nil
	}
	return "", fmt.Errorf("%w: %q", ErrUnknown, s)
}

// Check is an adapter's guard: serves is the environment it's for, got is
// the work's. Anything else, an empty value included, is ErrWrong.
func Check(serves, got Environment) error {
	if got != serves {
		return fmt.Errorf("%w: an adapter for %s given %q", ErrWrong, serves, got)
	}
	return nil
}
