package rundb

import (
	"strconv"
	"strings"
)

const picoPerUSD = 1_000_000_000_000

// USD renders pico dollars as a plain decimal string.
func USD(p int64) string {
	whole, frac := p/picoPerUSD, p%picoPerUSD
	s := strconv.FormatInt(whole, 10)
	if frac == 0 {
		return s
	}
	f := strconv.FormatInt(frac+picoPerUSD, 10)[1:]
	return s + "." + strings.TrimRight(f, "0")
}
