//go:build windows

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

const jobHelperEnv = "METIS_TEST_JOB_HELPER"

// TestJobHelper is the metis stand-in for TestKillChildrenOnExit: it joins
// the job, starts one child normally and one outside the job, prints their
// pids and exits when its stdin closes.
func TestJobHelper(t *testing.T) {
	if os.Getenv(jobHelperEnv) == "" {
		t.Skip("helper process only")
	}
	if err := killChildrenOnExit(); err != nil {
		fmt.Printf("error %v\n", err)
		os.Exit(1)
	}
	// ping waits about 1 s per count: a child that lives long enough.
	in := exec.Command("ping", "-n", "60", "127.0.0.1")
	if err := in.Start(); err != nil {
		fmt.Printf("error %v\n", err)
		os.Exit(1)
	}
	out, outside, err := startOutsideJob("ping", "-n", "60", "127.0.0.1")
	if err != nil {
		fmt.Printf("error %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("pids %d %d %t\n", in.Process.Pid, out.Process.Pid, outside)
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// TestKillChildrenOnExit checks that a child of metis dies with metis, and
// that the browser opener, started outside the job, does not.
func TestKillChildrenOnExit(t *testing.T) {
	helper := exec.Command(os.Args[0], "-test.run=^TestJobHelper$")
	helper.Env = append(os.Environ(), jobHelperEnv+"=1")
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = helper.Process.Kill() })
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	f := strings.Fields(line)
	if len(f) != 4 || f[0] != "pids" {
		t.Fatalf("helper said %q", line)
	}
	outside := f[3] == "true"
	var hs [2]windows.Handle
	for i, s := range f[1:3] {
		pid, _ := strconv.Atoi(s)
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
		if err != nil {
			t.Fatalf("open pid %d: %v", pid, err)
		}
		t.Cleanup(func() {
			_ = windows.TerminateProcess(h, 1)
			_ = windows.CloseHandle(h)
		})
		hs[i] = h
	}
	_ = stdin.Close()
	_ = helper.Wait()
	if ev, _ := windows.WaitForSingleObject(hs[0], 5000); ev != windows.WAIT_OBJECT_0 {
		t.Error("child in the job still running after metis exited")
	}
	if !outside {
		// An outer job (the CI runner's, say) forbids leaving it.
		t.Skip("breakaway refused by an outer job; the opener runs inside metis's job")
	}
	if ev, _ := windows.WaitForSingleObject(hs[1], 0); ev != uint32(windows.WAIT_TIMEOUT) {
		t.Error("child started outside the job ended with metis")
	}
}
