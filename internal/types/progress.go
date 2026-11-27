package types

// ProgressPercent reserves 100 percent for completed downloads. A transfer may
// have received all its bytes while verification or finalization is pending.
func ProgressPercent(downloaded, total int64, completed bool) float64 {
	if total <= 0 {
		if completed {
			return 100
		}
		return 0
	}
	ceiling := 99.9 // Leave room for clients that round to one decimal place.
	if completed {
		ceiling = 100
	}
	return min(ceiling, max(0, float64(downloaded)*100/float64(total)))
}
