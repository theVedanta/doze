package daemon

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the board image may lack zoneinfo
)

// Cron is a parsed 5-field cron expression (minute hour day-of-month month day-of-week).
type Cron struct {
	min, hour, dom, month, dow uint64
	domStar, dowStar           bool
}

var cronAliases = map[string]string{
	"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *",
	"@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *",
}

var monthNames = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
var dowNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// ParseCron parses "m h dom mon dow" (with *, lists, ranges, steps, month/day names)
// or one of @hourly @daily @midnight @weekly @monthly @yearly @annually.
func ParseCron(s string) (*Cron, error) {
	s = strings.TrimSpace(s)
	if a, ok := cronAliases[strings.ToLower(s)]; ok {
		s = a
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return nil, fmt.Errorf("cron %q: want 5 fields (minute hour day-of-month month day-of-week) or @daily/@hourly/@weekly", s)
	}
	c := &Cron{}
	var err error
	if c.min, _, err = parseCronField(f[0], 0, 59, nil, "minute"); err != nil {
		return nil, err
	}
	if c.hour, _, err = parseCronField(f[1], 0, 23, nil, "hour"); err != nil {
		return nil, err
	}
	if c.dom, c.domStar, err = parseCronField(f[2], 1, 31, nil, "day-of-month"); err != nil {
		return nil, err
	}
	if c.month, _, err = parseCronField(f[3], 1, 12, monthNames, "month"); err != nil {
		return nil, err
	}
	if c.dow, c.dowStar, err = parseCronField(f[4], 0, 7, dowNames, "day-of-week"); err != nil {
		return nil, err
	}
	if c.dow&(1<<7) != 0 { // 7 = Sunday
		c.dow |= 1
	}
	c.dow &= 0x7f
	return c, nil
}

func cronNum(s string, lo, hi int, names []string, what string) (int, error) {
	if names != nil {
		for i, n := range names {
			if strings.EqualFold(s, n) {
				return i + lo, nil
			}
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("cron %s: bad value %q", what, s)
	}
	if n < lo || n > hi {
		return 0, fmt.Errorf("cron %s: %d out of range %d-%d", what, n, lo, hi)
	}
	return n, nil
}

func parseCronField(f string, lo, hi int, names []string, what string) (bits uint64, star bool, err error) {
	star = strings.HasPrefix(f, "*")
	for _, part := range strings.Split(f, ",") {
		if part == "" {
			return 0, false, fmt.Errorf("cron %s: empty list item", what)
		}
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			step, err = strconv.Atoi(stepS)
			if err != nil || step <= 0 {
				return 0, false, fmt.Errorf("cron %s: bad step %q", what, stepS)
			}
		}
		a, b := lo, hi
		switch {
		case rng == "*":
		case strings.Contains(rng, "-"):
			x, y, _ := strings.Cut(rng, "-")
			if a, err = cronNum(x, lo, hi, names, what); err != nil {
				return 0, false, err
			}
			if b, err = cronNum(y, lo, hi, names, what); err != nil {
				return 0, false, err
			}
			if a > b {
				return 0, false, fmt.Errorf("cron %s: range %q is backwards", what, rng)
			}
		default:
			if a, err = cronNum(rng, lo, hi, names, what); err != nil {
				return 0, false, err
			}
			if hasStep {
				b = hi // "a/n" means a through the max
			} else {
				b = a
			}
		}
		for v := a; v <= b; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, star, nil
}

func (c *Cron) dayMatch(w time.Time) bool {
	dom := c.dom&(1<<uint(w.Day())) != 0
	dow := c.dow&(1<<uint(w.Weekday())) != 0
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dow
	case c.dowStar:
		return dom
	}
	return dom || dow // both restricted: either matches (vixie cron)
}

// Next returns the first fire time strictly after t, evaluated on the wall clock of t's
// location. A wall time that does not exist (spring-forward gap) is skipped; one that
// occurs twice (fall-back) fires once, at its first occurrence. The zero time means
// nothing matches within five years (e.g. "0 0 31 2 *").
func (c *Cron) Next(t time.Time) time.Time {
	loc := t.Location()
	lt := t.In(loc)
	// Search in naive wall-clock space (UTC fields = local wall fields).
	w := time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), 0, 0, time.UTC).Add(time.Minute)
	end := w.AddDate(5, 0, 0)
	for w.Before(end) {
		switch {
		case c.month&(1<<uint(w.Month())) == 0:
			w = time.Date(w.Year(), w.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !c.dayMatch(w):
			w = time.Date(w.Year(), w.Month(), w.Day()+1, 0, 0, 0, 0, time.UTC)
		case c.hour&(1<<uint(w.Hour())) == 0:
			w = time.Date(w.Year(), w.Month(), w.Day(), w.Hour()+1, 0, 0, 0, time.UTC)
		case c.min&(1<<uint(w.Minute())) == 0:
			w = w.Add(time.Minute)
		default:
			cand := time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), 0, 0, loc)
			if cand.Hour() == w.Hour() && cand.Minute() == w.Minute() && cand.After(t) {
				return cand
			}
			w = w.Add(time.Minute)
		}
	}
	return time.Time{}
}
