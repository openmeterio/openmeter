// Package calculator adapts the current customer credit balance calculation to RTE.
//
// Calculate leaves the source's AsOf unset so live, unbooked charge usage is
// included. RTE's calculation start orders stored results. Passing it to the
// source as a historical cutoff would change the meaning of Live.
//
// The incremental calculator saves the booked amount and future drawdown of
// each FBO source. It verifies those amounts against the ledger before reuse
// and reads receivable debt, pending credits and live charge usage every time.
package calculator
