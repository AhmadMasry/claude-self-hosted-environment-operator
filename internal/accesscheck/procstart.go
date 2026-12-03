/*
Copyright 2026 Ahmad Masry.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package accesscheck

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// procRoot is where the kernel shows the processes of the container.
	procRoot = "/proc"
	// clockTicksPerSecond is USER_HZ, the unit of a process's start time in
	// /proc/<pid>/stat. Linux reports it as 100 on every architecture.
	clockTicksPerSecond = 100
	// startTimeField is the field of /proc/<pid>/stat that holds the start
	// time, counted from 1; startTimeIndex is its index among the fields
	// that follow the command name, which is field 2.
	startTimeField = 22
	startTimeIndex = startTimeField - 3
)

// runnerStart returns when the container's first process (PID 1: the runner,
// or the init that started it) was started, on the node's clock: the boot
// time from <procDir>/stat plus the start time in clock ticks from
// <procDir>/1/stat. The boot time has whole seconds, so the result can be up
// to a second early.
func runnerStart(procDir string) (time.Time, error) {
	ticks, err := readStartTicks(procDir)
	if err != nil {
		return time.Time{}, err
	}
	sys, err := os.ReadFile(filepath.Join(procDir, "stat"))
	if err != nil {
		return time.Time{}, err
	}
	boot, err := parseBootTime(string(sys))
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(boot, 0).Add(time.Duration(ticks) * (time.Second / clockTicksPerSecond)), nil
}

// runnerStartTicks returns when the container's first process was started, in
// clock ticks since the node booted, as the lock records it. It does not
// depend on the node's clock, and within one boot of the node two runner
// lives never share it; after a reboot the count starts again. A start at
// tick 0, which no container's process has, is an error.
func runnerStartTicks(procDir string) (int64, error) {
	ticks, err := readStartTicks(procDir)
	if err != nil {
		return 0, err
	}
	if ticks == 0 {
		return 0, errors.New("process stat: start time 0")
	}
	return int64(ticks), nil
}

// readStartTicks reads the start time of <procDir>/1/stat in clock ticks.
func readStartTicks(procDir string) (uint64, error) {
	stat, err := os.ReadFile(filepath.Join(procDir, "1", "stat"))
	if err != nil {
		return 0, err
	}
	return parseStartTicks(string(stat))
}

// parseStartTicks reads field 22 of a /proc/<pid>/stat line. The command
// name, field 2, is in parentheses and may itself hold spaces and
// parentheses, so the fields are counted from the last ")".
func parseStartTicks(stat string) (uint64, error) {
	_, rest, ok := strings.CutLast(stat, ")")
	if !ok {
		return 0, errors.New("process stat: no command name")
	}
	fields := strings.Fields(rest)
	if len(fields) <= startTimeIndex {
		return 0, fmt.Errorf("process stat: %d fields after the command name, want more than %d", len(fields), startTimeIndex)
	}
	ticks, err := strconv.ParseUint(fields[startTimeIndex], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("process stat: start time: %w", err)
	}
	if ticks > math.MaxInt64/uint64(time.Second/clockTicksPerSecond) {
		return 0, fmt.Errorf("process stat: start time %d out of range", ticks)
	}
	return ticks, nil
}

// parseBootTime reads the btime line of /proc/stat: the boot time in seconds
// since the epoch.
func parseBootTime(stat string) (int64, error) {
	for line := range strings.Lines(stat) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "btime" {
			continue
		}
		if len(fields) != 2 {
			return 0, errors.New("system stat: malformed btime line")
		}
		boot, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("system stat: btime: %w", err)
		}
		if boot <= 0 {
			return 0, fmt.Errorf("system stat: btime %d is not a time", boot)
		}
		return boot, nil
	}
	return 0, errors.New("system stat: no btime line")
}
