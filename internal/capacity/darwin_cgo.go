//go:build darwin && cgo

package capacity

/*
#include <stdlib.h>
#include <sys/sysctl.h>
#include <mach/mach.h>

static int darwin_sample(double *load1, uint64_t *mem_total, uint64_t *mem_avail) {
	double avgs[1];
	if (getloadavg(avgs, 1) == 1) {
		*load1 = avgs[0];
	} else {
		*load1 = 0;
	}

	uint64_t total = 0;
	size_t sz = sizeof(total);
	if (sysctlbyname("hw.memsize", &total, &sz, NULL, 0) == 0) {
		*mem_total = total;
	} else {
		*mem_total = 0;
	}

	mach_port_t host = mach_host_self();
	vm_size_t page_size = 16384;
	host_page_size(host, &page_size);

	vm_statistics64_data_t vm;
	mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
	kern_return_t kr = host_statistics64(host, HOST_VM_INFO64, (host_info64_t)&vm, &count);
	mach_port_deallocate(mach_task_self(), host);
	if (kr != KERN_SUCCESS) {
		return (int)kr;
	}
	// vm_stat prints:
	//   Pages free        = vm.free_count - vm.speculative_count
	//   Pages speculative = vm.speculative_count
	//   Pages inactive    = vm.inactive_count
	//   Pages purgeable   = vm.purgeable_count
	// So free + speculative + inactive + purgeable == free_count + inactive_count + purgeable_count.
	uint64_t avail_pages = (uint64_t)vm.free_count + (uint64_t)vm.inactive_count + (uint64_t)vm.purgeable_count;
	*mem_avail = avail_pages * (uint64_t)page_size;
	return 0;
}
*/
import "C"

import "fmt"

func darwin(s *Sample) error {
	var load1 C.double
	var memTotal, memAvail C.uint64_t
	if kr := C.darwin_sample(&load1, &memTotal, &memAvail); kr != 0 {
		return fmt.Errorf("host_statistics64: kern_return %d", int(kr))
	}
	s.Load1 = float64(load1)
	s.MemTotalMB = int(uint64(memTotal) >> 20)
	s.MemAvailMB = int(uint64(memAvail) >> 20)
	if s.MemAvailMB > s.MemTotalMB {
		s.MemAvailMB = s.MemTotalMB
	}
	return nil
}
