package phone

import "testing"

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"+52 55 1234 5678":    "525512345678",
		"52-1-55-1234-5678":   "5215512345678",
		"(52) 5512345678":     "525512345678",
		"0052 55 1234 5678":   "525512345678",
		"  +1 (415) 555-0100": "14155550100",
		"":                    "",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSame(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"+52 55 1234 5678", "5215512345678", true}, // Mexico with and without the 1
		{"525512345678", "+521 55 1234 5678", true},
		{"+54 9 11 1234 5678", "541112345678", true}, // Argentina with and without the 9
		{"+52 55 1234 5678", "+52 55 1234 5679", false},
		{"+14155550100", "1 415 555 0100", true},
		{"+14155550100", "", false},
	}
	for _, c := range cases {
		if got := Same(c.a, c.b); got != c.want {
			t.Errorf("Same(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
