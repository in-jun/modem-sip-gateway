package number

import (
	"errors"
	"strings"
	"testing"
)

func TestPlanOf(t *testing.T) {
	for in, want := range map[string]string{
		"+821012345678": "82", "+12125550100": "1", "+79161234567": "7", "+442071234567": "44",
		"+8613800138000": "86", "+85212345678": "852", "+351212345678": "351", "+97150123456": "971", "+4915112345678": "49",
	} {
		p, err := PlanOf(in, DefaultTrunkPrefix)
		if err != nil || p.CountryCode != want {
			t.Errorf("%s: %q, %v", in, p.CountryCode, err)
		}
	}
	for _, bad := range []string{"", "01012345678", "+", "+0821012345678", "+82-10-1234", "+1234567890123456", "+12"} {
		if _, err := PlanOf(bad, DefaultTrunkPrefix); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestInternational(t *testing.T) {
	p, _ := PlanOf("+821000000000", DefaultTrunkPrefix)
	for in, want := range map[string]string{
		"01012345678":   "+821012345678", // mobile
		"07012345678":   "+827012345678",
		"0212345678":    "+82212345678",
		"+821012345678": "+821012345678",
		"+12125550100":  "+12125550100",
		"114":           "114",      // a short code has no international form
		"15881234":      "15881234", // nor has a nationwide service number
		"":              "",
		"0":             "0",
		"Design@Home":   "Design@Home",
		"010-1234":      "010-1234",
	} {
		if got := p.International(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	us, _ := PlanOf("+12125550100", "1")
	if got := us.International("14155550123"); got != "+14155550123" {
		t.Errorf("got %q", got)
	}
	none, _ := PlanOf("+34912345678", "")
	if got := none.International("612345678"); got != "612345678" {
		t.Errorf("got %q", got)
	}
}

func TestDialable(t *testing.T) {
	for in, want := range map[string]string{
		"01012345678": "01012345678", "+821012345678": "+821012345678", "114": "114",
		"010-1234-5678": "01012345678", "+82 10": "", "+82-10-1234-5678": "+821012345678", "(02)123.4567": "021234567",
		// Local numbers take what the D command dials, but for the codes
		// of 3GPP TS 22.030, which end with "#".
		"*31#010-1234-5678": "*31#01012345678", "#31#01012345678": "#31#01012345678", "0101*2": "0101*2", "0101abc": "0101ABC",
		"**21*01012345678#": "", "##002#": "", "*#06#": "", "*123#": "", "#31#": "", "#": "",
	} {
		if got, err := Dialable(in); got != want || (err == nil) != (want != "") {
			t.Errorf("Dialable(%q) = %q, %v", in, got, err)
		}
	}
	// Names, modifiers, and a global number with more than digits.
	for _, in := range []string{"alice", "0101d", "0101F", "+82*10", "+8210#", "0101I", "0101>1", "0101;ext=1", "0101,2", "0101p2", "+8210123456789012", strings.Repeat("1", 33)} {
		if _, err := Dialable(in); !errors.Is(err, ErrNotNumber) {
			t.Errorf("Dialable(%q): %v", in, err)
		}
	}
	for _, in := range []string{"", "+", "-", "+()"} {
		if _, err := Dialable(in); !errors.Is(err, ErrIncomplete) {
			t.Errorf("Dialable(%q): %v", in, err)
		}
	}
}

// FuzzDialable checks that what is accepted is a string to dial and
// nothing else, and that it is accepted again as it is.
func FuzzDialable(f *testing.F) {
	for _, s := range []string{"+82 10", "+82-10-1234-5678", "(02)123.4567", "*31#010-1234-5678", "0101abc", "alice", "+", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out, err := Dialable(s)
		if err != nil {
			if out != "" {
				t.Fatalf("Dialable(%q) = %q with %v", s, out, err)
			}
			return
		}
		if again, err := Dialable(out); err != nil || again != out {
			t.Fatalf("Dialable(%q) = %q, and of that %q, %v", s, out, again, err)
		}
		if strings.Trim(strings.TrimPrefix(out, "+"), "0123456789*#ABC") != "" || out == "" || out == "+" || len(out) > 33 {
			t.Fatalf("Dialable(%q) = %q", s, out)
		}
	})
}
