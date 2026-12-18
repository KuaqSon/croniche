package main

import "syscall"

// setNotDumpable stops processes of the same user, jobs included, from
// ptracing the runner or reading /proc/<runner>/mem. A job loses the flag at exec.
func setNotDumpable() error {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
