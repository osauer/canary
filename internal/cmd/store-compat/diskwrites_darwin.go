// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// diskWritesCounted says that this system counts a process's writes to disk.
const diskWritesCounted = true

// What proc_pid_rusage of libproc passes to the kernel, and where its answer
// (struct rusage_info_v4 of <sys/resource.h>) holds the two fields read here.
const (
	procInfoPIDRusage  = 9
	rusageInfoV4       = 4
	rusageInfoV4Size   = 296
	exitTimeOffset     = 88  // ri_proc_exit_abstime
	logicalWriteOffset = 232 // ri_logical_writes
	waitByPID          = 1   // P_PID
)

// diskWrites is the bytes macOS has charged to the process as written to disk
// since its start (ri_logical_writes), the counter its disk-write reports
// judge. exited is true for a process that has ended and is not reaped yet:
// the counter is then final.
func diskWrites(pid int) (written int64, exited bool, err error) {
	var info [rusageInfoV4Size]byte
	if _, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoPIDRusage, uintptr(pid), rusageInfoV4, 0, uintptr(unsafe.Pointer(&info[0])), 0); errno != 0 {
		return 0, false, fmt.Errorf("read what macOS counts as written by process %d: %w", pid, errno)
	}
	return int64(binary.NativeEndian.Uint64(info[logicalWriteOffset:])), binary.NativeEndian.Uint64(info[exitTimeOffset:]) != 0, nil
}

// diskWritesAtExit waits until the child has ended, leaves it for the caller
// to reap, and returns its final counter. Reaping it loses the counter.
func diskWritesAtExit(pid int) (int64, error) {
	var info [128]byte // siginfo_t, which is 104 bytes
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, waitByPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return 0, fmt.Errorf("wait for process %d to end: %w", pid, errno)
		}
		break
	}
	written, exited, err := diskWrites(pid)
	if err == nil && !exited {
		err = errors.New("the process was stopped, not ended, so its count of writes is not final")
	}
	return written, err
}
