package uiserver

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// MarkURL and LogoURL are the metis logo under OwnPrefix: the mark alone
// and the mark with the word metis. static/ holds copies of docs/logo,
// which TestStaticLogoMatchesDocs keeps equal.
const (
	MarkURL = OwnPrefix + "metis-mark.svg"
	LogoURL = OwnPrefix + "metis-logo.svg"
)

// Bundle paths of Duck-UI's icons that metis answers with its own:
// index.html links iconPath, and manifest.webmanifest lists appIconPath
// (192 px) and iconPath (512 px, also maskable). Browsers ask for
// faviconPath on their own.
const (
	faviconPath = "/favicon.ico"
	appIconPath = "/logo-192.png"
	iconPath    = "/logo-padding.png"
)

// faviconSizes are the images in favicon.ico.
var faviconSizes = []int{16, 32, 48}

// iconMarkShare is the share of an icon's side the mark's viewBox takes,
// centred. A maskable icon must keep its content in the central circle of
// 80% diameter; the mark's drawing stays inside it at this share.
const iconMarkShare = 0.8

// iconBackground is the colour behind the mark: the mark's own colour is
// dark, and a browser tab or launcher may be dark too.
var iconBackground = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}

// samplesPerAxis is the supersampling of the rasterizer: each pixel's
// coverage is the share of samplesPerAxis^2 points inside the mark.
const samplesPerAxis = 5

// iconFile is one icon metis serves in place of a bundle file.
type iconFile struct {
	contentType string
	data        []byte
}

// appIcons renders metis's icons from static/metis-mark.svg, once per
// process. They are built at run time from the embedded SVG, so they
// cannot drift from it and the build needs no image tool.
var appIcons = sync.OnceValues(func() (map[string]iconFile, error) {
	source, err := staticFiles.ReadFile("static/metis-mark.svg")
	if err != nil {
		return nil, fmt.Errorf("read the metis mark: %w", err)
	}
	m, err := parseMark(source)
	if err != nil {
		return nil, fmt.Errorf("parse static/metis-mark.svg: %w", err)
	}
	favicon, err := encodeICO(m, faviconSizes)
	if err != nil {
		return nil, fmt.Errorf("render %s: %w", faviconPath, err)
	}
	icons := map[string]iconFile{faviconPath: {"image/x-icon", favicon}}
	for iconURL, size := range map[string]int{appIconPath: 192, iconPath: 512} {
		data, err := encodePNG(m.render(size))
		if err != nil {
			return nil, fmt.Errorf("render %s: %w", iconURL, err)
		}
		icons[iconURL] = iconFile{"image/png", data}
	}
	return icons, nil
})

// RenderMark draws the metis mark from the embedded static/metis-mark.svg
// as a size x size image, as the favicon has it: the mark's colour on
// white, its viewBox centred at 80% of the side. scripts/build.sh uses it
// for the icon of metis.exe (internal/winres).
func RenderMark(size int) (*image.NRGBA, error) {
	if size < 1 {
		return nil, fmt.Errorf("icon size %d, want at least 1", size)
	}
	source, err := staticFiles.ReadFile("static/metis-mark.svg")
	if err != nil {
		return nil, fmt.Errorf("read the metis mark: %w", err)
	}
	m, err := parseMark(source)
	if err != nil {
		return nil, fmt.Errorf("parse static/metis-mark.svg: %w", err)
	}
	return m.render(size), nil
}

// disc is a filled circle, in viewBox units.
type disc struct{ cx, cy, radius float64 }

// stroke is a circular arc drawn with a round-capped line.
type stroke struct {
	cx, cy, radius float64
	halfWidth      float64
	start, sweep   float64 // radians; sweep is signed, positive is clockwise on screen
	x0, y0, x1, y1 float64 // end points, for the round caps
}

// mark is the metis mark as the shapes static/metis-mark.svg draws.
type mark struct {
	viewSize float64 // the square viewBox's side
	color    color.NRGBA
	discs    []disc
	strokes  []stroke
}

// markColorPattern finds the mark's colour in the SVG's <style>: the first
// rule, for the light scheme.
var markColorPattern = regexp.MustCompile(`svg\s*\{\s*color:\s*#([0-9a-fA-F]{6});`)

// pathToken splits an SVG path's d attribute into commands and numbers.
var pathToken = regexp.MustCompile(`[A-Za-z]|-?[0-9]*\.?[0-9]+`)

// parseMark reads the subset of SVG the mark uses: a square viewBox at 0 0,
// filled circles and arcs ("M x y A r r 0 large sweep x y") stroked with a
// round cap, all in currentColor, and the colour in <style>. Anything else
// is an error, so a redrawn mark fails the tests instead of rendering
// wrong.
func parseMark(source []byte) (*mark, error) {
	m := &mark{}
	decoder := xml.NewDecoder(bytes.NewReader(source))
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		// Comments and the whitespace between elements carry no drawing.
		if element, ok := token.(xml.StartElement); ok {
			if err := m.addElement(decoder, element); err != nil {
				return nil, err
			}
		}
	}
	if m.viewSize == 0 {
		return nil, errors.New("no <svg> element with a viewBox")
	}
	if m.color.A == 0 {
		return nil, errors.New("no colour in <style>")
	}
	if len(m.discs)+len(m.strokes) == 0 {
		return nil, errors.New("no shapes")
	}
	return m, nil
}

