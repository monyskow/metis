package uiserver

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"strings"
	"testing"
)

// TestStaticLogoMatchesDocs keeps the logo copies metis serves equal to
// docs/logo, the logo's source: go:embed cannot reach docs/ from here.
func TestStaticLogoMatchesDocs(t *testing.T) {
	for _, name := range []string{"metis-logo.svg", "metis-mark.svg"} {
		want, err := os.ReadFile("../../docs/logo/" + name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := staticFiles.ReadFile("static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("internal/uiserver/static/%s differs from docs/logo/%s; copy it again", name, name)
		}
	}
}

func readMark(t *testing.T) *mark {
	t.Helper()
	source, err := staticFiles.ReadFile("static/metis-mark.svg")
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseMark(source)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseMark(t *testing.T) {
	m := readMark(t)
	if m.viewSize != 32 {
		t.Errorf("viewBox side %v, want 32", m.viewSize)
	}
	if want := (color.NRGBA{R: 0x1f, G: 0x23, B: 0x28, A: 0xff}); m.color != want {
		t.Errorf("colour %v, want %v", m.color, want)
	}
	if len(m.discs) != 2 || len(m.strokes) != 1 {
		t.Fatalf("%d discs and %d strokes, want 2 and 1", len(m.discs), len(m.strokes))
	}
	// The orbit is centred on the planet and open at the top, where the
	// moon is: from the right end it runs clockwise for about 220 degrees.
	orbit := m.strokes[0]
	if math.Abs(orbit.cx-14.5) > 0.05 || math.Abs(orbit.cy-17.5) > 0.05 || orbit.radius != 12.5 {
		t.Errorf("orbit centre (%v, %v) radius %v, want (14.5, 17.5) and 12.5", orbit.cx, orbit.cy, orbit.radius)
	}
	if degrees := orbit.sweep * 180 / math.Pi; degrees < 215 || degrees > 225 {
		t.Errorf("orbit sweep %.1f degrees, want about 220", degrees)
	}
	if orbit.halfWidth != 1.25 {
		t.Errorf("orbit half width %v, want 1.25", orbit.halfWidth)
	}
}

func TestParseMarkRejects(t *testing.T) {
	const head = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><style>svg { color: #1f2328; }</style>`
	for name, svg := range map[string]string{
		"another element": head + `<rect x="0" y="0" width="4" height="4" fill="currentColor"/></svg>`,
		"butt cap":        head + `<path d="M26 13 A12 12 0 1 1 3 13" fill="none" stroke="currentColor" stroke-width="2"/></svg>`,
		"elliptic arc":    head + `<path d="M26 13 A12 10 0 1 1 3 13" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>`,
		"two segments":    head + `<path d="M26 13 A12 12 0 1 1 3 13 L 4 4" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>`,
		"fixed colour":    head + `<circle cx="4" cy="4" r="2" fill="#000"/></svg>`,
		"no colour":       `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><circle cx="4" cy="4" r="2" fill="currentColor"/></svg>`,
		"wide viewBox":    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 119 32"><style>svg { color: #1f2328; }</style><circle cx="4" cy="4" r="2" fill="currentColor"/></svg>`,
		"no shapes":       head + `</svg>`,
	} {
		if _, err := parseMark([]byte(svg)); err == nil {
			t.Errorf("%s: parsed without an error", name)
		}
	}
}

// TestRenderMark checks pixels of the rendered mark at points of the
// drawing, in viewBox units.
func TestRenderMark(t *testing.T) {
	m := readMark(t)
	const size = 160
	img := m.render(size)
	unit := size * iconMarkShare / m.viewSize
	offset := size * (1 - iconMarkShare) / 2
	at := func(x, y float64) color.NRGBA {
		return img.NRGBAAt(int(offset+x*unit), int(offset+y*unit))
	}
	for _, tc := range []struct {
		name string
		x, y float64
		want color.NRGBA
	}{
		{"planet", 14.5, 17.5, m.color},
		{"moon", 23.3, 8.7, m.color},
		{"orbit bottom", 14.5, 30, m.color},
		{"orbit left end", 2.75, 13.22, m.color},
		{"gap at the top of the orbit", 14.5, 5, iconBackground},
		{"between planet and orbit", 14.5, 27.5, iconBackground},
		{"corner", -4, -4, iconBackground},
	} {
		if got := at(tc.x, tc.y); got != tc.want {
			t.Errorf("%s (%v, %v): %v, want %v", tc.name, tc.x, tc.y, got, tc.want)
		}
	}
}

func TestAppIcons(t *testing.T) {
	icons, err := appIcons()
	if err != nil {
		t.Fatal(err)
	}
	for iconURL, size := range map[string]int{appIconPath: 192, iconPath: 512} {
		icon := icons[iconURL]
		if icon.contentType != "image/png" {
			t.Errorf("%s: Content-Type %q", iconURL, icon.contentType)
		}
		checkPNG(t, iconURL, icon.data, size)
	}
	favicon := icons[faviconPath]
	if favicon.contentType != "image/x-icon" {
		t.Errorf("%s: Content-Type %q", faviconPath, favicon.contentType)
	}
	for i, data := range readICO(t, favicon.data) {
		checkPNG(t, faviconPath, data, faviconSizes[i])
	}
}

// readICO returns the images of an .ico file and checks its directory.
func readICO(t *testing.T, data []byte) [][]byte {
	t.Helper()
	var header struct{ Reserved, Type, Count uint16 }
	reader := bytes.NewReader(data)
	if err := binary.Read(reader, binary.LittleEndian, &header); err != nil {
		t.Fatal(err)
	}
	if header.Reserved != 0 || header.Type != 1 || int(header.Count) != len(faviconSizes) {
		t.Fatalf("ICO header %+v, want type 1 and %d images", header, len(faviconSizes))
	}
	images := make([][]byte, header.Count)
	for i := range images {
		var entry struct {
			Width, Height, Colors, Reserved uint8
			Planes, BitCount                uint16
			Size, Offset                    uint32
		}
		if err := binary.Read(reader, binary.LittleEndian, &entry); err != nil {
			t.Fatal(err)
		}
		if int(entry.Width) != faviconSizes[i] || entry.Height != entry.Width {
			t.Errorf("ICO image %d is %dx%d, want %d", i, entry.Width, entry.Height, faviconSizes[i])
		}
		end := int(entry.Offset) + int(entry.Size)
		if end > len(data) {
			t.Fatalf("ICO image %d ends at %d, past the file's %d bytes", i, end, len(data))
		}
		images[i] = data[entry.Offset:end]
	}
	return images
}

func checkPNG(t *testing.T, name string, data []byte, size int) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	if got := img.Bounds(); got != image.Rect(0, 0, size, size) {
		t.Errorf("%s: bounds %v, want %dx%d", name, got, size, size)
	}
	// Near the centre is the planet, in the mark's dark colour.
	planet := img.At(size/2, size/2+size/20)
	r, g, b, _ := planet.RGBA()
	if r>>8 > 0x40 || g>>8 > 0x40 || b>>8 > 0x40 {
		t.Errorf("%s: the centre is not the mark's dark planet: %v", name, planet)
	}
}

// TestUIStylesheetUsesLogo checks that ui.css paints the logo files metis
// serves, for the light and the dark theme.
func TestUIStylesheetUsesLogo(t *testing.T) {
	css, err := staticFiles.ReadFile("static/ui.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`img[alt="Duck-UI"] {`,
		`mask: url("` + MarkURL + `")`,
		`img[alt="Duck-UI"].h-14 {`,
		`mask-image: url("` + LogoURL + `")`,
		`.dark img[alt="Duck-UI"] {`,
		`:not(.font-mono, img[alt="Duck-UI"])`,
	} {
		if !strings.Contains(string(css), want) {
			t.Errorf("static/ui.css has no %q", want)
		}
	}
}

// TestRenderMarkExported checks the exported renderer that tools/winres uses for
// the icon of metis.exe: the favicon's drawing, and an error for no size.
func TestRenderMarkExported(t *testing.T) {
	got, err := RenderMark(32)
	if err != nil {
		t.Fatal(err)
	}
	if want := readMark(t).render(32); !bytes.Equal(got.Pix, want.Pix) {
		t.Error("RenderMark(32) differs from the favicon's 32 px image")
	}
	if _, err := RenderMark(0); err == nil {
		t.Error("RenderMark(0) succeeded")
	}
}
