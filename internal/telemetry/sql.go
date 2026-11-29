package telemetry

import "strconv"

// capLiteral is Cap as an SQL literal.
var capLiteral = strconv.FormatInt(Cap, 10)

// SatAddSQL renders the overflow-free saturating addition a + b of two SQL
// expressions whose values are in [0, Cap] (spec §5.7):
//
//	CASE WHEN b > C - a THEN C ELSE a + b END
//
// C − a cannot overflow because a ≤ C, and the result is at most C.
// LEAST(a + b, C) is not used: a + b could overflow before LEAST applies.
func SatAddSQL(a, b string) string {
	return "CASE WHEN " + b + " > " + capLiteral + " - " + a + " THEN " + capLiteral + " ELSE " + a + " + " + b + " END"
}

// SaturatesSQL renders 1 when SatAddSQL(a, b) saturates and 0 otherwise.
func SaturatesSQL(a, b string) string {
	return "CASE WHEN " + b + " > " + capLiteral + " - " + a + " THEN 1 ELSE 0 END"
}

// SatAdd is SatAddSQL in Go, for values in [0, Cap].
func SatAdd(a, b int64) int64 {
	if b > Cap-a {
		return Cap
	}
	return a + b
}
