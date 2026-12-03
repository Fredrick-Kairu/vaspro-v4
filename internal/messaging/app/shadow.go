package app

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
)

// ShadowSummary counts a shadow run (task 7.14, OQ-33).
type ShadowSummary struct {
	Records    int // compared
	Unreadable int // lines that aren't a record
	Matching   int // records with no difference
	Explained  int // differences v4 makes on purpose
	// Unexplained differences: the exit gate needs these at zero, or
	// each accepted.
	Unexplained int
	// ByCategory counts differences by field and category, explained or
	// not.
	ByCategory map[string]int
	// NotCompared counts the records each check wasn't compared for.
	NotCompared map[string]int
	explained   map[string]bool
}

// RunShadow reads v3 records, one JSON object a line, compares each with
// what v4 would decide, and writes every difference to diffs as CSV (by
// v3 outbox ID, never a number or text). It reads one line at a time, so
// a copy of any size fits. A line that isn't a record is counted and
// skipped.
func RunShadow(records io.Reader, in domain.ShadowInputs, diffs io.Writer) (ShadowSummary, error) {
	sum := ShadowSummary{ByCategory: map[string]int{}, NotCompared: map[string]int{}, explained: map[string]bool{}}
	w := csv.NewWriter(diffs)
	if err := w.Write([]string{"v3_outbox_id", "v3_client_id", "field", "v3", "v4", "category", "explained"}); err != nil {
		return sum, err
	}
	sc := bufio.NewScanner(records)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec domain.V3Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.OutboxID == "" {
			sum.Unreadable++
			continue
		}
		res := domain.CompareShadow(rec, in)
		sum.Records++
		if len(res.Differences) == 0 {
			sum.Matching++
		}
		for _, n := range res.NotCompared {
			sum.NotCompared[n]++
		}
		for _, d := range res.Differences {
			key := d.Field + "/" + d.Category
			if d.Explained {
				sum.Explained++
				key = d.Category
			} else {
				sum.Unexplained++
			}
			sum.ByCategory[key]++
			sum.explained[key] = d.Explained
			if err := w.Write([]string{res.OutboxID, res.ClientID, d.Field, d.V3, d.V4, d.Category, strconv.FormatBool(d.Explained)}); err != nil {
				return sum, err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return sum, fmt.Errorf("app: reading the v3 records: %w", err)
	}
	w.Flush()
	return sum, w.Error()
}

// String is the summary as the report's text.
func (s ShadowSummary) String() string {
	var b strings.Builder
	plural := func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	}
	fmt.Fprintf(&b, "Shadow run: %d records compared, %d %s unreadable.\n", s.Records, s.Unreadable, plural(s.Unreadable, "line", "lines"))
	fmt.Fprintf(&b, "%d with no difference.\n\n", s.Matching)
	section := func(title string, explained bool) {
		var keys []string
		for k := range s.ByCategory {
			if s.explained[k] == explained {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		fmt.Fprintf(&b, "%s:\n", title)
		if len(keys) == 0 {
			b.WriteString("  none\n")
		}
		for _, k := range keys {
			fmt.Fprintf(&b, "  %s: %d\n", k, s.ByCategory[k])
		}
	}
	section(fmt.Sprintf("Explained differences (%d)", s.Explained), true)
	section(fmt.Sprintf("Unexplained differences (%d): each to be fixed or accepted", s.Unexplained), false)
	var keys []string
	for k := range s.NotCompared {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("Not compared (records):\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "  %s: %d\n", k, s.NotCompared[k])
	}
	return b.String()
}
