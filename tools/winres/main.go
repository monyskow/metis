// Command winres writes and checks the icon of metis.exe for
// scripts/build.sh:
//
//	go run ./tools/winres syso <goarch> <out.syso>   write the icon object
//	go run ./tools/winres check <metis.exe>          fail without an icon
//
// The icon is the metis mark that internal/uiserver renders from its
// embedded SVG, at iconSizes.
package main

import (
	"fmt"
	"image"
	"os"

	"github.com/monyskow/metis/internal/uiserver"
	"github.com/monyskow/metis/internal/winres"
)

// iconSizes are the images in the icon: the sizes Explorer and the
// taskbar ask for at 100% to 200% display scaling, and 256 px for large
// icon views.
var iconSizes = []int{16, 24, 32, 48, 64, 256}

const usage = `usage:
  winres syso <goarch> <out.syso>   write the metis icon as a COFF object
  winres check <file.exe>           fail when the file has no icon`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "winres:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 3 && args[0] == "syso" {
		return writeObject(args[1], args[2])
	}
	if len(args) == 2 && args[0] == "check" {
		return check(args[1])
	}
	return fmt.Errorf("bad arguments %q\n%s", args, usage)
}

func writeObject(goarch, path string) error {
	images := make([]*image.NRGBA, len(iconSizes))
	for i, size := range iconSizes {
		img, err := uiserver.RenderMark(size)
		if err != nil {
			return err
		}
		images[i] = img
	}
	object, err := winres.IconObject(goarch, images)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, object, 0o644); err != nil {
		return fmt.Errorf("write the icon object: %w", err)
	}
	return nil
}

func check(path string) error {
	sizes, err := winres.IconSizes(path)
	if err != nil {
		return fmt.Errorf("no icon: %w", err)
	}
	if len(sizes) != len(iconSizes) {
		return fmt.Errorf("%s has an icon of %v px, want %v px", path, sizes, iconSizes)
	}
	fmt.Printf("%s: icon %v px\n", path, sizes)
	return nil
}
