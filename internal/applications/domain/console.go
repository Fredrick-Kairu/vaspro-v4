package domain

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ChecklistLeft is the required document types not yet verified (never
// checked, or checked and not verified), in the order required lists them
// (task 10.7b, OQ-56): approving a network needs none left.
func ChecklistLeft(required []string, verified map[string]bool) []string {
	left := []string{}
	for _, d := range required {
		if !verified[d] {
			left = append(left, d)
		}
	}
	return left
}

// BatchResult is one row of an operator's results.
type BatchResult struct {
	Number       int64 // the ticket's, from APP-000042
	Network      string
	Approved     bool
	MNOReference string
	Reason       string // a rejection's
}

// ErrBadResults: the operator's results can't be read.
var ErrBadResults = errors.New("domain: the results can't be read")

// BatchResultsHeader is the results file's header.
const BatchResultsHeader = "reference,network,result,operator_reference,reason"

// MaxBatch is the most networks one batch files, and so the most rows its
// results hold.
const MaxBatch = 500

var (
	referencePattern = regexp.MustCompile(`^APP-([0-9]{6,})$`)
	networkPattern   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,31}$`)
)

// ParseBatchResults reads an operator's results: the header, then a row
// per network, approved (an optional operator reference) or rejected (a
// reason), each network once, at most MaxBatch. Cells are trimmed; a byte
// order mark and blank lines are skipped. Errors wrap ErrBadResults and
// name the row (the header is row 1).
func ParseBatchResults(r io.Reader) ([]BatchResult, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	head, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("%w: no header", ErrBadResults)
	}
	if len(head) > 0 {
		head[0] = strings.TrimPrefix(head[0], "\ufeff")
	}
	if strings.Join(head, ",") != BatchResultsHeader {
		return nil, fmt.Errorf("%w: the header must be %s", ErrBadResults, BatchResultsHeader)
	}
	var out []BatchResult
	seen := map[[2]any]bool{}
	for row := 2; ; row++ {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: row %d: %v", ErrBadResults, row, err)
		}
		if len(rec) != 5 {
			return nil, fmt.Errorf("%w: row %d has %d cells, not 5", ErrBadResults, row, len(rec))
		}
		for i := range rec {
			rec[i] = strings.TrimSpace(rec[i])
		}
		res, err := batchResult(rec)
		if err != nil {
			return nil, fmt.Errorf("%w: row %d: %v", ErrBadResults, row, err)
		}
		k := [2]any{res.Number, res.Network}
		if seen[k] {
			return nil, fmt.Errorf("%w: row %d: %s %s is there twice", ErrBadResults, row, rec[0], res.Network)
		}
		seen[k] = true
		if out = append(out, res); len(out) > MaxBatch {
			return nil, fmt.Errorf("%w: more than %d rows", ErrBadResults, MaxBatch)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no rows", ErrBadResults)
	}
	return out, nil
}

func batchResult(rec []string) (BatchResult, error) {
	n, ok := ParseReference(rec[0])
	if !ok {
		return BatchResult{}, fmt.Errorf("%q isn't a reference (APP- and six digits)", rec[0])
	}
	if !networkPattern.MatchString(rec[1]) {
		return BatchResult{}, fmt.Errorf("%q isn't a network", rec[1])
	}
	res := BatchResult{Number: n, Network: rec[1], MNOReference: rec[3], Reason: rec[4]}
	switch strings.ToLower(rec[2]) {
	case "approved":
		res.Approved = true
	case "rejected":
		if res.Reason == "" {
			return BatchResult{}, errors.New("a rejection needs its reason")
		}
	default:
		return BatchResult{}, fmt.Errorf("result %q is approved or rejected", rec[2])
	}
	if utf8.RuneCountInString(res.MNOReference) > 100 || utf8.RuneCountInString(res.Reason) > 500 {
		return BatchResult{}, errors.New("an operator's reference is at most 100 characters, a reason 500")
	}
	return res, nil
}

// ParseReference is a ticket's number from its reference (APP- and at
// least six digits).
func ParseReference(ref string) (int64, bool) {
	m := referencePattern.FindStringSubmatch(ref)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil && n > 0
}

// CSVCell is s safe in a CSV a spreadsheet opens: a cell it would run as
// a formula (=, +, -, @, a tab or a carriage return first) gets a leading
// apostrophe, as contacts' error reports do.
func CSVCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
