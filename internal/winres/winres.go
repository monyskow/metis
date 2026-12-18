// Package winres gives metis.exe its icon. IconObject writes a COFF object
// (a .syso file) with the icon as Windows resources, which the Go linker
// links into a Windows binary when the file sits in the main package's
// folder. IconSizes reads the icon back from a built .exe, so the build can
// fail when it is missing.
//
// The formats are the ones the Microsoft PE/COFF specification and the
// Win32 icon resource documentation describe: a resource directory tree in
// a .rsrc section, RT_ICON images and one RT_GROUP_ICON that lists them.
package winres

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
)

// Resource types and IDs.
const (
	typeIcon      = 3  // RT_ICON
	typeGroupIcon = 14 // RT_GROUP_ICON
	// groupIconID is the group icon's ID. Explorer shows the group icon
	// with the lowest ID as the file's icon, and there is only this one.
	groupIconID = 1
	// languageEnglishUS is the language of every resource, as rc.exe
	// writes by default. Windows falls back to it for other languages.
	languageEnglishUS = 0x0409
)

// pngMinSize is the smallest image stored as PNG. Windows reads PNG icon
// images at 256 px; smaller ones are stored as 32-bit bitmaps, which every
// Windows version reads at every size.
const pngMinSize = 256

// COFF values for the object.
const (
	sectionFlags        = 0x40000040 // IMAGE_SCN_CNT_INITIALIZED_DATA | IMAGE_SCN_MEM_READ
	symbolClassStatic   = 3          // IMAGE_SYM_CLASS_STATIC
	fileHeaderSize      = 20
	sectionHeaderSize   = 40
	relocationSize      = 10
	symbolSize          = 18
	directorySize       = 16 // IMAGE_RESOURCE_DIRECTORY
	directoryEntrySize  = 8  // IMAGE_RESOURCE_DIRECTORY_ENTRY
	dataEntrySize       = 16 // IMAGE_RESOURCE_DATA_ENTRY
	subdirectoryFlag    = 0x80000000
	resourceDirectoryPE = 2 // IMAGE_DIRECTORY_ENTRY_RESOURCE
)

// architecture is what the object needs per GOARCH: the COFF machine and
// the relocation type that stores an address relative to the image base
// (ADDR32NB), which a resource data entry holds.
type architecture struct {
	machine        uint16
	relocationType uint16
}

var architectures = map[string]architecture{
	"amd64": {machine: pe.IMAGE_FILE_MACHINE_AMD64, relocationType: 0x0003}, // IMAGE_REL_AMD64_ADDR32NB
	"arm64": {machine: pe.IMAGE_FILE_MACHINE_ARM64, relocationType: 0x0002}, // IMAGE_REL_ARM64_ADDR32NB
}

// resource is one leaf of the resource tree.
type resource struct {
	resourceType uint16
	id           uint16
	data         []byte
}

// IconObject returns a COFF object for goarch (amd64 or arm64) whose .rsrc
// section holds images as one icon. Each image must be square, 1 to 256 px,
// and the sizes must differ.
func IconObject(goarch string, images []*image.NRGBA) ([]byte, error) {
	arch, ok := architectures[goarch]
	if !ok {
		return nil, fmt.Errorf("GOARCH %q has no icon object, want amd64 or arm64", goarch)
	}
	resources, err := iconResources(images)
	if err != nil {
		return nil, err
	}
	section, relocations := resourceSection(resources)
	return coffObject(arch, section, relocations)
}

// iconResources encodes the images as RT_ICON resources with IDs 1, 2, ...
// and adds the RT_GROUP_ICON that lists them.
func iconResources(images []*image.NRGBA) ([]resource, error) {
	if len(images) == 0 {
		return nil, errors.New("no icon images")
	}
	var group bytes.Buffer
	// GRPICONDIR: reserved, type 1 (icon), image count.
	writeLE(&group, uint16(0), uint16(1), uint16(len(images)))
	resources := make([]resource, 0, len(images)+1)
	seen := map[int]bool{}
	for i, img := range images {
		size := img.Bounds().Dx()
		if size != img.Bounds().Dy() || size < 1 || size > 256 {
			return nil, fmt.Errorf("icon image %d is %v, want a square of 1 to 256 px", i, img.Bounds().Size())
		}
		if seen[size] {
			return nil, fmt.Errorf("two icon images of %d px", size)
		}
		seen[size] = true
		data, err := encodeIconImage(img)
		if err != nil {
			return nil, fmt.Errorf("encode the %d px icon image: %w", size, err)
		}
		id := uint16(i + 1)
		resources = append(resources, resource{resourceType: typeIcon, id: id, data: data})
		// GRPICONDIRENTRY: width and height (0 means 256), no palette,
		// reserved, 1 colour plane, 32 bits per pixel, data size, RT_ICON ID.
		side := uint8(size % 256)
		writeLE(&group, side, side, uint8(0), uint8(0), uint16(1), uint16(32), uint32(len(data)), id)
	}
	resources = append(resources, resource{resourceType: typeGroupIcon, id: groupIconID, data: group.Bytes()})
	return resources, nil
}

