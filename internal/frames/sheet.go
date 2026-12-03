package frames

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"time"
)

// MaxSheetFrames is the most frames one contact sheet holds.
const MaxSheetFrames = 36

// JPEG encodes a picture as JPEG.
func JPEG(img image.Image, quality int) ([]byte, error) {
	if quality <= 0 || quality > 100 {
		quality = 82
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SheetCell says where one frame sits on a contact sheet, in pixels.
type SheetCell struct {
	Index int
	At    time.Time
	Rect  image.Rectangle
}

// ContactSheet tiles frames into one picture, left to right and top
// to bottom, each labelled with its number and its time of day in
// loc. Every frame is drawn at the size of the first. It returns the
// sheet and where each frame was put; nil when there are no frames.
func ContactSheet(fr []Frame, columns int, loc *time.Location) (*image.RGBA, []SheetCell) {
	if len(fr) == 0 {
		return nil, nil
	}
	if len(fr) > MaxSheetFrames {
		fr = fr[:MaxSheetFrames]
	}
	if loc == nil {
		loc = time.UTC
	}
	if columns <= 0 {
		columns = 1
		for columns*columns < len(fr) {
			columns++
		}
	}
	if columns > len(fr) {
		columns = len(fr)
	}
	rows := (len(fr) + columns - 1) / columns

	tw := fr[0].Image.Bounds().Dx()
	th := fr[0].Image.Bounds().Dy()
	scale := 1
	if tw >= 300 {
		scale = 2
	}
	labelH := glyphH*scale + 6
	const gap = 4

	sheet := image.NewRGBA(image.Rect(0, 0, columns*tw+(columns+1)*gap, rows*(th+labelH)+(rows+1)*gap))
	draw.Draw(sheet, sheet.Bounds(), image.NewUniform(color.RGBA{0x12, 0x12, 0x12, 0xff}), image.Point{}, draw.Src)

	cells := make([]SheetCell, 0, len(fr))
	for i, f := range fr {
		x := gap + (i%columns)*(tw+gap)
		y := gap + (i/columns)*(th+labelH+gap)
		label := image.Rect(x, y, x+tw, y+labelH)
		draw.Draw(sheet, label, image.NewUniform(color.RGBA{0x24, 0x24, 0x24, 0xff}), image.Point{}, draw.Src)
		text := itoa(i+1) + "  " + f.At.In(loc).Format("15:04:05")
		drawText(sheet, x+4, y+3, scale, text, color.RGBA{0xf2, 0xf2, 0xf2, 0xff})

		r := image.Rect(x, y+labelH, x+tw, y+labelH+th)
		src := f.Image
		// A frame of another size (the camera changed resolution in
		// the range) is drawn from its top left and clipped.
		draw.Draw(sheet, r.Intersect(image.Rect(x, y+labelH, x+src.Bounds().Dx(), y+labelH+src.Bounds().Dy())),
			src, src.Bounds().Min, draw.Src)
		cells = append(cells, SheetCell{Index: i + 1, At: f.At, Rect: r})
	}
	return sheet, cells
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 && i > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// The label font: 5x7 dots, digits and the few marks a time needs.
// The FFmpeg build has no text filter, and a time label does not
// justify a font dependency.
const (
	glyphW = 5
	glyphH = 7
)

var glyphs = map[rune][glyphH]uint8{
	'0': {0b01110, 0b10001, 0b10011, 0b10101, 0b11001, 0b10001, 0b01110},
	'1': {0b00100, 0b01100, 0b00100, 0b00100, 0b00100, 0b00100, 0b01110},
	'2': {0b01110, 0b10001, 0b00001, 0b00010, 0b00100, 0b01000, 0b11111},
	'3': {0b11110, 0b00001, 0b00001, 0b01110, 0b00001, 0b00001, 0b11110},
	'4': {0b00010, 0b00110, 0b01010, 0b10010, 0b11111, 0b00010, 0b00010},
	'5': {0b11111, 0b10000, 0b11110, 0b00001, 0b00001, 0b10001, 0b01110},
	'6': {0b00110, 0b01000, 0b10000, 0b11110, 0b10001, 0b10001, 0b01110},
	'7': {0b11111, 0b00001, 0b00010, 0b00100, 0b01000, 0b01000, 0b01000},
	'8': {0b01110, 0b10001, 0b10001, 0b01110, 0b10001, 0b10001, 0b01110},
	'9': {0b01110, 0b10001, 0b10001, 0b01111, 0b00001, 0b00010, 0b01100},
	':': {0b00000, 0b00100, 0b00100, 0b00000, 0b00100, 0b00100, 0b00000},
	'-': {0b00000, 0b00000, 0b00000, 0b11111, 0b00000, 0b00000, 0b00000},
	'.': {0b00000, 0b00000, 0b00000, 0b00000, 0b00000, 0b00100, 0b00100},
}

func drawText(dst *image.RGBA, x, y, scale int, s string, c color.RGBA) {
	for _, r := range s {
		if g, ok := glyphs[r]; ok {
			for row := 0; row < glyphH; row++ {
				for col := 0; col < glyphW; col++ {
					if g[row]&(1<<(glyphW-1-col)) == 0 {
						continue
					}
					for dy := 0; dy < scale; dy++ {
						for dx := 0; dx < scale; dx++ {
							px, py := x+col*scale+dx, y+row*scale+dy
							if image.Pt(px, py).In(dst.Bounds()) {
								dst.SetRGBA(px, py, c)
							}
						}
					}
				}
			}
		}
		x += (glyphW + 1) * scale
	}
}
