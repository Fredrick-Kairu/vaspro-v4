package packs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// Sandbox is a country's reserved test numbers (ROADMAP §8.4, task 7.4),
// from packs/<cc>/sandbox.yaml.
type Sandbox struct {
	CountryCode string
	// DailyCap is how many sandbox messages an account may send a day
	// (task 7.13).
	DailyCap int
	// MonthlyCreditMinor is the sandbox main wallet's monthly level, in
	// XTS minor units (task 8.0).
	MonthlyCreditMinor int64
	// stkOutcomes are the STK simulator's outcomes by the amount's last
	// digit (task 8.2c).
	stkOutcomes map[string]string
	ranges      []sandboxRange
	failures    map[string]SandboxFailure
}

// SandboxFailure is what the simulator reports for a failing outcome: the
// operator's stat and err, and the reason the sandbox maps them to ("":
// the country's dlr_reasons decide).
type SandboxFailure struct {
	Stat, Err, Code string
}

// Failure is a failing outcome's scripted report.
func (s *Sandbox) Failure(outcome string) (SandboxFailure, bool) {
	f, ok := s.failures[outcome]
	return f, ok
}

// STKOutcome is what the STK simulator does with a top-up of whole
// amount (in the currency's units), by its last digit (task 8.2c).
func (s *Sandbox) STKOutcome(amount int64) string {
	d := amount % 10
	if d < 0 {
		d = -d
	}
	return s.stkOutcomes[strconv.FormatInt(d, 10)]
}

// SandboxNumber is what a reserved number does: its outcome, and for a
// delivered one, how long its report takes (0: at once).
type SandboxNumber struct {
	Outcome      string
	DelaySeconds int
}

type sandboxRange struct {
	from, to int64 // the digits after +, of one length
	length   int
	number   SandboxNumber
}

// LoadSandbox reads and validates a sandbox file.
func LoadSandbox(schemaPath, path string) (*Sandbox, error) {
	schemaJSON, err := os.ReadFile(schemaPath) //nolint:gosec // a caller-supplied config path, as Load's
	if err != nil {
		return nil, fmt.Errorf("packs: reading schema %s: %w", schemaPath, err)
	}
	doc, err := os.ReadFile(path) //nolint:gosec // same
	if err != nil {
		return nil, fmt.Errorf("packs: reading sandbox %s: %w", path, err)
	}
	return ParseSandbox(schemaJSON, doc)
}

// ParseSandbox validates a sandbox file against its schema, then checks
// its ranges: each in order, one length, and no two overlapping.
func ParseSandbox(schemaJSON, doc []byte) (*Sandbox, error) {
	docJSON, err := validateYAML(schemaJSON, doc, "sandbox")
	if err != nil {
		return nil, err
	}
	var js struct {
		CountryCode        string                    `json:"country_code"`
		DailyCap           int                       `json:"daily_cap"`
		MonthlyCreditMinor int64                     `json:"monthly_credit_minor"`
		Failures           map[string]SandboxFailure `json:"failures"`
		STKOutcomes        map[string]string         `json:"stk_outcomes"`
		Numbers            []struct {
			From         string `json:"from"`
			To           string `json:"to"`
			Outcome      string `json:"outcome"`
			DelaySeconds int    `json:"delay_seconds"`
		} `json:"numbers"`
	}
	if err := json.Unmarshal(docJSON, &js); err != nil {
		return nil, fmt.Errorf("packs: decoding sandbox: %w", err)
	}
	s := &Sandbox{CountryCode: js.CountryCode, DailyCap: js.DailyCap, MonthlyCreditMinor: js.MonthlyCreditMinor, failures: js.Failures, stkOutcomes: js.STKOutcomes}
	for _, n := range js.Numbers {
		if len(n.From) != len(n.To) {
			return nil, fmt.Errorf("packs: sandbox range %s–%s mixes lengths", n.From, n.To)
		}
		from, _ := strconv.ParseInt(n.From[1:], 10, 64)
		to, _ := strconv.ParseInt(n.To[1:], 10, 64)
		if from > to {
			return nil, fmt.Errorf("packs: sandbox range %s–%s is backwards", n.From, n.To)
		}
		if n.DelaySeconds != 0 && n.Outcome != "delivered" {
			return nil, fmt.Errorf("packs: sandbox range %s–%s: only a delivered outcome has a delay", n.From, n.To)
		}
		r := sandboxRange{from: from, to: to, length: len(n.From), number: SandboxNumber{Outcome: n.Outcome, DelaySeconds: n.DelaySeconds}}
		for _, o := range s.ranges {
			if o.length == r.length && r.from <= o.to && o.from <= r.to {
				return nil, fmt.Errorf("packs: sandbox range %s–%s overlaps another", n.From, n.To)
			}
		}
		s.ranges = append(s.ranges, r)
	}
	return s, nil
}

// Lookup is a reserved number's outcome; ok is false for any other
// number, which a sandbox credential may not send to.
func (s *Sandbox) Lookup(e164 string) (SandboxNumber, bool) {
	if len(e164) < 2 || e164[0] != '+' {
		return SandboxNumber{}, false
	}
	n, err := strconv.ParseInt(e164[1:], 10, 64)
	if err != nil {
		return SandboxNumber{}, false
	}
	for _, r := range s.ranges {
		if len(e164) == r.length && r.from <= n && n <= r.to {
			return r.number, true
		}
	}
	return SandboxNumber{}, false
}

// LoadSandboxes loads every <dir>/<cc>/sandbox.yaml against
// <dir>/sandbox.schema.json, by country code. A country with no file
// has no sandbox.
func LoadSandboxes(dir string) (map[string]*Sandbox, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*", "sandbox.yaml"))
	if err != nil {
		return nil, fmt.Errorf("packs: finding sandbox files: %w", err)
	}
	out := map[string]*Sandbox{}
	for _, path := range paths {
		sb, err := LoadSandbox(filepath.Join(dir, "sandbox.schema.json"), path)
		if err != nil {
			return nil, err
		}
		out[sb.CountryCode] = sb
	}
	return out, nil
}
