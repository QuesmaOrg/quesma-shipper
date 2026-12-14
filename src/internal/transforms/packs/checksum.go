package packs

import (
	"slices"
	"strings"
)

// Checksum-verified matchers exist because their shapes are otherwise far too common: eleven
// digits is a date or an id, eleven digits with a valid PESEL check digit is an identity
// number. These are the only rules allowed to be precise; everything else is tuned for recall.

func digitsOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// luhnValid implements the Luhn check used by payment card numbers; d must be digits only.
func luhnValid(d string) bool {
	sum := 0
	double := false
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if double {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		double = !double
	}
	return sum%10 == 0
}

// panValid decides whether a digit run is plausibly a payment card number, not merely Luhn-valid:
// Luhn alone passes roughly one in ten random digit runs. Three structural gates come first: card
// grouping, a real PAN length (13-16 or 19), and the issuer range, which carries most precision.
func panValid(s string) bool {
	groups := []int{0}
	sep := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			groups[len(groups)-1]++
			continue
		}
		if sep == 0 {
			sep = c
		} else if c != sep {
			return false // mixed separators: nobody writes a card that way
		}
		groups = append(groups, 0)
	}

	if len(groups) > 1 && !groupingIsCardShaped(groups) {
		return false
	}

	d := digitsOnly(s)
	switch len(d) {
	case 13, 14, 15, 16, 19:
	default:
		return false
	}

	switch d[0] {
	case '4', '5', '6':
	case '3':
		switch d[1] {
		case '0', '4', '6', '7', '8':
		default:
			return false
		}
	case '2':
		iin := int(d[0]-'0')*1000 + int(d[1]-'0')*100 + int(d[2]-'0')*10 + int(d[3]-'0')
		if iin < 2221 || iin > 2720 {
			return false
		}
	default:
		return false
	}

	return luhnValid(d)
}

func groupingIsCardShaped(groups []int) bool {
	return slices.Equal(groups, []int{4, 4, 4, 4}) ||
		slices.Equal(groups, []int{4, 6, 5}) ||
		slices.Equal(groups, []int{4, 4, 4, 4, 3})
}

// peselValid implements the Polish national identity number check digit.
func peselValid(s string) bool {
	d := digitsOnly(s)
	if len(d) != 11 {
		return false
	}
	weights := [10]int{1, 3, 7, 9, 1, 3, 7, 9, 1, 3}
	sum := 0
	for i := range 10 {
		sum += weights[i] * int(d[i]-'0')
	}
	check := (10 - sum%10) % 10
	if check != int(d[10]-'0') {
		return false
	}
	// A PESEL encodes a birth date, so an impossible month keeps the rule off numeric ids.
	month := int(d[2]-'0')*10 + int(d[3]-'0')
	switch {
	case month >= 1 && month <= 12, // 1900s
		month >= 21 && month <= 32, // 2000s
		month >= 41 && month <= 52, // 2100s
		month >= 61 && month <= 72, // 2200s
		month >= 81 && month <= 92: // 1800s
		return true
	}
	return false
}

// ibanCountryLen holds the exact ISO 13616 length for each registered IBAN country code.
var ibanCountryLen = func() (t [26][26]uint8) {
	lengths := map[string]uint8{
		"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28,
		"BA": 20, "BE": 16, "BG": 22, "BH": 22, "BI": 27, "BR": 29, "BY": 28,
		"CH": 21, "CR": 22, "CY": 28, "CZ": 24,
		"DE": 22, "DJ": 27, "DK": 18, "DO": 28,
		"EE": 20, "EG": 29, "ES": 24,
		"FI": 18, "FK": 18, "FO": 18, "FR": 27,
		"GB": 22, "GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28,
		"HN": 28, "HR": 21, "HU": 28,
		"IE": 22, "IL": 23, "IQ": 23, "IS": 26, "IT": 27,
		"JO": 30,
		"KW": 30, "KZ": 20,
		"LB": 28, "LC": 32, "LI": 21, "LT": 20, "LU": 20, "LV": 21, "LY": 25,
		"MC": 27, "MD": 24, "ME": 22, "MK": 19, "MN": 20, "MR": 27, "MT": 31, "MU": 30,
		"NI": 28, "NL": 18, "NO": 15,
		"OM": 23,
		"PK": 24, "PL": 28, "PS": 29, "PT": 25,
		"QA": 29,
		"RO": 24, "RS": 22, "RU": 33,
		"SA": 24, "SC": 31, "SD": 18, "SE": 24, "SI": 19, "SK": 24, "SM": 27, "SO": 23, "ST": 25, "SV": 28,
		"TL": 23, "TN": 24, "TR": 26,
		"UA": 29,
		"VA": 22, "VG": 24,
		"XK": 20,
		"YE": 30,
	}
	for cc, n := range lengths {
		t[cc[0]-'A'][cc[1]-'A'] = n
	}
	return t
}()

// ibanValid implements the ISO 13616 grouping, uniform-case, country-length, and mod-97 checks.
func ibanValid(s string) bool {
	var v [34]byte
	n := 0
	bbanDigits := 0
	hasUpper, hasLower := false, false
	spaced := false
	groupLen := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' {
			// Spaced IBANs use ISO 13616 four-character groups before the final group.
			if groupLen != 4 {
				return false
			}
			spaced = true
			groupLen = 0
			continue
		}
		if c >= 'a' && c <= 'z' {
			hasLower = true
			c -= 'a' - 'A'
		} else if c >= 'A' && c <= 'Z' {
			hasUpper = true
		} else if c < '0' || c > '9' {
			return false
		}
		if hasUpper && hasLower {
			return false
		}
		if n >= len(v) {
			return false
		}
		if c >= '0' && c <= '9' && n >= 4 {
			bbanDigits++
		}
		v[n] = c
		n++
		groupLen++
	}
	if spaced && (groupLen < 1 || groupLen > 4) {
		return false
	}
	if n < 15 || v[0] < 'A' || v[0] > 'Z' || v[1] < 'A' || v[1] > 'Z' || bbanDigits < 2 {
		return false
	}
	if int(ibanCountryLen[v[0]-'A'][v[1]-'A']) != n {
		return false
	}
	// Stream mod-97 over BBAN followed by country+check digits (A=10..Z=35).
	rem := 0
	for i := 0; i < n; i++ {
		c := v[(i+4)%n]
		if c >= '0' && c <= '9' {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			rem = (rem*100 + int(c-'A') + 10) % 97
		}
	}
	return rem == 1
}
