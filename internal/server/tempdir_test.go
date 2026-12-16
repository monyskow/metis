package server

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// holdTempEnv makes the test binary a serve stand-in: it makes a temp
// folder with newTempDir, prints its path and holds it until stdin closes
// or it is killed.
const holdTempEnv = "METIS_HOLD_TEMPDIR"

// holdRootEnv is the temp root the stand-in uses, as the test sets it.
const holdRootEnv = "METIS_HOLD_TEMPROOT"

func holdTempDir() int {
	root := os.Getenv(holdRootEnv)
	tempRoot = func() string { return root }
	t, err := newTempDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(t.path)
	_, _ = io.Copy(io.Discard, os.Stdin)
	t.remove()
	return 0
}

// mkTempDir makes a folder in root as a serve of the past would have left
// it: lock is the lock file's content, or no lock file when lock is nil;
// age backdates the folder and the file.
func mkTempDir(t *testing.T, root, name string, lock []byte, age time.Duration) string {
	t.Helper()
	d := filepath.Join(root, name)
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "duckdb_temp_storage-0.tmp"), []byte("spill"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if lock != nil {
		f := filepath.Join(d, lockName)
		if err := os.WriteFile(f, lock, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	return d
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// The sweep removes the folders of serves that are gone and nothing else:
// not a live serve's folder, however old, not one that may be starting,
// and not other names.
func TestSweepTempDirs(t *testing.T) {
	withTempDir(t)
	root := tempRoot()
	live, err := newTempDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(live.remove)
	hour := time.Now().Add(-time.Hour)
	if err := os.Chtimes(live.path, hour, hour); err != nil {
		t.Fatal(err)
	}
	pid := []byte("1234\n")
	dirs := map[string]bool{ // path -> kept
		live.path: true,
		mkTempDir(t, root, tempDirPrefix+"dead", pid, time.Second):          false,
		mkTempDir(t, root, tempDirPrefix+"deadold", pid, time.Hour):         false,
		mkTempDir(t, root, tempDirPrefix+"starting", []byte{}, time.Second): true,
		mkTempDir(t, root, tempDirPrefix+"emptyold", []byte{}, time.Hour):   false,
		mkTempDir(t, root, tempDirPrefix+"nolock", nil, time.Second):        true,
		mkTempDir(t, root, tempDirPrefix+"nolockold", nil, time.Hour):       false,
		mkTempDir(t, root, "metis-servefoo", pid, time.Hour):                true,
		mkTempDir(t, root, "other-"+tempDirPrefix+"x", pid, time.Hour):      true,
	}
	if runtime.GOOS != "windows" {
		target := mkTempDir(t, t.TempDir(), "target", pid, time.Hour)
		link := filepath.Join(root, tempDirPrefix+"link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		dirs[link] = true
		dirs[target] = true
	}
	sweepTempDirs(root, time.Now())
	for d, kept := range dirs {
		if exists(d) != kept {
			t.Errorf("%s: exists %v, want %v", filepath.Base(d), exists(d), kept)
		}
	}
	// The live serve still holds its lock after the sweep looked at it.
	if f, err := os.OpenFile(filepath.Join(live.path, lockName), os.O_RDWR, 0); err == nil {
		if tryLock(f) == nil {
			t.Error("the sweep took the live serve's lock")
		}
		_ = f.Close()
	}
}

// A serve in another process holds its folder while it runs; once it is
// killed, which no cleanup survives, the next start removes the folder.
func TestSweepAfterKill(t *testing.T) {
	withTempDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), holdTempEnv+"=1", holdRootEnv+"="+tempRoot())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("helper: %v", err)
	}
	held := strings.TrimSpace(line)

	mine, err := newTempDir() // sweeps: the helper is alive
	if err != nil {
		t.Fatal(err)
	}
	mine.remove()
	if !exists(held) {
		t.Fatal("the folder of a running serve was swept")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if !exists(held) {
		t.Fatal("the killed helper removed its folder; the test proves nothing")
	}
	mine, err = newTempDir()
	if err != nil {
		t.Fatal(err)
	}
	defer mine.remove()
	if exists(held) {
		t.Errorf("%s of a killed serve not swept", held)
	}
	if dirs := tempDirs(t); len(dirs) != 1 || dirs[0] != mine.path {
		t.Errorf("temp folders: %v, want only %s", dirs, mine.path)
	}
}
