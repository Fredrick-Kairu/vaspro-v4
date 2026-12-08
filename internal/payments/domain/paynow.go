package domain

// PayNowAmount is what Pay now asks the payer for (task 9.7-2): an
// invoice's balance rounded up to whole units, since an STK push can't
// ask for less than one (your answer of 7 Dec). The excess goes to the
// client's main wallet.
func PayNowAmount(owedMinor int64, exponent int) int64 {
	unit := int64(1)
	for range exponent {
		unit *= 10
	}
	if owedMinor <= 0 {
		return 0
	}
	return (owedMinor + unit - 1) / unit * unit
}
