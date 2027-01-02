package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/fsatomic"
	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/tui"
)

// tuiFile is a file that goes along with a prompt.
type tuiFile struct {
	data  []byte
	media bool // stored as an upload and not put into the prompt
}

const (
	maxTUIFile  = 5 << 20  // what a prompt accepts per file
	maxTUIImage = 64 << 20 // of what is made smaller first
)

// Attach implements tui.Backend. The operator names the file, so it may be
// anywhere, but what holds credentials is refused as for a reference with @.
func (b *tuiBackend) Attach(ctx context.Context, path string) (tui.Attachment, error) {
	path = strings.TrimSpace(path)
	full, err := resolveReadPath(expandHome(path))
	if err != nil {
		return tui.Attachment{}, err
	}
	cwd, _ := os.Getwd()
	if danger.IsSensitiveReadPath(cwd, full) {
		return tui.Attachment{}, errors.New("this file may hold credentials and is not sent")
	}
	// A symbolic link could lead to such a file, and opening a pipe would
	// wait for a writer.
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return tui.Attachment{}, errors.New("this is a symbolic link: name the file itself")
	}
	if err != nil {
		return tui.Attachment{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return tui.Attachment{}, err
	}
	if !st.Mode().IsRegular() {
		return tui.Attachment{}, errors.New("this is not a file")
	}
	if st.Size() > maxTUIImage {
		return tui.Attachment{}, errors.New("files may have up to " + byteCount(maxTUIImage))
	}
	// Sniff the first 512 bytes so non-image files larger than maxTUIFile are
	// rejected before buffering up to maxTUIImage (64 MiB) in memory.
	head := make([]byte, 512)
	hn, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return tui.Attachment{}, err
	}
	head = head[:hn]
	readLimit := int64(maxTUIFile)
	if strings.HasPrefix(http.DetectContentType(head), "image/") {
		readLimit = maxTUIImage
	}
	if st.Size() > readLimit {
		return tui.Attachment{}, errors.New("files may have up to " + byteCount(readLimit))
	}
	rest, err := io.ReadAll(io.LimitReader(f, readLimit-int64(len(head))+1))
	if err != nil {
		return tui.Attachment{}, err
	}
	if int64(len(head)+len(rest)) > readLimit {
		return tui.Attachment{}, errors.New("files may have up to " + byteCount(readLimit))
	}
	data := append(head, rest...)
	return newAttachment(ctx, danger.SanitizeInline(filepath.Base(full)), data)
}

// newAttachment checks what a file holds. Images that are too large are made
// smaller, as screenshots of large displays often are.
func newAttachment(ctx context.Context, name string, data []byte) (tui.Attachment, error) {
	if len(data) == 0 {
		return tui.Attachment{}, errors.New("this file is empty")
	}
	kind := http.DetectContentType(data)
	file := &tuiFile{}
	switch {
	case strings.HasPrefix(kind, "image/"):
		file.media = true
		if len(data) > maxTUIFile {
			small, err := shrinkImage(ctx, data)
			if err != nil {
				return tui.Attachment{}, err
			}
			data, name = small, strings.TrimSuffix(name, filepath.Ext(name))+".jpg"
		}
	case strings.HasPrefix(kind, "audio/"), kind == "application/pdf", kind == "application/ogg":
		file.media = true
	case !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0:
		return tui.Attachment{}, errors.New("this is neither text nor an image, audio or PDF file")
	}
	if len(data) > maxTUIFile {
		return tui.Attachment{}, errors.New("files may have up to " + byteCount(maxTUIFile))
	}
	if file.media {
		if uploadSuffix[uploadMedia(data)] == "" {
			return tui.Attachment{}, errors.New("this kind of file is not supported: " + kind)
		}
		if ext := filepath.Ext(name); len(name) > maxUploadName {
			ext = ext[:min(len(ext), 10)]
			name = strings.ToValidUTF8(name[:maxUploadName-len(ext)], "") + strings.ToValidUTF8(ext, "")
		}
	}
	file.data = data
	return tui.Attachment{Name: name, Size: len(data), Data: file, Detail: func(ctx context.Context) (tui.Doc, error) {
		return fileDoc(ctx, name, kind, data), nil
	}}, nil
}

