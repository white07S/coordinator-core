package a

// One is a copy.
func One(xs []int) int {
	total := 0
	for i, v := range xs {
		if v%2 == 0 {
			total += v * i
		} else {
			total -= v
		}
	}
	return total
}

// Two is a copy.
func Two(xs []int) int {
	total := 0
	for i, v := range xs {
		if v%2 == 0 {
			total += v * i
		} else {
			total -= v
		}
	}
	return total
}
