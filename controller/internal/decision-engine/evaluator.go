package decisionengine

import "strings"

// Demand capping is a hard constraint. Equality is within the cap; only
// utilization strictly above one or an EXCEEDED status blocks scheduling.
func demandCapExceeded(utilization float64, status string) bool {
	return utilization > 1 || strings.EqualFold(strings.TrimSpace(status), "EXCEEDED")
}
