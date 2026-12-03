package limiter

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// CPUs returns how many CPUs this process may use: the cgroup v2 CPU
// limit (cpu.max) rounded up when one is set, otherwise GOMAXPROCS.
// Go before 1.25 does not read the cgroup limit itself, so inside a
// container GOMAXPROCS reports every core on the node.
func CPUs() int {
	if n, ok := cgroupCPUs("/sys/fs/cgroup/cpu.max"); ok {
		return n
	}
	return runtime.GOMAXPROCS(0)
}

// cgroupCPUs parses a cgroup v2 cpu.max file ("<quota> <period>" or
// "max <period>").
func cgroupCPUs(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 || fields[0] == "max" {
		return 0, false
	}
	quota, err1 := strconv.ParseInt(fields[0], 10, 64)
	period, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 {
		return 0, false
	}
	n := int((quota + period - 1) / period)
	if n < 1 {
		n = 1
	}
	return n, true
}
