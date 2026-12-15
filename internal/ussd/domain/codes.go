package domain

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Kind is a code's kind (data model §14): billing's asset kinds, so an
// allocation names its kind as billing expects it.
type Kind string

const (
	KindDedicated      Kind = "ussd_code"            // a dedicated code, through Applications
	KindSharedChannel  Kind = "ussd_shared_channel"  // one extension on VASPRO's shared code
	KindExtensionRange Kind = "ussd_extension_range" // consecutive extensions on it
)

// Kinds lists every kind, in the database's order.
var Kinds = []Kind{KindDedicated, KindSharedChannel, KindExtensionRange}

// CodeStatus is where a code is in its life.
type CodeStatus string

const (
	CodeReserved  CodeStatus = "reserved"  // kept for its owner from v3 until the owner takes it
	CodeActive    CodeStatus = "active"    // serving sessions
	CodeSuspended CodeStatus = "suspended" // by billing or staff: sessions end unavailable
	CodeReleased  CodeStatus = "released"  // back in the pool (shared) or gone (dedicated)
)

// CodeStatuses lists every status, in the database's order.
var CodeStatuses = []CodeStatus{CodeReserved, CodeActive, CodeSuspended, CodeReleased}

// Mode is how an app answers a session's steps.
type Mode string

const (
	ModeMenu     Mode = "menu"     // the no-code builder's published version
	ModeExternal Mode = "external" // forwarded to the client's URL in the gateway's own format (v3's parity)
	ModeCallback Mode = "callback" // v4's developer callback: CON or END, signed
)

// Modes lists every mode, in the database's order.
var Modes = []Mode{ModeMenu, ModeExternal, ModeCallback}

// SplitShared reads a code dialled on a shared parent, *<parent>*<extension>#,
// into its parts; false for any other shape.
func SplitShared(dialled string) (parent string, extension int32, ok bool) {
	inner, found := strings.CutPrefix(dialled, "*")
	if !found {
		return "", 0, false
	}
	if inner, found = strings.CutSuffix(inner, "#"); !found {
		return "", 0, false
	}
	parent, ext, found := strings.Cut(inner, "*")
	if !found || parent == "" || strings.Trim(parent, "0123456789") != "" || ext == "" || strings.Trim(ext, "0123456789") != "" || len(ext) > 6 {
		return "", 0, false
	}
	n, err := strconv.ParseInt(ext, 10, 32)
	if err != nil {
		return "", 0, false
	}
	return parent, int32(n), true
}

// Span is an allocation's extensions on a parent code, both ends in.
type Span struct{ From, To int }

// ErrNotAligned: a range that doesn't start on a multiple of its size.
var ErrNotAligned = errors.New("ussd: a range starts on a multiple of its size")

// ClaimSpan is what claiming kind at ext takes (task 11.6): a channel
// its one extension; a range size extensions from ext, which must be a
// multiple of size (alignment binds new allocations only: v3's channels
// are imported wherever they are).
func ClaimSpan(kind Kind, ext, size int) (Span, error) {
	switch kind {
	case KindSharedChannel:
		return Span{ext, ext}, nil
	case KindExtensionRange:
		if size < 1 || ext%size != 0 {
			return Span{}, ErrNotAligned
		}
		return Span{ext, ext + size - 1}, nil
	}
	return Span{}, fmt.Errorf("ussd: a %s isn't claimed from the pool", kind)
}

// Pool is what's free to claim on a parent, in order after the extension
// after, at most limit: each channel within bounds that no held span
// covers, or each aligned block of size within bounds whose every
// extension is free. held is every live allocation (reserved included)
// and every cooling-off one the claimant may not reclaim.
func Pool(bounds Span, held []Span, kind Kind, size, after, limit int) []Span {
	isHeld := func(from, to int) bool {
		for _, h := range held {
			if h.From <= to && from <= h.To {
				return true
			}
		}
		return false
	}
	var out []Span
	switch kind {
	case KindSharedChannel:
		for ext := max(bounds.From, after+1); ext <= bounds.To && len(out) < limit; ext++ {
			if !isHeld(ext, ext) {
				out = append(out, Span{ext, ext})
			}
		}
	case KindExtensionRange:
		if size < 1 {
			return nil
		}
		start := (max(bounds.From, after+1) + size - 1) / size * size
		for from := start; from+size-1 <= bounds.To && len(out) < limit; from += size {
			if !isHeld(from, from+size-1) {
				out = append(out, Span{from, from + size - 1})
			}
		}
	}
	return out
}

var dialledCode = regexp.MustCompile(`^\*?([0-9]{2,10}(?:\*[0-9]{1,10}){0,5})#?$`)

// NormaliseCode reads a dedicated code's label, as staff typed it on the
// application's option, as dialled: digits in levels joined by *,
// optionally led by * and ended by #; *483*55# from 483*55. Anything else
// is refused, never guessed.
func NormaliseCode(label string) (string, bool) {
	m := dialledCode.FindStringSubmatch(label)
	if m == nil {
		return "", false
	}
	code := "*" + m[1] + "#"
	if len(code) > 30 {
		return "", false
	}
	return code, true
}

// ReclaimAllowed reports whether tenant may claim what prevOwner released
// at releasedAt: during the cool-off of days, the previous owner only;
// after it, anyone.
func ReclaimAllowed(prevOwner, tenant uuid.UUID, releasedAt, now time.Time, days int) bool {
	return tenant == prevOwner || !now.Before(releasedAt.Add(time.Duration(days)*24*time.Hour))
}