// addElement adds what one element of the mark contributes.
func (m *mark) addElement(decoder *xml.Decoder, element xml.StartElement) error {
	attrs := map[string]string{}
	for _, a := range element.Attr {
		attrs[a.Name.Local] = a.Value
	}
	switch element.Name.Local {
	case "svg":
		return m.setViewBox(attrs["viewBox"])
	case "title":
		return decoder.Skip()
	case "style":
		var css string
		if err := decoder.DecodeElement(&css, &element); err != nil {
			return fmt.Errorf("<style>: %w", err)
		}
		match := markColorPattern.FindStringSubmatch(css)
		if match == nil {
			return errors.New("<style> sets no svg { color: #rrggbb; }")
		}
		rgb, err := strconv.ParseUint(match[1], 16, 32)
		if err != nil {
			return fmt.Errorf("<style> colour %q: %w", match[1], err)
		}
		m.color = color.NRGBA{R: uint8(rgb >> 16), G: uint8(rgb >> 8), B: uint8(rgb), A: 0xff}
		return nil
	case "circle":
		if attrs["fill"] != "currentColor" {
			return fmt.Errorf("<circle> fill %q, want currentColor", attrs["fill"])
		}
		values, err := numbers(attrs, "cx", "cy", "r")
		if err != nil {
			return fmt.Errorf("<circle>: %w", err)
		}
		m.discs = append(m.discs, disc{values[0], values[1], values[2]})
		return nil
	case "path":
		s, err := parseStroke(attrs)
		if err != nil {
			return fmt.Errorf("<path>: %w", err)
		}
		m.strokes = append(m.strokes, s)
		return nil
	}
	return fmt.Errorf("unsupported element <%s>", element.Name.Local)
}

// setViewBox takes a square viewBox "0 0 side side".
func (m *mark) setViewBox(viewBox string) error {
	fields := strings.Fields(viewBox)
	if len(fields) != 4 || fields[0] != "0" || fields[1] != "0" || fields[2] != fields[3] {
		return fmt.Errorf("viewBox %q, want a square at 0 0", viewBox)
	}
	side, err := strconv.ParseFloat(fields[2], 64)
	if err != nil || side <= 0 {
		return fmt.Errorf("viewBox %q: bad side", viewBox)
	}
	m.viewSize = side
	return nil
}

// numbers parses the named attributes as numbers.
func numbers(attrs map[string]string, names ...string) ([]float64, error) {
	values := make([]float64, len(names))
	for i, name := range names {
		v, err := strconv.ParseFloat(attrs[name], 64)
		if err != nil {
			return nil, fmt.Errorf("attribute %s=%q: %w", name, attrs[name], err)
		}
		values[i] = v
	}
	return values, nil
}

// parseStroke reads a path that is one circular arc stroked in
// currentColor with round caps.
func parseStroke(attrs map[string]string) (stroke, error) {
	if attrs["fill"] != "none" || attrs["stroke"] != "currentColor" || attrs["stroke-linecap"] != "round" {
		return stroke{}, errors.New("want fill=none, stroke=currentColor and stroke-linecap=round")
	}
	width, err := numbers(attrs, "stroke-width")
	if err != nil {
		return stroke{}, err
	}
	tokens := pathToken.FindAllString(attrs["d"], -1)
	if len(tokens) != 11 || tokens[0] != "M" || tokens[3] != "A" {
		return stroke{}, fmt.Errorf("d=%q, want M x y A r r 0 large sweep x y", attrs["d"])
	}
	numberTokens := []string{tokens[1], tokens[2]}
	numberTokens = append(numberTokens, tokens[4:]...)
	v := make([]float64, 0, len(numberTokens))
	for _, s := range numberTokens {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return stroke{}, fmt.Errorf("d=%q: %w", attrs["d"], err)
		}
		v = append(v, f)
	}
	x0, y0, rx, ry, rotation, large, sweep, x1, y1 := v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[8]
	if rx != ry || rotation != 0 {
		return stroke{}, fmt.Errorf("d=%q: only circular arcs without rotation", attrs["d"])
	}
	s, err := circularArc(x0, y0, x1, y1, rx, large == 1, sweep == 1)
	if err != nil {
		return stroke{}, fmt.Errorf("d=%q: %w", attrs["d"], err)
	}
	s.halfWidth = width[0] / 2
	return s, nil
}

