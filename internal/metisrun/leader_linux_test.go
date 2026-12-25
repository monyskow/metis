package metisrun

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const exitedMainThread = "stand-in-exited-main-thread"

// init plays a process whose main thread is gone while others go on. It is an
// init function because only those are sure to run on the main thread.
func init() {
	if len(os.Args) < 2 || os.Args[1] != exitedMainThread {
		return
	}
	go func() {
		time.Sleep(5 * time.Minute)
		os.Exit(0)
	}()
	// Unlike os.Exit, this ends only the thread that calls it.
	_, _, _ = syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

// A DuckDB that got SIGKILL can look like a zombie while its other threads
// still have the files open.
func TestLiveMembersWithoutMainThread(t *testing.T) {
	process := exec.Command(os.Args[0], exitedMainThread)
	isolate(process)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	pid := process.Process.Pid
	t.Cleanup(func() { _ = process.Wait() })
	killGroupAfterTest(t, pid) // runs before the Wait
	waitUntil(t, "end of the main thread", &output{}, func() bool {
		fields, err := statFields(pid)
		return err == nil && string(fields[statState]) == "Z"
	})
	if members, err := liveMembers(pid); err != nil || !slices.Equal(members, []int{pid}) {
		t.Errorf("members %v, %v; want %d, which still has threads", members, err, pid)
	}
	if err := EndLeftover(pid, leaderStart(t, pid), "unused"); err != nil {
		t.Error(err)
	}
	if members, err := liveMembers(pid); err != nil || len(members) != 0 {
		t.Errorf("members %v, %v; want none after the end", members, err)
	}
}

// A folder of links stands in for /proc/<pid>/fd, because a descriptor that
// fails needs a broken network drive.
func TestHasOpenWithBrokenDescriptors(t *testing.T) {
	files := t.TempDir()
	note := filepath.Join(files, "note.jsonl")
	if err := os.WriteFile(note, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(note)
	if err != nil {
		t.Fatal(err)
	}
	// Stat of anything below a link to itself fails with ELOOP.
	loop := filepath.Join(files, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	broken, brokenOther := filepath.Join(loop, "note.jsonl"), filepath.Join(loop, "other")

	tests := []struct {
		name    string
		targets []string // of the descriptors, in order
		open    bool
		err     string
	}{
		{"the note after a broken one", []string{broken, note}, true, ""},
		{"only a broken one", []string{broken, filepath.Join(files, "other")}, false, "too many levels"},
		// An error would mean that it was asked for with Stat, which can hang.
		{"a broken one with another name", []string{brokenOther}, false, ""},
		{"closed in the meantime", []string{filepath.Join(files, "gone", "note.jsonl")}, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for i, target := range tt.targets {
				if err := os.Symlink(target, filepath.Join(dir, string(rune('3'+i)))); err != nil {
					t.Fatal(err)
				}
			}
			open, err := hasOpen(dir, "note.jsonl", info)
			if open != tt.open {
				t.Errorf("open %v, want %v", open, tt.open)
			}
			if (err != nil) != (tt.err != "") || err != nil && !strings.Contains(err.Error(), tt.err) {
				t.Errorf("error %v, want %q", err, tt.err)
			}
		})
	}
}
