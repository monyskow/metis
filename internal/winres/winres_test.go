package winres

import (
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testImages(sizes ...int) []*image.NRGBA {
	images := make([]*image.NRGBA, len(sizes))
	for i, size := range sizes {
		img := image.NewNRGBA(image.Rect(0, 0, size, size))
		for y := range size {
			for x := range size {
				img.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 0x80, A: 0xff})
			}
		}
		images[i] = img
	}
	return images
}

// buildWindows links a minimal Windows program for goarch, with the
// object as a .syso file when it is not nil, and returns the .exe's path.
// It runs the real Go linker, which is what has to accept the object.
func buildWindows(t *testing.T, goarch string, object []byte) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go tool on PATH to link a Windows binary")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":  "module iconprobe\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if object != nil {
		if err := os.WriteFile(filepath.Join(dir, "rsrc_windows_"+goarch+".syso"), object, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(dir, "probe.exe")
	cmd := exec.Command(goTool, "build", "-o", exe, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH="+goarch, "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build for windows/%s: %v\n%s", goarch, err, out)
	}
	return exe
}

// TestIconObjectLinks links the object into a Windows binary for each
// architecture metis can build and reads the icon back, as
// scripts/build.sh does.
func TestIconObjectLinks(t *testing.T) {
	sizes := []int{16, 24, 32, 48, 64, 256}
	for _, goarch := range []string{"amd64", "arm64"} {
		t.Run(goarch, func(t *testing.T) {
			object, err := IconObject(goarch, testImages(sizes...))
			if err != nil {
				t.Fatal(err)
			}
			exe := buildWindows(t, goarch, object)
			got, err := IconSizes(exe)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, sizes) {
				t.Errorf("icon sizes %v, want %v", got, sizes)
			}
		})
	}
}

// TestIconSizesWithoutIcon is the check scripts/build.sh relies on: a
// Windows binary without the object has no icon, and IconSizes fails.
func TestIconSizesWithoutIcon(t *testing.T) {
	exe := buildWindows(t, "amd64", nil)
	if sizes, err := IconSizes(exe); err == nil {
		t.Fatalf("IconSizes of a binary without an icon: %v, want an error", sizes)
	}
}

func TestIconSizesNotPE(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not.exe")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := IconSizes(path); err == nil {
		t.Fatal("IconSizes of a non-PE file succeeded")
	}
}

func TestIconObjectRejects(t *testing.T) {
	tests := []struct {
		name   string
		goarch string
		images []*image.NRGBA
		want   string
	}{
		{"unknown arch", "386", testImages(16), "GOARCH"},
		{"no images", "amd64", nil, "no icon images"},
		{"not square", "amd64", []*image.NRGBA{image.NewNRGBA(image.Rect(0, 0, 16, 32))}, "square"},
		{"too large", "amd64", testImages(512), "square"},
		{"same size twice", "amd64", testImages(32, 32), "two icon images"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := IconObject(tt.goarch, tt.images)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want one with %q", err, tt.want)
			}
		})
	}
}

// TestBitmapImage checks the layout Windows expects of a 32-bit icon
// bitmap: a BITMAPINFOHEADER of double height, rows bottom-up in BGRA,
// then an all-zero AND mask.
func TestBitmapImage(t *testing.T) {
	img := testImages(16)[0]
	data, err := encodeIconImage(img)
	if err != nil {
		t.Fatal(err)
	}
	const header = 40
	mask := 16 * 4 // 16 rows of 4 bytes
	if len(data) != header+16*16*4+mask {
		t.Fatalf("%d bytes, want %d", len(data), header+16*16*4+mask)
	}
	if data[8] != 32 || data[14] != 32 {
		t.Errorf("height byte %d and bit count %d, want 32 and 32", data[8], data[14])
	}
	// The first pixel stored is the bottom-left one: x 0, y 15.
	if got, want := data[header:header+4], []byte{0x80, 15, 0, 0xff}; !slices.Equal(got, want) {
		t.Errorf("first stored pixel %v, want %v", got, want)
	}
	for _, b := range data[len(data)-mask:] {
		if b != 0 {
			t.Fatal("the AND mask is not all zero")
		}
	}
}

func TestLargeImageIsPNG(t *testing.T) {
	data, err := encodeIconImage(testImages(256)[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "\x89PNG") {
		t.Error("the 256 px image is not a PNG")
	}
}