// fileDoc shows a file, as far as a terminal can.
func fileDoc(ctx context.Context, name, kind string, data []byte) tui.Doc {
	doc := tui.Doc{Title: name}
	switch {
	case strings.HasPrefix(kind, "image/"):
		img, size, err := showImage(ctx, data)
		if err != nil {
			doc.Text = "This image cannot be shown: " + danger.SanitizeInline(err.Error())
			break
		}
		doc.Image = img
		doc.Text = fmt.Sprintf("%d × %d, %s", size.X, size.Y, byteCount(int64(len(data))))
	case strings.HasPrefix(kind, "text/"), kind == "application/json":
		doc.Text = shownText(string(data))
	default:
		doc.Text = "A terminal cannot show this kind of file: " + danger.SanitizeInline(kind)
	}
	return doc
}

// writeExport stores data in a new private file and returns its path. The
// name may come from the agent, so only harmless characters of it are kept.
func writeExport(name string, data []byte) (string, error) {
	dir, err := exportDir()
	if err != nil {
		return "", err
	}
	name = strings.Map(func(r rune) rune {
		if r == '-' || r == '.' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '-'
	}, name)
	// Without a slash that leads nowhere, but it also reads like a way out.
	for strings.Contains(name, "..") {
		name = strings.ReplaceAll(name, "..", ".")
	}
	name = strings.TrimLeft(name, ".-")
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if len(base) > 60 {
		base = base[:60]
	}
	if base == "" {
		base = "odek"
	}
	if len(ext) > 10 {
		ext = ""
	}
	base += "-" + time.Now().Format("20060102-150405")
	for i := 0; i < 100; i++ {
		path := filepath.Join(dir, base+ext)
		if i > 0 {
			path = filepath.Join(dir, base+"-"+strconv.Itoa(i)+ext)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		return path, errors.Join(err, f.Close())
	}
	return "", errors.New("too many files of that name")
}

// tuiPrefsFile keeps what the interface remembers between starts.
type tuiPrefsFile struct {
	path string
	kept tui.Prefs // what flags stand in for in this run

	mu      sync.Mutex
	next    *tui.Prefs
	writing bool
	done    sync.WaitGroup
}

// maxTUIHistory is how many prompts are remembered.
const maxTUIHistory = 200

func (f *tuiPrefsFile) load() tui.Prefs {
	var p tui.Prefs
	data, err := os.ReadFile(f.path)
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "odek: %s: %v\n", f.path, err)
	}
	return p
}

// loadFor is load for a run with these flags, which win over what was chosen
// earlier but do not replace it.
func (f *tuiPrefsFile) loadFor(model, thinking string) tui.Prefs {
	p := f.load()
	if model != "" {
		f.kept.Model, p.Model = p.Model, ""
	}
	if thinking != "" {
		f.kept.Thinking, p.Thinking = p.Thinking, ""
	}
	return p
}

// save stores p without making the caller wait. If several are on their way,
// only the last one is written.
func (f *tuiPrefsFile) save(p tui.Prefs) {
	p.History = append([]string(nil), p.History[max(len(p.History)-maxTUIHistory, 0):]...)
	p.Model, p.Thinking = cmp.Or(p.Model, f.kept.Model), cmp.Or(p.Thinking, f.kept.Thinking)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = &p
	if f.writing || f.path == "" {
		return
	}
	f.writing = true
	f.done.Add(1)
	go f.write()
}

func (f *tuiPrefsFile) write() {
	defer f.done.Done()
	for {
		f.mu.Lock()
		p := f.next
		f.next = nil
		f.writing = p != nil
		f.mu.Unlock()
		if p == nil {
			return
		}
		for i, h := range p.History {
			p.History[i] = redact.RedactSecrets(h)
		}
		data, err := json.MarshalIndent(p, "", "  ")
		if err == nil {
			err = os.MkdirAll(filepath.Dir(f.path), 0o700)
		}
		if err == nil {
			err = fsatomic.WriteFile(f.path, data, 0o600)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "odek: preferences: %v\n", err)
		}
	}
}

// tuiOutput takes what would be printed over the interface: messages of odek
// itself and of the servers and tools that it starts. They can be read in the
// browser. After the interface is gone they are printed as usual.
type tuiOutput struct {
	mu   sync.Mutex
	last []byte
	to   io.Writer // set once the terminal is free again
}

const maxTUIOutput = 256 << 10

// Write implements io.Writer.
func (o *tuiOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.to != nil {
		return o.to.Write(p)
	}
	o.last = append(o.last, p...)
	if n := len(o.last) - maxTUIOutput; n > maxTUIOutput/2 {
		o.last = append(o.last[:0], o.last[n:]...)
	}
	return len(p), nil
}

func (o *tuiOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.last)
}

// passOn lets everything from now on through to w.
func (o *tuiOutput) passOn(w io.Writer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.to = w
}
