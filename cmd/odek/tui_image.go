package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // formats that can be shown
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/BackendStack21/odek/internal/tui"
)

// What an image may take in memory, which its size in bytes says nothing about.
// A screenshot of a large display that the operator sends has 130 MB. What an
// agent has made is only looked at.
const (
	maxSentImage  = 256 << 20
	maxShownImage = 128 << 20
)

// decoding allows for a single image at a time.
var decoding = make(chan struct{}, 1)

func decodeImage(ctx context.Context, data []byte, limit int) (image.Image, error) {
	c, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	size := 4
	switch c.ColorModel {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		size = 8
	}
	if c.Width <= 0 || c.Height <= 0 || c.Width > limit/size/c.Height {
		return nil, errors.New("it is too large")
	}
	select {
	case decoding <- struct{}{}:
		defer func() { <-decoding }()
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

// shownImage is what showImage has made last. A page that is open is loaded
// again and again.
var shownImage struct {
	sync.Mutex
	of   [sha256.Size]byte
	img  image.Image
	size image.Point
}

// showImage returns an image with as many pixels as a terminal can show, and
// its real size.
func showImage(ctx context.Context, data []byte) (image.Image, image.Point, error) {
	of := sha256.Sum256(data)
	last := &shownImage
	last.Lock()
	img, size := last.img, last.size
	same := img != nil && last.of == of
	last.Unlock()
	if same {
		return img, size, nil
	}
	img, err := decodeImage(ctx, data, maxShownImage)
	if err != nil {
		return nil, image.Point{}, err
	}
	b := img.Bounds()
	size = b.Size()
	const most = 1000 // a cell shows one pixel across and two down
	if w, h := size.X, size.Y; w > most || h > most {
		if w > h {
			w, h = most, max(h*most/w, 1)
		} else {
			w, h = max(w*most/h, 1), most
		}
		small := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.ApproxBiLinear.Scale(small, small.Rect, img, b, draw.Src, nil)
		img = small
	}
	last.Lock()
	last.of, last.img, last.size = of, img, size
	last.Unlock()
	return img, size, nil
}

// shrinkImage makes an image as small as a prompt accepts.
func shrinkImage(ctx context.Context, data []byte) ([]byte, error) {
	img, err := decodeImage(ctx, data, maxSentImage)
	if err != nil {
		return nil, fmt.Errorf("this image cannot be made smaller: %w", err)
	}
	// JPEG knows no transparency.
	b := img.Bounds()
	for w, h := b.Dx(), b.Dy(); ; w, h = max(w*2/3, 1), max(h*2/3, 1) {
		small := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(small, small.Rect, image.White, image.Point{}, draw.Src)
		draw.ApproxBiLinear.Scale(small, small.Rect, img, b, draw.Over, nil)
		var out bytes.Buffer
		if err := jpeg.Encode(&out, small, &jpeg.Options{Quality: 88}); err != nil {
			return nil, err
		}
		if out.Len() <= maxTUIFile {
			return out.Bytes(), nil
		}
	}
}

// grabber is a program that writes an image to its standard output, or to a
// file if one of its arguments is grabFile.
type grabber struct {
	needs []string // programs that have to be there
	env   string   // a variable that has to be set
	args  []string
}

const grabFile = "\x00file"

func grabbers(goos string, screen bool) []grabber {
	switch {
	case goos == "darwin" && screen:
		return []grabber{{args: []string{"screencapture", "-i", "-t", "png", grabFile}}}
	case goos == "darwin":
		return []grabber{{args: []string{"osascript", "-e", "get the clipboard as «class PNGf»"}}}
	case screen:
		return []grabber{
			{env: "WAYLAND_DISPLAY", needs: []string{"grim", "slurp"}, args: []string{"sh", "-c", `area=$(slurp) && exec grim -g "$area" -`}},
			{env: "DISPLAY", args: []string{"gnome-screenshot", "-a", "-f", grabFile}},
			{env: "DISPLAY", args: []string{"spectacle", "-b", "-n", "-r", "-o", grabFile}},
			{env: "DISPLAY", args: []string{"maim", "-s"}},
			{env: "DISPLAY", args: []string{"import", "png:-"}},
		}
	}
	return []grabber{
		{env: "WAYLAND_DISPLAY", args: []string{"wl-paste", "--no-newline", "--type", "image/png"}},
		{env: "DISPLAY", args: []string{"xclip", "-selection", "clipboard", "-t", "image/png", "-o"}},
	}
}

func (g grabber) usable() bool {
	if g.env != "" && os.Getenv(g.env) == "" {
		return false
	}
	return !slices.ContainsFunc(append([]string{g.args[0]}, g.needs...), func(name string) bool {
		_, err := exec.LookPath(name)
		return err != nil
	})
}

func (g grabber) run(ctx context.Context) ([]byte, error) {
	args, file := slices.Clone(g.args), ""
	if i := slices.Index(args, grabFile); i >= 0 {
		dir, err := os.MkdirTemp("", "odek-shot-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		file = filepath.Join(dir, "shot.png")
		args[i] = file
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	// What the program has started, such as slurp, must not outlive it, and may
	// hold on to its output.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out := cappedBuffer{left: 2*maxTUIImage + 100}
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxTUIImage+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxTUIImage {
			return nil, errors.New("screenshot exceeds maximum size")
		}
		return data, nil
	}
	return out.data.Bytes(), nil
}

// cappedBuffer refuses what is more than it may take. It does not embed the
// buffer, whose ReadFrom would take everything.
type cappedBuffer struct {
	data bytes.Buffer
	left int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.left -= len(p); b.left < 0 {
		return 0, errors.New("too much output")
	}
	return b.data.Write(p)
}

// Grab implements tui.Backend.
func (b *tuiBackend) Grab(ctx context.Context, screen bool) (tui.Attachment, error) {
	wait, name := 10*time.Second, "clipboard"
	missing := "the clipboard is out of reach here (wl-paste or xclip and a display are needed): /attach sends a file"
	failed := errors.New("there is no image in the clipboard")
	if screen {
		wait, name = 2*time.Minute, "screenshot"
		missing = "the screen is out of reach here (grim and slurp, gnome-screenshot, spectacle, maim or import and a display are needed): /attach sends a file"
		failed = errors.New("no screenshot was taken")
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	all := grabbers(runtime.GOOS, screen)
	i := slices.IndexFunc(all, grabber.usable)
	if i < 0 {
		return tui.Attachment{}, errors.New(missing)
	}
	data, err := all[i].run(ctx)
	if err == nil {
		data, err = imageOf(data)
	}
	if err != nil {
		return tui.Attachment{}, failed // which these programs tell in many ways
	}
	return newAttachment(ctx, name+"-"+time.Now().Format("150405")+".png", data)
}

// imageOf checks what a grabber has returned.
func imageOf(data []byte) ([]byte, error) {
	// AppleScript writes data as «data PNGf89504E47…».
	if rest, ok := strings.CutPrefix(string(data), "«data PNGf"); ok {
		var err error
		if data, err = hex.DecodeString(strings.TrimSuffix(strings.TrimSpace(rest), "»")); err != nil {
			return nil, err
		}
	}
	_, _, err := image.DecodeConfig(bytes.NewReader(data))
	return data, err
}
