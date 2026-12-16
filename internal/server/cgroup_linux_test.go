package server

import (
	"os"
	"path/filepath"
	"testing"
)

// writeFiles creates the files under a new temp root; it returns the root.
func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestCgroupMemoryLimit(t *testing.T) {
	const v1Unlimited = "9223372036854771712\n"
	tests := []struct {
		name  string
		files map[string]string
		want  uint64
	}{
		{"v2 number", map[string]string{
			"proc/self/cgroup":         "0::/\n",
			"sys/fs/cgroup/memory.max": "4294967296\n",
		}, 4 << 30},
		{"v2 max", map[string]string{
			"proc/self/cgroup":         "0::/\n",
			"sys/fs/cgroup/memory.max": "max\n",
		}, 0},
		{"v2 nested, the parent is lower", map[string]string{
			"proc/self/cgroup":                               "0::/app.slice/metis.scope\n",
			"sys/fs/cgroup/app.slice/memory.max":             "2147483648\n",
			"sys/fs/cgroup/app.slice/metis.scope/memory.max": "max\n",
		}, 2 << 30},
		{"v2 host path not mounted, the mount root counts", map[string]string{
			"proc/self/cgroup":         "0::/system.slice/docker-abc.scope\n",
			"sys/fs/cgroup/memory.max": "1073741824\n",
		}, 1 << 30},
		{"v1", map[string]string{
			"proc/self/cgroup":                                      "12:cpu,cpuacct:/docker/abc\n4:memory:/docker/abc\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes":            v1Unlimited,
			"sys/fs/cgroup/memory/docker/abc/memory.limit_in_bytes": "536870912\n",
		}, 512 << 20},
		{"v1 unlimited", map[string]string{
			"proc/self/cgroup":                           "4:memory:/\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes": v1Unlimited,
		}, 0},
		{"hybrid: v2 without the memory controller falls back to v1", map[string]string{
			"proc/self/cgroup": "4:memory:/user.slice\n0::/user.slice\n",
			"sys/fs/cgroup/memory/user.slice/memory.limit_in_bytes": "3221225472\n",
		}, 3 << 30},
		{"no limit files", map[string]string{
			"proc/self/cgroup": "0::/\n",
		}, 0},
		{"no /proc/self/cgroup", map[string]string{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cgroupMemoryLimit(writeFiles(t, tt.files))
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("limit = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestCgroupMemoryLimitBadFile(t *testing.T) {
	root := writeFiles(t, map[string]string{
		"proc/self/cgroup":         "0::/\n",
		"sys/fs/cgroup/memory.max": "lots\n",
	})
	if _, err := cgroupMemoryLimit(root); err == nil {
		t.Fatal("no error for a limit that is not a number")
	}
}
