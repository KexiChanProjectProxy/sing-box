package option

import (
	"slices"
	"strconv"
	"strings"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
)

// EnableTimeRange is one daily window of a loadbalance member's enable_time,
// in minutes after midnight. End is at most 24*60. A window whose End is not
// after Start wraps past midnight: it runs from Start to midnight and from
// midnight to End.
type EnableTimeRange struct {
	Start int
	End   int
}

// Contains reports whether minute, in minutes after midnight, falls in the
// window. Start is inside the window and End is not.
func (r EnableTimeRange) Contains(minute int) bool {
	if r.Start < r.End {
		return minute >= r.Start && minute < r.End
	}
	return minute >= r.Start || minute < r.End
}

// ParseEnableTimeRange parses "HH:MM-HH:MM". The end may be "24:00", and an
// end before the start wraps past midnight. A window that starts where it
// ends is rejected, being either empty or the whole day; leave the member out
// of enable_time to enable it all day.
func ParseEnableTimeRange(value string) (EnableTimeRange, error) {
	startText, endText, found := strings.Cut(strings.TrimSpace(value), "-")
	if !found {
		return EnableTimeRange{}, E.New("invalid time range ", strconv.Quote(value), ": want HH:MM-HH:MM")
	}
	start, err := parseClock(startText, false)
	if err != nil {
		return EnableTimeRange{}, E.Cause(err, "invalid time range ", strconv.Quote(value))
	}
	end, err := parseClock(endText, true)
	if err != nil {
		return EnableTimeRange{}, E.Cause(err, "invalid time range ", strconv.Quote(value))
	}
	if start == end%(24*60) {
		return EnableTimeRange{}, E.New("invalid time range ", strconv.Quote(value), ": start and end are the same time")
	}
	return EnableTimeRange{Start: start, End: end}, nil
}

func parseClock(value string, allowMidnightEnd bool) (int, error) {
	value = strings.TrimSpace(value)
	hourText, minuteText, found := strings.Cut(value, ":")
	if !found || len(hourText) == 0 || len(hourText) > 2 || len(minuteText) != 2 || !allDigits(hourText) || !allDigits(minuteText) {
		return 0, E.New(strconv.Quote(value), " is not HH:MM")
	}
	hour, err := strconv.Atoi(hourText)
	if err != nil || hour < 0 {
		return 0, E.New(strconv.Quote(value), " is not HH:MM")
	}
	minute, err := strconv.Atoi(minuteText)
	if err != nil || minute < 0 || minute > 59 {
		return 0, E.New(strconv.Quote(value), " is not HH:MM")
	}
	if hour == 24 && minute == 0 && allowMidnightEnd {
		return 24 * 60, nil
	}
	if hour > 23 {
		return 0, E.New(strconv.Quote(value), " is not HH:MM")
	}
	return hour*60 + minute, nil
}

// ParseEnableTime parses the enable_time of a loadbalance and rejects a key
// that is not one of members, as latency_offset does, and a member with no
// window.
func ParseEnableTime(enableTime map[string][]string, members []string) (map[string][]EnableTimeRange, error) {
	if len(enableTime) == 0 {
		return nil, nil
	}
	parsed := make(map[string][]EnableTimeRange, len(enableTime))
	for tag, values := range enableTime {
		if !slices.Contains(members, tag) {
			return nil, E.New("enable_time: ", tag, " is not a member of the group")
		}
		if len(values) == 0 {
			return nil, E.New("enable_time: ", tag, " has no time range")
		}
		ranges := make([]EnableTimeRange, 0, len(values))
		for _, value := range values {
			r, err := ParseEnableTimeRange(value)
			if err != nil {
				return nil, E.Cause(err, "enable_time: ", tag)
			}
			ranges = append(ranges, r)
		}
		parsed[tag] = ranges
	}
	return parsed, nil
}

// LoadEnableTimeZone returns the time zone enable_time is read in: the local
// time zone when name is empty or "Local", a fixed offset for "+HH:MM" or
// "-HH:MM", and otherwise the IANA time zone of that name, such as
// "Asia/Shanghai" or "UTC".
func LoadEnableTimeZone(name string) (*time.Location, error) {
	switch name {
	case "", "Local":
		return time.Local, nil
	}
	if name[0] == '+' || name[0] == '-' {
		if strings.TrimSpace(name[1:]) != name[1:] {
			return nil, E.New("invalid enable_time_zone ", strconv.Quote(name))
		}
		offset, err := parseClock(name[1:], false)
		if err != nil {
			return nil, E.Cause(err, "invalid enable_time_zone ", strconv.Quote(name))
		}
		if name[0] == '-' {
			offset = -offset
		}
		return time.FixedZone(name, offset*60), nil
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		return nil, E.Cause(err, "invalid enable_time_zone ", strconv.Quote(name), " (a fixed offset such as \"+08:00\" needs no time zone database)")
	}
	return location, nil
}

func allDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}
