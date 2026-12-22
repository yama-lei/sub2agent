package workspace

// Five-field cron expressions (minute hour day month weekday), in UTC.

import (
	"strconv"
	"strings"
	"time"
)

type cron struct {
	minute, hour, day, month, weekday uint64 // bit n set: n matches
	anyDay, anyWeekday                bool
}

func parseCron(s string) (cron, error) {
	var c cron
	f := strings.Fields(s)
	if len(f) != 5 {
		return c, refuse("a schedule has five fields: minute hour day month weekday")
	}
	var err error
	for i, spec := range []struct {
		dst      *uint64
		min, max int
	}{{&c.minute, 0, 59}, {&c.hour, 0, 23}, {&c.day, 1, 31}, {&c.month, 1, 12}, {&c.weekday, 0, 7}} {
		if *spec.dst, err = cronField(f[i], spec.min, spec.max); err != nil {
			return c, err
		}
	}
	if c.weekday&(1<<7) != 0 { // 7 is Sunday too
		c.weekday |= 1
	}
	c.anyDay, c.anyWeekday = strings.HasPrefix(f[2], "*"), strings.HasPrefix(f[4], "*")
	return c, nil
}

func cronField(s string, min, max int) (uint64, error) {
	var out uint64
	for _, part := range strings.Split(s, ",") {
		rng, stepText, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepText)
			if err != nil || n < 1 {
				return 0, refuse("%q: bad step", part)
			}
			step = n
		}
		lo, hi := min, max
		if rng != "*" {
			a, b, isRange := strings.Cut(rng, "-")
			var err error
			if lo, err = strconv.Atoi(a); err != nil {
				return 0, refuse("%q is not a number", a)
			}
			hi = lo
			if hasStep {
				hi = max
			}
			if isRange {
				if hi, err = strconv.Atoi(b); err != nil {
					return 0, refuse("%q is not a number", b)
				}
			}
		}
		if lo < min || hi > max || lo > hi {
			return 0, refuse("%q is out of range %d-%d", part, min, max)
		}
		for v := lo; v <= hi; v += step {
			out |= 1 << v
		}
	}
	return out, nil
}

// next is the first matching minute after t; zero when none within five
// years (31 February).
func (c cron) next(t time.Time) time.Time {
	t = t.UTC().Truncate(time.Minute).Add(time.Minute)
	end := t.AddDate(5, 0, 0)
	for t.Before(end) {
		day := c.day&(1<<t.Day()) != 0
		weekday := c.weekday&(1<<int(t.Weekday())) != 0
		// As cron: with both restricted, either one matches.
		ok := day && weekday
		if !c.anyDay && !c.anyWeekday {
			ok = day || weekday
		}
		switch {
		case c.month&(1<<int(t.Month())) == 0:
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !ok:
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
		case c.hour&(1<<t.Hour()) == 0:
			t = t.Truncate(time.Hour).Add(time.Hour)
		case c.minute&(1<<t.Minute()) == 0:
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}
