// Package diffstat counts added and removed lines between two versions of a file.
package diffstat

import (
	"bytes"
	"strings"
)

// MaxBytes is the largest input either side may be for a line count.
const MaxBytes = 4 << 20

const maxExactCells = 4_000_000

// Lines returns the lines added and removed going from old to new. ok is false
// when either side is binary or larger than MaxBytes.
func Lines(old, new []byte) (added, removed int, ok bool) {
	if len(old) > MaxBytes || len(new) > MaxBytes || isBinary(old) || isBinary(new) {
		return 0, 0, false
	}
	a := split(old)
	b := split(new)

	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	if len(a) == 0 || len(b) == 0 {
		return len(b), len(a), true
	}

	var common int
	if int64(len(a))*int64(len(b)) <= maxExactCells {
		common = lcsLen(a, b)
	} else {
		common = multisetCommon(a, b)
	}
	return len(b) - common, len(a) - common, true
}

func split(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	lines := strings.Split(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func isBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

func lcsLen(a, b []string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			switch {
			case a[i-1] == b[j-1]:
				cur[j] = prev[j-1] + 1
			case prev[j] >= cur[j-1]:
				cur[j] = prev[j]
			default:
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// multisetCommon bounds the common lines from above by ignoring order; used only
// when the exact table would be too large.
func multisetCommon(a, b []string) int {
	counts := make(map[string]int, len(a))
	for _, l := range a {
		counts[l]++
	}
	common := 0
	for _, l := range b {
		if counts[l] > 0 {
			counts[l]--
			common++
		}
	}
	return common
}
