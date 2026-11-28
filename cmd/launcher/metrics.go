package main

import (
	"bufio"
	"context"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"

	"google.golang.org/protobuf/types/known/durationpb"
)

// Hook stages recorded in `hook_latency` (FR-018): the install run and the
// pre-commit run the fixture commit triggers.
const (
	stageInstall   = "install"
	stagePreCommit = "pre-commit"
)

// timed runs f and records its wall-clock in the metric slot set.
func (a *attempt) timed(set func(*durationpb.Duration), f func() error) error {
	start := a.d.Now()
	err := f()
	set(durationpb.New(a.d.Now().Sub(start)))
	return err
}

func (a *attempt) setHookLatency(stage string) func(*durationpb.Duration) {
	return func(d *durationpb.Duration) {
		if a.metrics.HookLatency == nil {
			a.metrics.HookLatency = map[string]*durationpb.Duration{}
		}
		a.metrics.HookLatency[stage] = d
	}
}

// measure records the peak memory of the launcher and its children, the
// attempt directory's disk usage and the file system's inode count.
func (a *attempt) measure(ctx context.Context) {
	a.metrics.PeakMemoryBytes = peakMemoryBytes()
	a.metrics.PeakDiskBytes = diskBytes(ctx, a.root)
	a.metrics.PeakInodes = usedInodes(a.root)
}

// peakMemoryBytes is the larger of the launcher's own VmHWM and the peak
// resident set of any waited-for child (rusage ru_maxrss, kB on Linux).
func peakMemoryBytes() int64 {
	var ru syscall.Rusage
	peak := int64(0)
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &ru); err == nil {
		peak = ru.Maxrss * 1024
	}
	return max(peak, vmHWM("/proc/self/status"))
}

// vmHWM reads `VmHWM:` (kB) from a /proc status file; 0 when unavailable.
func vmHWM(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) >= 2 && fields[0] == "VmHWM:" {
			kb, _ := strconv.ParseInt(fields[1], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

// diskBytes is `du -sb` of dir; 0 when du is unavailable.
func diskBytes(ctx context.Context, dir string) int64 {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := procrun.Output(ctx, procrun.Options{}, procrun.NewDuProgram(), "-sb", dir)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.Fields(string(out) + " 0")[0], 10, 64)
	return n
}

// usedInodes is the file system's used inode count at dir (statfs).
func usedInodes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Files - st.Ffree)
}
