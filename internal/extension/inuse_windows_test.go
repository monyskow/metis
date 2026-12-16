package extension

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

// loadAsImage puts a copy of a system DLL at path and maps it as an image,
// which locks the file as LOAD of an extension does, and returns the
// function that unmaps it; cleanup calls it too. Mapping it as a resource
// runs no code, so any DLL works whatever its architecture.
func loadAsImage(t *testing.T, path string) (unload func() error) {
	t.Helper()
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	dll, err := os.ReadFile(filepath.Join(system, "version.dll"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, dll, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_AS_IMAGE_RESOURCE)
	if err != nil {
		t.Fatal(err)
	}
	unload = sync.OnceValue(func() error { return windows.FreeLibrary(h) })
	t.Cleanup(func() { _ = unload() })
	return unload
}

// While a process has the old extension loaded, Add fails with ErrInUse,
// leaves the old extension and its .info as they were and no .old file;
// once it is unloaded, Add replaces it.
func TestAddLoadedOldCopyOnWindows(t *testing.T) {
	fts := fakeExtension("CPP", "623ee80e0b", "v2.0.1", "osx_arm64")
	client := fakeRepos(t, map[string][]byte{"extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz": fts})
	req := request(t, client, "fts")
	folder := writeOld(t, req)
	path := filepath.Join(folder, "fts.duckdb_extension")
	unload := loadAsImage(t, path)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	_, err = Add(context.Background(), req)
	if !errors.Is(err, ErrInUse) || !strings.Contains(err.Error(), "stop metis serve") {
		t.Fatalf("error %v, want ErrInUse telling to stop metis serve", err)
	}
	names := folderNames(t, req)
	if len(names) != 2 || names[0] != "fts.duckdb_extension" || names[1] != "fts.duckdb_extension.info" {
		t.Errorf("folder holds %v, want the old extension and its .info", names)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, old) {
		t.Errorf("old extension changed: %d bytes, %v", len(got), err)
	}
	if got, err := os.ReadFile(path + ".info"); err != nil || string(got) != "old" {
		t.Errorf("old .info is %q, %v", got, err)
	}

	if err := unload(); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(context.Background(), req); err != nil {
		t.Fatalf("Add after unloading: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, fts) {
		t.Errorf("extension not replaced: %d bytes, %v", len(got), err)
	}
	if names := folderNames(t, req); len(names) != 2 {
		t.Errorf("folder holds %v", names)
	}
}

// An old extension with the read-only attribute is not loaded, only not
// writable: Add still replaces it and leaves no .old file.
func TestAddReplacesReadOnlyOldCopyOnWindows(t *testing.T) {
	fts := fakeExtension("CPP", "623ee80e0b", "v2.0.1", "osx_arm64")
	client := fakeRepos(t, map[string][]byte{"extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz": fts})
	req := request(t, client, "fts")
	folder := writeOld(t, req)
	path := filepath.Join(folder, "fts.duckdb_extension")
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(context.Background(), req); err != nil {
		t.Fatalf("Add over a read-only old copy: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, fts) {
		t.Errorf("extension not replaced: %d bytes, %v", len(got), err)
	}
	if names := folderNames(t, req); len(names) != 2 {
		t.Errorf("folder holds %v, want the extension and its .info", names)
	}
}