// encodeIconImage encodes one RT_ICON image: PNG from pngMinSize up, else
// a 32-bit DIB (BITMAPINFOHEADER, bottom-up BGRA rows, then the AND mask).
func encodeIconImage(img *image.NRGBA) ([]byte, error) {
	size := img.Bounds().Dx()
	if size >= pngMinSize {
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	// The AND mask has 1 bit per pixel, rows padded to 4 bytes. It is all
	// zero: the alpha channel of a 32-bit image decides what is drawn.
	maskRowSize := (size + 31) / 32 * 4
	pixelsSize := size * size * 4
	var buf bytes.Buffer
	// BITMAPINFOHEADER: header size, width, height of colour and mask
	// together, 1 plane, 32 bits per pixel, BI_RGB, image size, then
	// resolution and palette fields, unused.
	writeLE(&buf, uint32(40), int32(size), int32(2*size), uint16(1), uint16(32), uint32(0),
		uint32(pixelsSize+maskRowSize*size), int32(0), int32(0), uint32(0), uint32(0))
	bounds := img.Bounds()
	for y := bounds.Max.Y - 1; y >= bounds.Min.Y; y-- {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			c := img.NRGBAAt(x, y)
			buf.Write([]byte{c.B, c.G, c.R, c.A})
		}
	}
	buf.Write(make([]byte, maskRowSize*size))
	return buf.Bytes(), nil
}

// resourceSection lays out the resource tree (type, then ID, then
// language) and the data, and returns the section's bytes and the offsets
// of the data entries' address fields, which need a relocation each: they
// hold the data's offset in the section, and the linker adds the
// section's address. resources must be sorted by type, then ID, as the
// tree's entries must be.
func resourceSection(resources []resource) ([]byte, []uint32) {
	types := []uint16{}
	idsByType := map[uint16][]int{} // indexes into resources
	for i, r := range resources {
		if len(idsByType[r.resourceType]) == 0 {
			types = append(types, r.resourceType)
		}
		idsByType[r.resourceType] = append(idsByType[r.resourceType], i)
	}
	// Offsets: the root, one directory per type, one language directory
	// per resource, the data entries, then the data.
	offset := directorySize + directoryEntrySize*len(types)
	typeDirectory := map[uint16]int{}
	for _, t := range types {
		typeDirectory[t] = offset
		offset += directorySize + directoryEntrySize*len(idsByType[t])
	}
	languageDirectory := make([]int, len(resources))
	for i := range resources {
		languageDirectory[i] = offset
		offset += directorySize + directoryEntrySize
	}
	dataEntry := make([]int, len(resources))
	for i := range resources {
		dataEntry[i] = offset
		offset += dataEntrySize
	}
	dataOffset := make([]int, len(resources))
	for i, r := range resources {
		offset = align8(offset)
		dataOffset[i] = offset
		offset += len(r.data)
	}

	var section bytes.Buffer
	writeDirectory(&section, len(types))
	for _, t := range types {
		writeLE(&section, uint32(t), uint32(subdirectoryFlag|typeDirectory[t]))
	}
	for _, t := range types {
		writeDirectory(&section, len(idsByType[t]))
		for _, i := range idsByType[t] {
			writeLE(&section, uint32(resources[i].id), uint32(subdirectoryFlag|languageDirectory[i]))
		}
	}
	for i := range resources {
		writeDirectory(&section, 1)
		writeLE(&section, uint32(languageEnglishUS), uint32(dataEntry[i]))
	}
	relocations := make([]uint32, len(resources))
	for i, r := range resources {
		relocations[i] = uint32(section.Len())
		// IMAGE_RESOURCE_DATA_ENTRY: data address, size, code page, reserved.
		writeLE(&section, uint32(dataOffset[i]), uint32(len(r.data)), uint32(0), uint32(0))
	}
	for i, r := range resources {
		section.Write(make([]byte, dataOffset[i]-section.Len()))
		section.Write(r.data)
	}
	return section.Bytes(), relocations
}

