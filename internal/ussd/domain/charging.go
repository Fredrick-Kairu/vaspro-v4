package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// LowBalanceWindowDays is how many complete days the low-balance level
// averages (data model §14).
const LowBalanceWindowDays = 7

// LowBalanceLevel is the USSD wallet's low-balance level (task 11.7):
// days (the pack's low_balance_days) of the average daily tokens over the
// window, to 6 places, rounded up so the warning is never late. No use,
// or no days, is no level (0).
func LowBalanceLevel(windowTokens decimal.Decimal, days int) decimal.Decimal {
	if days <= 0 || !windowTokens.IsPositive() {
		return decimal.Zero
	}
	return windowTokens.Mul(decimal.NewFromInt(int64(days))).Div(decimal.NewFromInt(LowBalanceWindowDays)).RoundUp(6)
}

// LowBalanceWindow is the window's days [since, until) in the country's
// zone: the 7 complete days before today, as dates at midnight UTC (the
// daily counts' days).
func LowBalanceWindow(now time.Time, loc *time.Location) (since, until time.Time) {
	local := now.In(loc)
	until = time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	return until.AddDate(0, 0, -LowBalanceWindowDays), until
}
