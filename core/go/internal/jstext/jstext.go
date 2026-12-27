package jstext

// Length returns the length of s as JavaScript's String.prototype.length
// reports it: the number of UTF-16 code units.
func Length(s string) int {
	n := 0
	for _, r := range s {
		n += units(r)
	}
	return n
}

// Truncate returns the longest prefix of s that is at most max UTF-16 code
// units long and does not split a code point.
func Truncate(s string, max int) string {
	n := 0
	for i, r := range s {
		n += units(r)
		if n > max {
			return s[:i]
		}
	}
	return s
}

func units(r rune) int {
	if r > 0xFFFF {
		return 2
	}
	return 1
}
