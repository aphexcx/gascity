//go:build darwin && cgo

package processgroup

/*
#include <libproc.h>
#include <sys/proc_info.h>
#include <unistd.h>

static int current_task_faults(int *cow_faults, int *faults) {
	struct proc_taskinfo ti;
	int ret = proc_pidinfo(getpid(), PROC_PIDTASKINFO, 0, &ti, sizeof(ti));
	if (ret != (int)sizeof(ti)) {
		return -1;
	}
	*cow_faults = ti.pti_cow_faults;
	*faults = ti.pti_faults;
	return 0;
}
*/
import "C"

func currentTaskFaults() (cowFaults, totalFaults int64, ok bool) {
	var cow, total C.int
	if C.current_task_faults(&cow, &total) != 0 {
		return 0, 0, false
	}
	return int64(cow), int64(total), true
}