// writeDirectory writes an IMAGE_RESOURCE_DIRECTORY with entries ID entries
// and no named ones.
func writeDirectory(buf *bytes.Buffer, entries int) {
	// Characteristics, time stamp, major and minor version, named entries,
	// ID entries.
	writeLE(buf, uint32(0), uint32(0), uint16(0), uint16(0), uint16(0), uint16(entries))
}

// coffObject wraps the section in a COFF object: the file header, one
// section header named .rsrc, the data, the relocations against the
// section's symbol, and a symbol table with that one symbol.
func coffObject(arch architecture, section []byte, relocations []uint32) ([]byte, error) {
	if len(relocations) > 0xffff {
		return nil, fmt.Errorf("%d relocations, a section holds at most 65535", len(relocations))
	}
	dataStart := fileHeaderSize + sectionHeaderSize
	relocationStart := dataStart + len(section)
	symbolStart := relocationStart + relocationSize*len(relocations)
	// The section symbol and its auxiliary record (a section definition).
	const symbolCount = 2

	var buf bytes.Buffer
	// IMAGE_FILE_HEADER: machine, sections, time stamp (0 keeps the build
	// reproducible), symbol table, symbols, no optional header, no flags.
	writeLE(&buf, arch.machine, uint16(1), uint32(0), uint32(symbolStart), uint32(symbolCount), uint16(0), uint16(0))
	// IMAGE_SECTION_HEADER: name, virtual size and address (0 in an
	// object), raw size and offset, relocations, line numbers, counts, flags.
	writeLE(&buf, sectionName(), uint32(0), uint32(0), uint32(len(section)), uint32(dataStart),
		uint32(relocationStart), uint32(0), uint16(len(relocations)), uint16(0), uint32(sectionFlags))
	buf.Write(section)
	for _, at := range relocations {
		// IMAGE_RELOCATION: offset in the section, symbol index 0, type.
		writeLE(&buf, at, uint32(0), arch.relocationType)
	}
	// IMAGE_SYMBOL: name, value 0 (the section's start), section 1, no
	// type, static, one auxiliary record.
	writeLE(&buf, sectionName(), uint32(0), int16(1), uint16(0), uint8(symbolClassStatic), uint8(1))
	// Auxiliary section definition: length, relocations, line numbers,
	// checksum, number, selection, 3 unused bytes.
	writeLE(&buf, uint32(len(section)), uint16(len(relocations)), uint16(0), uint32(0), uint16(0), uint8(0), [3]byte{})
	// String table: only its own size.
	writeLE(&buf, uint32(4))
	return buf.Bytes(), nil
}

func sectionName() [8]byte {
	var name [8]byte
	copy(name[:], ".rsrc")
	return name
}

func align8(n int) int {
	return (n + 7) &^ 7
}

// writeLE writes fixed-size values in little-endian order. bytes.Buffer
// does not fail, and every value here has a fixed size, so binary.Write
// cannot fail either.
func writeLE(buf *bytes.Buffer, values ...any) {
	for _, v := range values {
		if err := binary.Write(buf, binary.LittleEndian, v); err != nil {
			panic(fmt.Sprintf("winres: write %T: %v", v, err))
		}
	}
}

// IconSizes returns the sizes in px of the images of the first group icon
// in the Windows executable at path, the icon Explorer and the taskbar
// show. It fails when the file has no resources, no group icon, or a group
// icon that names a missing image.
func IconSizes(path string) ([]int, error) {
	file, err := pe.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = file.Close() }() // read only: nothing to lose
	section, base, err := resourceSectionOf(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	tree := resourceTree{data: section, base: base}
	group, err := tree.first(typeGroupIcon)
	if err != nil {
		return nil, fmt.Errorf("%s: group icon: %w", path, err)
	}
	if len(group) < 6 || binary.LittleEndian.Uint16(group[2:]) != 1 {
		return nil, fmt.Errorf("%s: the group icon is no GRPICONDIR", path)
	}
	count := int(binary.LittleEndian.Uint16(group[4:]))
	if count == 0 || len(group) < 6+14*count {
		return nil, fmt.Errorf("%s: the group icon lists %d images in %d bytes", path, count, len(group))
	}
	sizes := make([]int, count)
	for i := range count {
		entry := group[6+14*i:]
		size := int(entry[0])
		if size == 0 {
			size = 256
		}
		id := binary.LittleEndian.Uint16(entry[12:])
		if _, err := tree.find(typeIcon, id); err != nil {
			return nil, fmt.Errorf("%s: icon image %d (%d px): %w", path, id, size, err)
		}
		sizes[i] = size
	}
	return sizes, nil
}

