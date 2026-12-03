package daemon

import (
	"testing"
	"time"
)

func TestNetAction(t *testing.T) {
	s := time.Second
	cases := []struct {
		off, since time.Duration
		n          int
		want       string
	}{
		{30 * s, 0, 0, ""},                // grace period
		{61 * s, 0, 0, "reconnect"},       // first try ignores sinceLastAct
		{120 * s, 30 * s, 1, ""},          // too soon after last action
		{180 * s, 61 * s, 1, "reconnect"}, // second try
		{300 * s, 61 * s, 3, "radio"},     // every 4th: bounce radio
		{400 * s, 61 * s, 4, "reconnect"}, // cycle restarts
		{900 * s, 61 * s, 7, "radio"},
	}
	for _, c := range cases {
		if got := netAction(c.off, c.since, c.n); got != c.want {
			t.Errorf("netAction(%v,%v,%d)=%q want %q", c.off, c.since, c.n, got, c.want)
		}
	}
}
