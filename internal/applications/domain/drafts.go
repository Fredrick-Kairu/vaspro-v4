package domain

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Form is what a country asks of one kind of application (the pack's
// applications.kinds, data model §13): the networks it may name and the
// document types it must reference before it's submitted.
type Form struct {
	Networks          []string
	RequiredDocuments []string
}

// Draft is what a client gives for an application. Name is a sender
// ID's; Preference a code's, optional.
type Draft struct {
	Kind        Kind
	Networks    []string
	Name        *string
	Preference  *string
	Purpose     string
	DocumentIDs []uuid.UUID
}

// DocumentStatus is one of the account's documents as accounts reports it.
type DocumentStatus struct {
	Type   string
	Status string
}

// ErrInvalidDraft is a draft the rules refuse; the wrapped text says why.
var ErrInvalidDraft = errors.New("domain: the application isn't valid")

// Limits on a draft (data model §13; the API spec says the same).
const (
	maxNetworks     = 10
	maxDocuments    = 20
	maxName         = 11
	maxPreference   = 200
	maxPurpose      = 1000
	businessOrAbove = "business"
)

// usableDocuments are the statuses a required document may be in:
// uploaded and not yet reviewed, or accepted.
var usableDocuments = []string{"received", "accepted"}

// CheckDraft checks d against form and returns it tidied: text trimmed,
// networks sorted, documents each once in the order given. A sender ID
// has a name of 1 to 11 letters, digits and spaces, at least one a
// letter (operators show it as the message's sender), and no
// preference; a code has a preference or none, and no name.
func CheckDraft(d Draft, form Form) (Draft, error) {
	if !slices.Contains(Kinds, d.Kind) {
		return Draft{}, invalid("unknown kind %q", d.Kind)
	}
	nets, err := checkNetworks(d.Networks, form.Networks)
	if err != nil {
		return Draft{}, err
	}
	out := Draft{Kind: d.Kind, Networks: nets}
	if d.Kind == KindSenderID {
		if d.Preference != nil {
			return Draft{}, invalid("a sender ID has a name, not a preference")
		}
		if d.Name == nil {
			return Draft{}, invalid("a sender ID needs its name")
		}
		name := strings.TrimSpace(*d.Name)
		if err := checkSenderName(name); err != nil {
			return Draft{}, err
		}
		out.Name = &name
	} else {
		if d.Name != nil {
			return Draft{}, invalid("only a sender ID has a name; give a %s a preference", d.Kind)
		}
		if d.Preference != nil {
			pref := strings.TrimSpace(*d.Preference)
			if pref == "" || utf8.RuneCountInString(pref) > maxPreference {
				return Draft{}, invalid("a preference is 1 to %d characters", maxPreference)
			}
			out.Preference = &pref
		}
	}
	out.Purpose = strings.TrimSpace(d.Purpose)
	if out.Purpose == "" || utf8.RuneCountInString(out.Purpose) > maxPurpose {
		return Draft{}, invalid("the purpose is 1 to %d characters", maxPurpose)
	}
	if len(d.DocumentIDs) > maxDocuments {
		return Draft{}, invalid("at most %d documents", maxDocuments)
	}
	out.DocumentIDs = []uuid.UUID{}
	for _, id := range d.DocumentIDs {
		if !slices.Contains(out.DocumentIDs, id) {
			out.DocumentIDs = append(out.DocumentIDs, id)
		}
	}
	return out, nil
}

func checkNetworks(nets, offered []string) ([]string, error) {
	if len(nets) == 0 {
		return nil, invalid("name at least one network")
	}
	if len(nets) > maxNetworks {
		return nil, invalid("at most %d networks", maxNetworks)
	}
	out := slices.Clone(nets)
	slices.Sort(out)
	for i, n := range out {
		if !slices.Contains(offered, n) {
			return nil, invalid("%s isn't one of this country's networks for it", n)
		}
		if i > 0 && out[i-1] == n {
			return nil, invalid("%s is named twice", n)
		}
	}
	return out, nil
}

func checkSenderName(name string) error {
	if name == "" || len(name) > maxName {
		return invalid("a sender ID's name is 1 to %d characters", maxName)
	}
	letter := false
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
			letter = true
		case r >= '0' && r <= '9', r == ' ':
		default:
			return invalid("a sender ID's name has only letters, digits and spaces")
		}
	}
	if !letter {
		return invalid("a sender ID's name needs a letter")
	}
	return nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidDraft, fmt.Sprintf(format, args...))
}

// MissingDocuments lists the required types, in order, with no document
// that's received or accepted (a rejected or expired one doesn't count).
func MissingDocuments(required []string, docs []DocumentStatus) []string {
	var missing []string
	for _, t := range required {
		if !slices.ContainsFunc(docs, func(d DocumentStatus) bool {
			return d.Type == t && slices.Contains(usableDocuments, d.Status)
		}) {
			missing = append(missing, t)
		}
	}
	return missing
}

// MayApply reports whether an account on tier may submit a live
// application: Business or above (requirements, 29–30 Sep: Tier 1 sends
// on VASPRO's own sender ID; data model §13).
func MayApply(tier string) bool {
	return tier == businessOrAbove || tier == "financial"
}

// Reference is a ticket number as the client is given it: APP- and at
// least six digits.
func Reference(number int64) string { return fmt.Sprintf("APP-%06d", number) }