// resourceSectionOf returns the bytes of the section that holds the
// resource directory, and the directory's address.
func resourceSectionOf(file *pe.File) ([]byte, uint32, error) {
	var directory pe.DataDirectory
	switch header := file.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		if header.NumberOfRvaAndSizes > resourceDirectoryPE {
			directory = header.DataDirectory[resourceDirectoryPE]
		}
	case *pe.OptionalHeader32:
		if header.NumberOfRvaAndSizes > resourceDirectoryPE {
			directory = header.DataDirectory[resourceDirectoryPE]
		}
	default:
		return nil, 0, errors.New("no PE optional header: not an executable")
	}
	if directory.VirtualAddress == 0 || directory.Size == 0 {
		return nil, 0, errors.New("no resources")
	}
	for _, s := range file.Sections {
		if directory.VirtualAddress < s.VirtualAddress || directory.VirtualAddress >= s.VirtualAddress+s.VirtualSize {
			continue
		}
		data, err := s.Data()
		if err != nil {
			return nil, 0, fmt.Errorf("read section %s: %w", s.Name, err)
		}
		return data[directory.VirtualAddress-s.VirtualAddress:], directory.VirtualAddress, nil
	}
	return nil, 0, fmt.Errorf("no section holds the resource directory at %#x", directory.VirtualAddress)
}

// resourceTree reads a resource directory tree; data starts at the root
// directory, whose address is base.
type resourceTree struct {
	data []byte
	base uint32
}

// first returns the data of the first resource of the given type, in its
// first language.
func (t resourceTree) first(resourceType uint16) ([]byte, error) {
	return t.lookup(resourceType, nil)
}

// find returns the data of the resource with the given type and ID, in its
// first language.
func (t resourceTree) find(resourceType, id uint16) ([]byte, error) {
	return t.lookup(resourceType, &id)
}

func (t resourceTree) lookup(resourceType uint16, id *uint16) ([]byte, error) {
	typeDirectory, err := t.entry(0, &resourceType, true)
	if err != nil {
		return nil, fmt.Errorf("type %d: %w", resourceType, err)
	}
	languageDirectory, err := t.entry(typeDirectory, id, true)
	if err != nil {
		return nil, fmt.Errorf("type %d: %w", resourceType, err)
	}
	dataEntry, err := t.entry(languageDirectory, nil, false)
	if err != nil {
		return nil, fmt.Errorf("type %d: %w", resourceType, err)
	}
	if int(dataEntry)+dataEntrySize > len(t.data) {
		return nil, errors.New("data entry out of the section")
	}
	address := binary.LittleEndian.Uint32(t.data[dataEntry:])
	size := binary.LittleEndian.Uint32(t.data[dataEntry+4:])
	start := int64(address) - int64(t.base)
	if start < 0 || start+int64(size) > int64(len(t.data)) {
		return nil, fmt.Errorf("data at %#x (%d bytes) out of the section", address, size)
	}
	return t.data[start : start+int64(size)], nil
}

// entry returns the offset an entry of the directory at offset points to:
// the one with the given ID, or the first when id is nil. subdirectory
// says whether it must point to a directory or to a data entry.
func (t resourceTree) entry(offset uint32, id *uint16, subdirectory bool) (uint32, error) {
	if int(offset)+directorySize > len(t.data) {
		return 0, errors.New("directory out of the section")
	}
	named := int(binary.LittleEndian.Uint16(t.data[offset+12:]))
	numbered := int(binary.LittleEndian.Uint16(t.data[offset+14:]))
	start := int(offset) + directorySize
	if start+directoryEntrySize*(named+numbered) > len(t.data) {
		return 0, errors.New("directory entries out of the section")
	}
	for i := range named + numbered {
		entry := t.data[start+directoryEntrySize*i:]
		name := binary.LittleEndian.Uint32(entry)
		target := binary.LittleEndian.Uint32(entry[4:])
		// Named entries come first; an ID lookup skips them.
		if id != nil && (i < named || name != uint32(*id)) {
			continue
		}
		if (target&subdirectoryFlag != 0) != subdirectory {
			return 0, errors.New("malformed resource directory")
		}
		return target &^ subdirectoryFlag, nil
	}
	if id != nil {
		return 0, fmt.Errorf("no entry %d", *id)
	}
	return 0, errors.New("empty directory")
}