// circularArc converts an SVG arc from (x0, y0) to (x1, y1) with radius r
// to its centre and angles, as in the SVG spec's appendix "Conversion from
// endpoint to center parameterization", with equal radii and no rotation.
func circularArc(x0, y0, x1, y1, r float64, large, sweep bool) (stroke, error) {
	hx, hy := (x0-x1)/2, (y0-y1)/2
	halfChord := math.Hypot(hx, hy)
	if halfChord == 0 || halfChord > r {
		return stroke{}, errors.New("the radius does not fit the end points")
	}
	factor := math.Sqrt((r*r - halfChord*halfChord) / (halfChord * halfChord))
	if large == sweep {
		factor = -factor
	}
	ox, oy := factor*hy, -factor*hx // centre relative to the chord's midpoint
	start := math.Atan2(hy-oy, hx-ox)
	delta := math.Atan2(-hy-oy, -hx-ox) - start
	if sweep && delta < 0 {
		delta += 2 * math.Pi
	}
	if !sweep && delta > 0 {
		delta -= 2 * math.Pi
	}
	return stroke{
		cx: ox + (x0+x1)/2, cy: oy + (y0+y1)/2, radius: r,
		start: start, sweep: delta,
		x0: x0, y0: y0, x1: x1, y1: y1,
	}, nil
}

// covers reports whether the point (x, y), in viewBox units, is inside
// the mark.
func (m *mark) covers(x, y float64) bool {
	for _, d := range m.discs {
		if math.Hypot(x-d.cx, y-d.cy) <= d.radius {
			return true
		}
	}
	for _, s := range m.strokes {
		if s.covers(x, y) {
			return true
		}
	}
	return false
}

// covers reports whether the point (x, y) is on the stroked arc or its caps.
func (s stroke) covers(x, y float64) bool {
	if math.Hypot(x-s.x0, y-s.y0) <= s.halfWidth || math.Hypot(x-s.x1, y-s.y1) <= s.halfWidth {
		return true
	}
	if math.Abs(math.Hypot(x-s.cx, y-s.cy)-s.radius) > s.halfWidth {
		return false
	}
	// The angle from the start along the sweep's direction, in [0, 2π).
	along := (math.Atan2(y-s.cy, x-s.cx) - s.start) * math.Copysign(1, s.sweep)
	along = math.Mod(math.Mod(along, 2*math.Pi)+2*math.Pi, 2*math.Pi)
	return along <= math.Abs(s.sweep)
}

// render draws the mark on iconBackground in a size x size image, its
// viewBox centred and iconMarkShare of the side.
func (m *mark) render(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	unit := float64(size) * iconMarkShare / m.viewSize // pixels per viewBox unit
	offset := float64(size) * (1 - iconMarkShare) / 2
	for py := range size {
		for px := range size {
			inside := 0
			for sy := range samplesPerAxis {
				for sx := range samplesPerAxis {
					x := (float64(px) + (float64(sx)+0.5)/samplesPerAxis - offset) / unit
					y := (float64(py) + (float64(sy)+0.5)/samplesPerAxis - offset) / unit
					if m.covers(x, y) {
						inside++
					}
				}
			}
			img.SetNRGBA(px, py, blend(iconBackground, m.color, float64(inside)/(samplesPerAxis*samplesPerAxis)))
		}
	}
	return img
}

// blend mixes foreground over background with the given coverage in [0, 1].
func blend(background, foreground color.NRGBA, coverage float64) color.NRGBA {
	mix := func(b, f uint8) uint8 {
		return uint8(math.Round(float64(b)*(1-coverage) + float64(f)*coverage))
	}
	return color.NRGBA{
		R: mix(background.R, foreground.R),
		G: mix(background.G, foreground.G),
		B: mix(background.B, foreground.B),
		A: 0xff,
	}
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// encodeICO renders the mark at each size and packs the PNGs into one .ico
// file. Every browser since Windows Vista reads PNG images in .ico files.
func encodeICO(m *mark, sizes []int) ([]byte, error) {
	images := make([][]byte, len(sizes))
	for i, size := range sizes {
		if size < 1 || size > 256 {
			return nil, fmt.Errorf("icon size %d out of 1..256", size)
		}
		data, err := encodePNG(m.render(size))
		if err != nil {
			return nil, err
		}
		images[i] = data
	}
	const headerSize, entrySize = 6, 16
	var buf bytes.Buffer
	// ICONDIR: reserved, type 1 (icon), image count.
	header := []uint16{0, 1, uint16(len(sizes))}
	if err := binary.Write(&buf, binary.LittleEndian, header); err != nil {
		return nil, err
	}
	offset := headerSize + entrySize*len(sizes)
	for i, size := range sizes {
		// ICONDIRENTRY: width and height (0 means 256), no palette,
		// reserved, 1 colour plane, 32 bits per pixel, data size, offset.
		side := uint8(size % 256)
		entry := []any{side, side, uint8(0), uint8(0), uint16(1), uint16(32), uint32(len(images[i])), uint32(offset)}
		for _, field := range entry {
			if err := binary.Write(&buf, binary.LittleEndian, field); err != nil {
				return nil, err
			}
		}
		offset += len(images[i])
	}
	for _, data := range images {
		buf.Write(data)
	}
	return buf.Bytes(), nil
}
