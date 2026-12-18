package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

// TestRunnerNotDumpable checks the flag in a child process: setting it here
// would hand this test binary's /proc entries to root for every later test.
func TestRunnerNotDumpable(t *testing.T) {
	if os.Getenv("CRONICHE_HELPER_DUMPABLE") == "1" {
		if err := setNotDumpable(); err != nil {
			fmt.Println("ERROR:", err)
			os.Exit(1)
		}
		v, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_GET_DUMPABLE, 0, 0)
		fmt.Printf("DUMPABLE=%d errno=%d\n", v, errno)
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunnerNotDumpable$")
	cmd.Env = append(os.Environ(), "CRONICHE_HELPER_DUMPABLE=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "DUMPABLE=0 errno=0") {
		t.Fatalf("err %v, output %q", err, out)
	}
}
