// Package phone cleans up phone numbers typed by people and compares them
// the way WhatsApp does.
package phone

import "strings"

// Normalize keeps only the digits, so "+52 1 55-1234-5678", "52 55 1234 5678"
// and "(52) 5512345678" all become plain digits.
func Normalize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return strings.TrimLeft(b.String(), "0") // "00" international prefix
}

// mobilePrefixes are countries where the same mobile number can appear with or
// without an extra digit after the country code: Mexico (52 / 521) and
// Argentina (54 / 549).
var mobilePrefixes = map[string]string{"521": "52", "549": "54"}

// canonical removes the optional mobile digit so both forms compare equal.
func canonical(digits string) string {
	for long, short := range mobilePrefixes {
		// 13 digits = country code (2) + mobile digit (1) + 10-digit number.
		if strings.HasPrefix(digits, long) && len(digits) == len(long)+10 {
			return short + digits[len(long):]
		}
	}
	return digits
}

// Same reports whether two numbers belong to the same WhatsApp account.
func Same(a, b string) bool {
	a, b = Normalize(a), Normalize(b)
	return a != "" && canonical(a) == canonical(b)
}

// Display formats digits for people: "+5215512345678".
func Display(digits string) string {
	if digits == "" {
		return ""
	}
	return "+" + digits
}
