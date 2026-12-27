package main

import "unicode/utf8"

func utf16Units(r rune) int {
	if r > 0xFFFF {
		return 2
	}
	return 1
}

func truncateText(s string, max int) string {
	n := 0
	for i, r := range s {
		n += utf16Units(r)
		if n > max {
			return s[:i]
		}
	}
	return s
}

func lastText(s string, max int) string {
	n := 0
	for end := len(s); end > 0; {
		r, size := utf8.DecodeLastRuneInString(s[:end])
		n += utf16Units(r)
		if n > max {
			return s[end:]
		}
		end -= size
	}
	return s
}
