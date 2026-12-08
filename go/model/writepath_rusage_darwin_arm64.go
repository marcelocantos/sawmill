//go:build writepathlens && darwin && arm64

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"fmt"
	"os"
	"unsafe"
)

// RUSAGE_INFO_V4 from <libproc.h>. ri_logical_writes is the bytes this
// process has asked the kernel to write; ri_diskio_byteswritten is what
// has reached the device. The physical counter stays 0 while the kernel
// is still holding the pages.
const rusageInfoV4Flavor = 4

// rusageInfoV4 matches struct rusage_info_v4. Field order is the kernel's.
type rusageInfoV4 struct {
	uuid                      [16]byte
	userTime                  uint64
	systemTime                uint64
	pkgIdleWkups              uint64
	interruptWkups            uint64
	pageins                   uint64
	wiredSize                 uint64
	residentSize              uint64
	physFootprint             uint64
	procStartAbstime          uint64
	procExitAbstime           uint64
	childUserTime             uint64
	childSystemTime           uint64
	childPkgIdleWkups         uint64
	childInterruptWkups       uint64
	childPageins              uint64
	childElapsedAbstime       uint64
	diskioBytesRead           uint64
	diskioBytesWritten        uint64
	cpuTimeQoSDefault         uint64
	cpuTimeQoSMaintenance     uint64
	cpuTimeQoSBackground      uint64
	cpuTimeQoSUtility         uint64
	cpuTimeQoSLegacy          uint64
	cpuTimeQoSUserInitiated   uint64
	cpuTimeQoSUserInteractive uint64
	billedSystemTime          uint64
	servicedSystemTime        uint64
	logicalWrites             uint64
	lifetimeMaxPhysFootprint  uint64
	instructions              uint64
	cycles                    uint64
	billedEnergy              uint64
	servicedEnergy            uint64
	intervalMaxPhysFootprint  uint64
	runnableTime              uint64
}

//go:cgo_import_dynamic libc_proc_pid_rusage proc_pid_rusage "/usr/lib/libSystem.B.dylib"

func procPidRusage(pid int, flavor int, buf unsafe.Pointer) int

func readDiskWrites() (logical, physical uint64, err error) {
	var info rusageInfoV4
	rc := procPidRusage(os.Getpid(), rusageInfoV4Flavor, unsafe.Pointer(&info))
	if rc != 0 {
		return 0, 0, fmt.Errorf("proc_pid_rusage returned %d", rc)
	}
	return info.logicalWrites, info.diskioBytesWritten, nil
}
