package automation

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CronSchedule represents a parsed 5-field cron expression evaluated in an IANA timezone.
type CronSchedule struct {
	Raw      string
	Timezone string
	loc      *time.Location
	minutes  [60]bool
	hours    [24]bool
	dom      [32]bool // 1..31
	months   [13]bool // 1..12
	dow      [7]bool  // 0..6 (Sunday=0)
	domWild  bool
	dowWild  bool
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

// ParseCron parses a 5-field cron expression (or @hourly/@daily/@weekly/@monthly alias)
// together with an IANA timezone name (defaults to UTC when empty).
func ParseCron(expr, tz string) (*CronSchedule, error) {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return nil, fmt.Errorf("cron expression is empty")
	}
	tz = strings.TrimSpace(tz)
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid IANA timezone %q: %w", tz, err)
	}

	norm := raw
	switch strings.ToLower(raw) {
	case "@hourly":
		norm = "0 * * * *"
	case "@daily", "@midnight":
		norm = "0 0 * * *"
	case "@weekly":
		norm = "0 0 * * 0"
	case "@monthly":
		norm = "0 0 1 * *"
	}

	fields := strings.Fields(norm)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression %q must have 5 fields (minute hour dom month dow)", raw)
	}

	cs := &CronSchedule{
		Raw:      raw,
		Timezone: tz,
		loc:      loc,
		// POSIX/Vixie cron treats stepped wildcards such as */1 as wild
		// for the DOM/DOW OR rule. Checking the first character preserves
		// that distinction from a restricted range or list.
		domWild: strings.HasPrefix(fields[2], "*"),
		dowWild: strings.HasPrefix(fields[4], "*"),
	}

	mins, err := parseCronField(fields[0], 0, 59, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron minute %q: %w", fields[0], err)
	}
	for v := range mins {
		cs.minutes[v] = true
	}

	hrs, err := parseCronField(fields[1], 0, 23, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron hour %q: %w", fields[1], err)
	}
	for v := range hrs {
		cs.hours[v] = true
	}

	doms, err := parseCronField(fields[2], 1, 31, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-month %q: %w", fields[2], err)
	}
	for v := range doms {
		cs.dom[v] = true
	}

	mons, err := parseCronField(fields[3], 1, 12, monthNames, false)
	if err != nil {
		return nil, fmt.Errorf("cron month %q: %w", fields[3], err)
	}
	for v := range mons {
		cs.months[v] = true
	}

	dows, err := parseCronField(fields[4], 0, 7, dowNames, true)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-week %q: %w", fields[4], err)
	}
	for v := range dows {
		cs.dow[v%7] = true
	}

	// Ensure at least one valid timestamp exists within 4 years (rejects Feb 30, etc.).
	if _, ok := cs.Next(time.Now().UTC()); !ok {
		return nil, fmt.Errorf("cron expression %q produces no valid calendar dates", raw)
	}
	return cs, nil
}

func parseCronField(field string, minVal, maxVal int, names map[string]int, wrap7 bool) (map[int]bool, error) {
	out := make(map[int]bool)
	parts := strings.Split(field, ",")
	for _, part := range parts {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			return nil, fmt.Errorf("empty list element")
		}
		step := 1
		rangeExpr := part
		if slash := strings.IndexByte(part, '/'); slash >= 0 {
			rangeExpr = part[:slash]
			stepStr := part[slash+1:]
			s, err := strconv.Atoi(stepStr)
			if err != nil || s <= 0 {
				return nil, fmt.Errorf("invalid step %q", stepStr)
			}
			step = s
		}

		var lo, hi int
		if rangeExpr == "*" {
			lo, hi = minVal, maxVal
			if wrap7 {
				hi = 6
			}
		} else if dash := strings.IndexByte(rangeExpr, '-'); dash >= 0 {
			var err error
			lo, err = parseCronAtom(rangeExpr[:dash], minVal, maxVal, names)
			if err != nil {
				return nil, err
			}
			hi, err = parseCronAtom(rangeExpr[dash+1:], minVal, maxVal, names)
			if err != nil {
				return nil, err
			}
			if hi < lo {
				return nil, fmt.Errorf("descending range %d-%d", lo, hi)
			}
		} else {
			v, err := parseCronAtom(rangeExpr, minVal, maxVal, names)
			if err != nil {
				return nil, err
			}
			if slash := strings.IndexByte(part, '/'); slash >= 0 {
				lo = v
				hi = maxVal
				if wrap7 {
					hi = 6
				}
			} else {
				lo, hi = v, v
			}
		}

		for v := lo; v <= hi; v += step {
			if wrap7 && v == 7 {
				out[0] = true
			} else {
				out[v] = true
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("field matched zero values")
	}
	return out, nil
}

func parseCronAtom(raw string, minVal, maxVal int, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[strings.ToLower(strings.TrimSpace(raw))]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %q out of range [%d..%d]", raw, minVal, maxVal)
	}
	return v, nil
}

func (c *CronSchedule) dayMatches(t time.Time) bool {
	domMatch := c.dom[t.Day()]
	dowMatch := c.dow[int(t.Weekday())]
	if c.domWild && c.dowWild {
		return true
	}
	if c.domWild {
		return dowMatch
	}
	if c.dowWild {
		return domMatch
	}
	// Standard POSIX/Vixie cron OR semantics when both DOM and DOW are restricted.
	return domMatch || dowMatch
}

// Next returns the first scheduled firing strictly after `after` (rounded up to the next whole minute).
func (c *CronSchedule) Next(after time.Time) (time.Time, bool) {
	t := after.In(c.loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.Add(4 * 366 * 24 * time.Hour)

	for t.Before(limit) {
		if !c.months[int(t.Month())] {
			// Advance to 00:00 of the 1st of next month.
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, c.loc)
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, c.loc)
			continue
		}
		if !c.hours[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, c.loc)
			continue
		}
		if !c.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		if prevHour := t.Add(-time.Hour).In(c.loc); prevHour.Format("2006-01-02T15:04") == t.In(c.loc).Format("2006-01-02T15:04") {
			t = t.Add(time.Minute)
			continue
		}
		return t.UTC(), true
	}
	return time.Time{}, false
}

// NextN returns up to `n` consecutive trigger timestamps strictly after `after`.
func (c *CronSchedule) NextN(after time.Time, n int) []time.Time {
	if n <= 0 {
		return nil
	}
	out := make([]time.Time, 0, n)
	cur := after
	seenWall := make(map[string]struct{}, n)
	for len(out) < n {
		nxt, ok := c.Next(cur)
		if !ok {
			break
		}
		wallKey := nxt.In(c.loc).Format("2006-01-02T15:04")
		if _, dup := seenWall[wallKey]; !dup {
			seenWall[wallKey] = struct{}{}
			out = append(out, nxt)
		}
		cur = nxt
	}
	return out
}

// MinIntervalSeconds estimates the minimum interval between consecutive firings across
// the next 64 firings starting from `from` (used to enforce `min_interval_seconds`).
func (c *CronSchedule) MinIntervalSeconds(from time.Time) int {
	times := c.NextN(from, 64)
	if len(times) < 2 {
		return 365 * 24 * 3600
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	minSec := int(times[1].Sub(times[0]).Seconds())
	for i := 2; i < len(times); i++ {
		d := int(times[i].Sub(times[i-1]).Seconds())
		if d < minSec {
			minSec = d
		}
	}
	if minSec < 0 {
		return 0
	}
	return minSec
}
