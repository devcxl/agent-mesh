package i18n

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FormatTimeOfDay renders a clock time with the active locale's 12/24-hour
// convention.
func FormatTimeOfDay(t time.Time) string {
	if Current() == ZhCN {
		return t.Format("15:04:05")
	}
	return t.Format("3:04:05 PM")
}

// FormatShortDateTime renders a compact date and time, used in list rows.
func FormatShortDateTime(t time.Time) string {
	if Current() == ZhCN {
		return t.Format("01-02 15:04")
	}
	return t.Format("Jan 2 15:04")
}

// FormatShortDateTimeSeconds is FormatShortDateTime with seconds, used for
// cache/checkpoint load timestamps.
func FormatShortDateTimeSeconds(t time.Time) string {
	if Current() == ZhCN {
		return t.Format("01-02 15:04:05")
	}
	return t.Format("Jan 2 15:04:05")
}

// FormatDateTime renders a full, unambiguous date and time.
func FormatDateTime(t time.Time) string {
	if Current() == ZhCN {
		return t.Format("2006-01-02 15:04:05")
	}
	return t.Format("Jan 2, 2006 3:04:05 PM")
}

// FormatDate renders a date without a time.
func FormatDate(t time.Time) string {
	if Current() == ZhCN {
		return t.Format("2006-01-02")
	}
	return t.Format("Jan 2, 2006")
}

// FormatRelative renders how long before now t happened.
func FormatRelative(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	delta := now.Sub(t)
	if delta < 0 {
		delta = 0
	}
	switch {
	case delta < time.Minute:
		return T("time.justNow")
	case delta < time.Hour:
		return T("time.minutesAgo", int(delta/time.Minute))
	case delta < 24*time.Hour:
		return T("time.hoursAgo", int(delta/time.Hour))
	default:
		return T("time.daysAgo", int(delta/(24*time.Hour)))
	}
}

// FormatNumber renders an integer with thousands separators; both supported
// locales group by three digits.
func FormatNumber(n int64) string {
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	digits := strconv.FormatInt(n, 10)
	if len(digits) <= 3 {
		return sign + digits
	}
	var b strings.Builder
	first := len(digits) % 3
	if first == 0 {
		first = 3
	}
	b.WriteString(digits[:first])
	for i := first; i < len(digits); i += 3 {
		b.WriteByte(',')
		b.WriteString(digits[i : i+3])
	}
	return sign + b.String()
}

// JoinSentence joins already-localized fragments with the locale's list
// separator and terminal punctuation.
func JoinSentence(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if Current() == ZhCN {
		return strings.Join(parts, "，") + "。"
	}
	return strings.Join(parts, ", ") + "."
}

// FormatBytes renders a byte count with binary units. Units are locale-neutral
// symbols, so both catalogs share the same output.
func FormatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	i := -1
	for value >= unit && i < len(units)-1 {
		value /= unit
		i++
	}
	if value >= 10 {
		return fmt.Sprintf("%.0f %s", value, units[i])
	}
	return fmt.Sprintf("%.1f %s", value, units[i])
}
