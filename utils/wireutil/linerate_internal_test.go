package wireutil

import "testing"

// The bucket takes 1 ms of the rate and at least two frames; the queue 100 ms of it and at least 16
// full frames, plus the bucket.
func TestLineRateSizes(t *testing.T) {
	for _, tc := range []struct {
		rate          string
		mtu           int
		bucket, queue uint32
	}{
		{"64kbit", 1450, 2936, 24224 + 2936},
		{"1544kbit", 1450, 2936, 24224 + 2936},
		{"10mbit", 1450, 2936, 125000 + 2936},
		{"100mbit", 1450, 12500, 1250000 + 12500},
		{"1gbit", 1450, 125000, 12500000 + 125000},
		{"10mbit", 9000, 18036, 125000 + 18036},
	} {
		rate, err := parseRate(tc.rate)
		if err != nil {
			t.Fatalf("parseRate(%s): %v", tc.rate, err)
		}
		if b, q := LineRateSizes(rate, tc.mtu); b != tc.bucket || q != tc.queue {
			t.Errorf("%s at MTU %d: bucket %d, queue %d; want %d, %d", tc.rate, tc.mtu, b, q, tc.bucket, tc.queue)
		}
	}
}

func TestValidateLineRate(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "100mbit": true, "1544kbit": true, "1.5gbit": true, "10mbps": true, "fast": false, "100": false, "1bit": false} {
		if err := ValidateLineRate(v); (err == nil) != ok {
			t.Errorf("ValidateLineRate(%q) = %v, want valid %t", v, err, ok)
		}
	}
}

// A node end or an uplink without a line rate keeps the alias and the digest it had before line rates
// existed, so an upgrade leaves its shaping alone; with one, the alias says which.
func TestShapingAlias(t *testing.T) {
	s := &Shaping{Delay: "20ms", Limit: 500}
	if got, want := shapingAlias("", s, 1450), shapingAliasPrefix+digest(s.String()); got != want {
		t.Errorf("without a line rate the alias is %q, want v1.0.0's %q", got, want)
	}
	if got := shapingString("", s); got != s.String() {
		t.Errorf("without a line rate the uplink's digest string is %q, want %q", got, s.String())
	}
	for _, tc := range []struct {
		lineRate string
		s        *Shaping
	}{{"", nil}, {"", s}, {"100mbit", nil}, {"1544kbit", s}} {
		d, lr, ok := carriedOf(shapingAlias(tc.lineRate, tc.s, 1450))
		if !ok || d != digest(tc.s.String()) || lr != tc.lineRate {
			t.Errorf("carriedOf(alias of %q, %v) = %q, %q, %t", tc.lineRate, tc.s, d, lr, ok)
		}
	}
	if _, _, ok := carriedOf("something else"); ok {
		t.Errorf("an alias that is not the daemon's reads as carried")
	}
	if shapingAlias("10mbit", s, 1450) == shapingAlias("10mbit", s, 9000) {
		t.Errorf("the alias does not follow the MTU, which sizes the bucket")
	}
}
