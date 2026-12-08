//go:build darwin && cgo

package proc

/*
#include <libproc.h>
#include <mach/mach_time.h>
#include <stdlib.h>
#include <stdint.h>

static int darwin_has_children(int pid) {
	pid_t one[1];
	int n = proc_listchildpids((pid_t)pid, one, (int)sizeof(one));
	return n > 0 ? 1 : 0;
}

static int darwin_child_pids(int pid, pid_t *buf, int max_pids) {
	int n = proc_listchildpids((pid_t)pid, buf, max_pids * (int)sizeof(pid_t));
	if (n <= 0) {
		return 0;
	}
	return n / (int)sizeof(pid_t);
}

static int darwin_pid_cpu_ticks(int pid, uint64_t *ticks) {
	struct proc_taskinfo ti;
	int n = proc_pidinfo(pid, PROC_PIDTASKINFO, 0, &ti, (int)sizeof(ti));
	if (n != (int)sizeof(ti)) {
		return 0;
	}
	*ticks = ti.pti_total_user + ti.pti_total_system;
	return 1;
}

static void darwin_timebase(uint32_t *numer, uint32_t *denom) {
	mach_timebase_info_data_t tb;
	mach_timebase_info(&tb);
	*numer = tb.numer;
	*denom = tb.denom;
}
*/
import "C"

import (
	"sync"
	"time"
)

var (
	tbOnce  sync.Once
	tbNumer uint64
	tbDenom uint64
)

func machTimebase() (uint64, uint64) {
	tbOnce.Do(func() {
		var n, d C.uint32_t
		C.darwin_timebase(&n, &d)
		if d == 0 {
			n, d = 1, 1
		}
		tbNumer, tbDenom = uint64(n), uint64(d)
	})
	return tbNumer, tbDenom
}

// TreeCPU returns the total CPU time of root and all its descendants.
func TreeCPU(root int) (time.Duration, error) {
	if root <= 0 {
		return 0, nil
	}
	var totalTicks uint64
	seen := map[int]struct{}{root: {}}
	stack := []int{root}
	var childBuf [128]C.pid_t
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		var ticks C.uint64_t
		if C.darwin_pid_cpu_ticks(C.int(p), &ticks) != 0 {
			totalTicks += uint64(ticks)
		}
		n := int(C.darwin_child_pids(C.int(p), &childBuf[0], C.int(len(childBuf))))
		if n == len(childBuf) {
			// Process has >= 128 direct children: query exact count and allocate.
			need := int(C.proc_listchildpids(C.pid_t(p), nil, 0)) / int(C.sizeof_pid_t)
			if need > len(childBuf) {
				big := make([]C.pid_t, need+16)
				n = int(C.darwin_child_pids(C.int(p), &big[0], C.int(len(big))))
				for i := 0; i < n; i++ {
					cp := int(big[i])
					if _, ok := seen[cp]; !ok {
						seen[cp] = struct{}{}
						stack = append(stack, cp)
					}
				}
				continue
			}
		}
		for i := 0; i < n; i++ {
			cp := int(childBuf[i])
			if _, ok := seen[cp]; !ok {
				seen[cp] = struct{}{}
				stack = append(stack, cp)
			}
		}
	}
	numer, denom := machTimebase()
	// Avoid uint64 overflow when converting large tick counts: (ticks / denom) * numer + ((ticks % denom) * numer) / denom.
	ns := (totalTicks/denom)*numer + ((totalTicks%denom)*numer)/denom
	return time.Duration(ns), nil
}

// HasChildren reports whether pid has any child process (local only).
func HasChildren(pid int) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	return C.darwin_has_children(C.int(pid)) != 0, nil
}
