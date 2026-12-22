package option

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseEnableTimeRange(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]EnableTimeRange{
		"08:00-18:00":   {8 * 60, 18 * 60},
		"22:00-02:30":   {22 * 60, 2*60 + 30},
		"0:05-24:00":    {5, 24 * 60},
		" 09:15 - 9:45": {9*60 + 15, 9*60 + 45},
	} {
		got, err := ParseEnableTimeRange(value)
		require.NoError(t, err, value)
		require.Equal(t, want, got, value)
	}
	for _, value := range []string{"", "08:00", "08:00-08:00", "00:00-24:00", "24:00-01:00", "8-9", "08:60-09:00", "08:00-25:00", "-1:00-02:00", "08:0-09:00", "+8:00-09:00", "08:+0-09:00", "08:00--0:00", "08:-0-09:00"} {
		_, err := ParseEnableTimeRange(value)
		require.Error(t, err, value)
	}
}

func TestEnableTimeRangeContains(t *testing.T) {
	t.Parallel()
	day := EnableTimeRange{8 * 60, 18 * 60}
	require.True(t, day.Contains(8*60))
	require.True(t, day.Contains(18*60-1))
	require.False(t, day.Contains(18*60))
	require.False(t, day.Contains(7*60+59))
	night := EnableTimeRange{22 * 60, 2 * 60}
	require.True(t, night.Contains(23*60))
	require.True(t, night.Contains(0))
	require.True(t, night.Contains(2*60-1))
	require.False(t, night.Contains(2*60))
	require.False(t, night.Contains(12*60))
	untilMidnight := EnableTimeRange{20 * 60, 24 * 60}
	require.True(t, untilMidnight.Contains(24*60-1))
	require.False(t, untilMidnight.Contains(0))
}

func TestParseEnableTimeChecksMembers(t *testing.T) {
	t.Parallel()
	_, err := ParseEnableTime(map[string][]string{"x": {"08:00-09:00"}}, []string{"a"})
	require.ErrorContains(t, err, "x is not a member")
	_, err = ParseEnableTime(map[string][]string{"a": {}}, []string{"a"})
	require.ErrorContains(t, err, "no time range")
	_, err = ParseEnableTime(map[string][]string{"a": {"bad"}}, []string{"a"})
	require.ErrorContains(t, err, "enable_time: a")
	parsed, err := ParseEnableTime(map[string][]string{"a": {"08:00-09:00", "20:00-21:00"}}, []string{"a", "b"})
	require.NoError(t, err)
	require.Len(t, parsed["a"], 2)
}

func TestLoadEnableTimeZone(t *testing.T) {
	t.Parallel()
	location, err := LoadEnableTimeZone("")
	require.NoError(t, err)
	require.Equal(t, time.Local, location)
	location, err = LoadEnableTimeZone("+08:00")
	require.NoError(t, err)
	_, offset := time.Date(2026, 1, 1, 0, 0, 0, 0, location).Zone()
	require.Equal(t, 8*3600, offset)
	location, err = LoadEnableTimeZone("-03:30")
	require.NoError(t, err)
	_, offset = time.Date(2026, 1, 1, 0, 0, 0, 0, location).Zone()
	require.Equal(t, -(3*3600 + 30*60), offset)
	location, err = LoadEnableTimeZone("UTC")
	require.NoError(t, err)
	require.Equal(t, "UTC", location.String())
	for _, name := range []string{"+8", "+25:00", "Not/AZone", "++8:00", "+-0:00", "+ 8:00"} {
		_, err = LoadEnableTimeZone(name)
		require.Error(t, err, name)
	}
}

func TestLoadBalanceCheckEnableTime(t *testing.T) {
	t.Parallel()
	options := LoadBalanceOutboundOptions{
		PrimaryOutbounds: []string{"a"},
		BackupOutbounds:  []string{"b"},
		EnableTime:       map[string][]string{"b": {"08:00-09:00"}},
		EnableTimeZone:   "+08:00",
	}
	require.NoError(t, options.Check())
	options.EnableTimeZone = "Nowhere/Zone"
	require.ErrorContains(t, options.Check(), "enable_time_zone")
	options.EnableTimeZone = ""
	options.EnableTime = map[string][]string{"c": {"08:00-09:00"}}
	require.ErrorContains(t, options.Check(), "c is not a member")
}

func TestLoadBalanceRuntimeOptionsKeepEnableTime(t *testing.T) {
	t.Parallel()
	options := LoadBalanceOutboundOptions{
		PrimaryOutbounds: []string{"a"},
		EnableTime:       map[string][]string{"a": {"08:00-09:00"}},
		EnableTimeZone:   "UTC",
	}
	runtime := options.RuntimeOptions()
	require.Equal(t, options.EnableTime, runtime.EnableTime)
	runtime.EnableTime["a"][0] = "changed"
	require.Equal(t, "08:00-09:00", options.EnableTime["a"][0], "RuntimeOptions must copy enable_time")
	back := options.WithRuntimeOptions(options.RuntimeOptions())
	require.Equal(t, options.EnableTime, back.EnableTime)
	require.Equal(t, "UTC", back.EnableTimeZone)
	require.NotNil(t, LoadBalanceOutboundOptions{PrimaryOutbounds: []string{"a"}}.RuntimeOptions().EnableTime)
	require.Nil(t, options.WithRuntimeOptions(LoadBalanceRuntimeOptions{EnableTime: map[string][]string{}}).EnableTime)
}
