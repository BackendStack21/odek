package tui

import (
	"image"
	"strings"

	"golang.org/x/image/draw"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// picture shows an image with two pixels in each cell, one above the other.
type picture struct {
	from   image.Image
	scaled *image.RGBA
}

// draw centres the image in v, as large as it fits but not enlarged.
func (p *picture) draw(img image.Image, v ktui.View) {
	b := img.Bounds()
	if b.Empty() || v.W < 1 || v.H < 1 {
		return
	}
	w, h := min(b.Dx(), v.W), 0
	if h = max(b.Dy()*w/b.Dx(), 1); h > 2*v.H {
		h = 2 * v.H
		w = min(max(b.Dx()*h/b.Dy(), 1), v.W)
	}
	if p.from != img || p.scaled == nil || p.scaled.Rect.Dx() != w || p.scaled.Rect.Dy() != h {
		p.from, p.scaled = img, image.NewRGBA(image.Rect(0, 0, w, h))
		draw.CatmullRom.Scale(p.scaled, p.scaled.Rect, img, b, draw.Src, nil)
	}
	v.CutLeft((v.W - w) / 2)
	for y := 0; y < h; y += 2 {
		for x := range w {
			top, solid := p.at(x, y)
			low, more := ktui.Color(0), false
			if y+1 < h {
				low, more = p.at(x, y+1)
			}
			switch {
			case solid && more:
				v.Print(x, y/2, ktui.Style{Fg: top, Bg: low}, "▀")
			case solid:
				v.Print(x, y/2, ktui.Style{Fg: top}, "▀")
			case more:
				v.Print(x, y/2, ktui.Style{Fg: low}, "▄")
			}
		}
	}
}

// at returns the colour of a pixel, and whether there is much of it.
func (p *picture) at(x, y int) (ktui.Color, bool) {
	c := p.scaled.Pix[p.scaled.PixOffset(x, y):]
	r, g, b, a := uint32(c[0]), uint32(c[1]), uint32(c[2]), uint32(c[3])
	if a < 128 {
		return 0, false
	}
	return ktui.RGB(min(r*255/a, 255)<<16 | min(g*255/a, 255)<<8 | min(b*255/a, 255)), true
}

// media are the files of which the content is meant when their name is
// pasted, which is what terminals do with files that are dropped on them.
const media = " png jpg jpeg gif webp pdf mp3 wav ogg "

// dropped returns the paths of media files if text is nothing but them.
func dropped(text string) []string {
	text = strings.TrimSpace(text)
	if len(text) > 16<<10 {
		return nil
	}
	var paths []string
	for text != "" {
		var path string
		path, text = shellWord(text)
		if rest, ok := strings.CutPrefix(path, "file://"); ok {
			path = unescapeURL(rest)
		}
		dot := strings.LastIndexByte(path, '.')
		if !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "~/") || strings.Contains(path, "\n") ||
			dot < 0 || strings.Contains(path[dot:], " ") || !strings.Contains(media, " "+lower(path[dot+1:])+" ") {
			return nil
		}
		paths = append(paths, path)
	}
	return paths
}

// shellWord takes the first word off s, in which blanks are quoted as for a
// shell.
func shellWord(s string) (word, rest string) {
	var out strings.Builder
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0 && c == quote:
			quote = 0
		case quote == '\'':
			out.WriteByte(c)
		case c == '\\' && i+1 < len(s):
			i++
			out.WriteByte(s[i])
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote == 0 && (c == ' ' || c == '\n' || c == '\t'):
			return out.String(), strings.TrimSpace(s[i:])
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), ""
}

func unescapeURL(s string) string {
	hex := func(c byte) int { return strings.IndexByte("0123456789abcdef", c|0x20) }
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && hex(s[i+1]) >= 0 && hex(s[i+2]) >= 0 {
			out.WriteByte(byte(hex(s[i+1])<<4 | hex(s[i+2])))
			i += 2
			continue
		}
		out.WriteByte(s[i])
	}
	return out.String()
}
