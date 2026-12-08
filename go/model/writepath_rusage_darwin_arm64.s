//go:build writepathlens && darwin && arm64

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

#include "textflag.h"

TEXT ·procPidRusage(SB),NOSPLIT,$0-32
	MOVD	pid+0(FP), R0
	MOVD	flavor+8(FP), R1
	MOVD	buf+16(FP), R2
	BL	libc_proc_pid_rusage(SB)
	MOVD	R0, ret+24(FP)
	RET
