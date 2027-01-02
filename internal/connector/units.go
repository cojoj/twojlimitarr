package connector

import (
	"errors"
	"strconv"
	"strings"
)

const GiB = 1 << 30

// Keep the decimal conversion exact to the byte, rounding down.
func ParseGiB(value string) (int64, error) {
	bad := errors.New("invalid GiB amount")
	whole, frac, dotted := strings.Cut(value, ".")
	n, err := strconv.ParseUint(whole, 10, 33)
	if err != nil || len(frac) > 9 || (dotted && frac == "") {
		return 0, bad
	}
	var part, scale int64 = 0, 1
	for _, digit := range frac {
		if digit < '0' || digit > '9' {
			return 0, bad
		}
		part = part*10 + int64(digit-'0')
		scale *= 10
	}
	return int64(n)*GiB + part*GiB/scale, nil
}
