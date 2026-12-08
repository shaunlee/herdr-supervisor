//go:build darwin && !cgo

package capacity

import (
	"bufio"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

func sysctl(name string) (string, error) {
	out, err := exec.Command("sysctl", "-n", name).Output()
	return strings.TrimSpace(string(out)), err
}

var vmStatRe = regexp.MustCompile(`^(.+?):\s+(\d+)\.?$`)

func darwin(s *Sample) error {
	if v, err := sysctl("vm.loadavg"); err == nil { // "{ 1.23 1.45 1.67 }"
		f := strings.Fields(strings.Trim(v, "{} "))
		if len(f) > 0 {
			s.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	if v, err := sysctl("hw.memsize"); err == nil {
		b, _ := strconv.ParseInt(v, 10, 64)
		s.MemTotalMB = int(b >> 20)
	}
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return err
	}
	pageSize := int64(16384)
	pages := map[string]int64{}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "page size of") {
			for _, f := range strings.Fields(line) {
				if n, err := strconv.ParseInt(f, 10, 64); err == nil {
					pageSize = n
				}
			}
			continue
		}
		if m := vmStatRe.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseInt(m[2], 10, 64)
			pages[m[1]] = n
		}
	}
	// "available" ≈ free + inactive + speculative + purgeable (file-backed reclaimable)
	avail := pages["Pages free"] + pages["Pages inactive"] + pages["Pages speculative"] + pages["Pages purgeable"]
	s.MemAvailMB = int(avail * pageSize >> 20)
	if s.MemAvailMB > s.MemTotalMB {
		s.MemAvailMB = s.MemTotalMB
	}
	return nil
}
