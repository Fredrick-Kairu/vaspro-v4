package domain

import (
	"fmt"
	"time"
)

// SandboxCurrency is sandbox money (data model §12, OQ-35): ISO 4217's
// code for testing. Every posting stays on one side of it, so sandbox
// money is never transferred, converted or withdrawn to live.
const SandboxCurrency = "XTS"

// IsSandboxCurrency reports sandbox money.
func IsSandboxCurrency(c string) bool { return c == SandboxCurrency }

// validateEnvironment keeps a posting on one side: all its lines XTS or
// none. Each currency balancing isn't enough, since a posting could
// balance XTS and KES separately and still turn one into the other.
// The monthly credit is the only use of sandbox issuance, and only into
// a sandbox main wallet; sandbox money is never reversed.
func validateEnvironment(p Posting) error {
	sandbox := IsSandboxCurrency(p.Lines[0].Account.Currency)
	for i, l := range p.Lines {
		if IsSandboxCurrency(l.Account.Currency) != sandbox {
			return fmt.Errorf("%w: line %d: a posting can't mix sandbox money (%s) with live money", ErrInvalidPosting, i, SandboxCurrency)
		}
		issuance := l.Account.Type == SandboxIssuance
		switch {
		case p.Type != TxnSandboxCredit && issuance:
			return fmt.Errorf("%w: line %d: sandbox issuance is used for the monthly credit only", ErrInvalidPosting, i)
		case p.Type == TxnSandboxCredit && l.Direction == Debit && !issuance:
			return fmt.Errorf("%w: line %d: the sandbox credit is drawn from sandbox issuance only", ErrInvalidPosting, i)
		case p.Type == TxnSandboxCredit && l.Direction == Credit && l.Account.Type != MainWallet:
			return fmt.Errorf("%w: line %d: the sandbox credit goes to a main wallet only", ErrInvalidPosting, i)
		}
	}
	if sandbox && p.Type == TxnReversal {
		return fmt.Errorf("%w: sandbox money is never reversed", ErrInvalidPosting)
	}
	if !sandbox && p.Type == TxnSandboxCredit {
		return fmt.Errorf("%w: the sandbox credit is in %s", ErrInvalidPosting, SandboxCurrency)
	}
	return nil
}

// SandboxCredit is what the month's credit adds to a sandbox main wallet
// holding balance: up to the level, never beyond it (OQ-36).
func SandboxCredit(level, balance int64) int64 {
	if balance >= level {
		return 0
	}
	return level - max(balance, 0)
}

// SandboxMonth is the credit's month at now in the account's zone, as
// "YYYY-MM", and when the next one starts (OQ-36).
func SandboxMonth(now time.Time, loc *time.Location) (string, time.Time) {
	local := now.In(loc)
	start := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
	return start.Format("2006-01"), start.AddDate(0, 1, 0)
}
