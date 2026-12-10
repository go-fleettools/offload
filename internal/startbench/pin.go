package startbench

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-fleettools/offload/internal/agent"
)

// affinityMask is the cpu_set_t of sched_setaffinity(2) holding only cpu.
func affinityMask(cpu int) []uint64 {
	m := make([]uint64, cpu/64+1)
	m[cpu/64] = 1 << (uint(cpu) % 64)
	return m
}

// allowedCPUs reads Cpus_allowed_list from a /proc/<pid>/status file: the
// logical CPUs offload's lease pinned this process to.
func allowedCPUs(status string) ([]int, error) {
	f, err := os.Open(status)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "Cpus_allowed_list:"); ok {
			return agent.ParseCPUList(v)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%s has no Cpus_allowed_list", status)
}

// siblings reads cpuN/topology/thread_siblings_list under sysCPU.
func siblings(sysCPU string, cpu int) ([]int, error) {
	b, err := os.ReadFile(filepath.Join(sysCPU, fmt.Sprintf("cpu%d", cpu), "topology", "thread_siblings_list"))
	if err != nil {
		return nil, err
	}
	return agent.ParseCPUList(string(b))
}

// chooseCPU picks the lowest allowed CPU and says whether every SMT sibling of
// it is also owned by this run (then it stays idle: the lease is exclusive).
// A sibling outside the allowed set belongs to somebody else.
func chooseCPU(allowed []int, sib []int) (cpu int, siblingsOwned bool, others []int) {
	cpu = allowed[0]
	for _, a := range allowed {
		cpu = min(cpu, a)
	}
	own := map[int]bool{}
	for _, a := range allowed {
		own[a] = true
	}
	siblingsOwned = true
	for _, s := range sib {
		if s != cpu {
			others = append(others, s)
			if !own[s] {
				siblingsOwned = false
			}
		}
	}
	return cpu, siblingsOwned, others
}
