// Package proc measures CPU time consumed by a process tree (local only).
package proc

import (
	"strconv"
	"strings"
	"time"
)

// parseCPU parses ps TIME: [[dd-]hh:]mm:ss[.ff]
func parseCPU(s string) time.Duration {
	days := 0
	if i := strings.Index(s, "-"); i >= 0 {
		days, _ = strconv.Atoi(s[:i])
		s = s[i+1:]
	}
	parts := strings.Split(s, ":")
	var secs float64
	for _, p := range parts {
		v, _ := strconv.ParseFloat(p, 64)
		secs = secs*60 + v
	}
	return time.Duration((float64(days)*86400 + secs) * float64(time.Second))
}
