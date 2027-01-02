package main

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BackendStack21/odek/internal/tui"
)

// tuiPrompter puts the questions that are asked at startup into the
// interface. The code that asks them writes a text and reads a line.
type tuiPrompter struct {
	ctx context.Context
	put func(ev any)

	mu   sync.Mutex
	text bytes.Buffer
	rest []byte        // of an answer
	n    *atomic.Int64 // counts the questions of all of them
}

func newTUIPrompter(ctx context.Context, put func(ev any)) *tuiPrompter {
	return &tuiPrompter{ctx: ctx, put: put, n: new(atomic.Int64)}
}

// own returns another one for somebody who may ask at the same time.
func (p *tuiPrompter) own() io.ReadWriter { return &tuiPrompter{ctx: p.ctx, put: p.put, n: p.n} }

// Write implements io.Writer.
func (p *tuiPrompter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.text.Write(b)
}

// Read implements io.Reader. It shows what was written since the last answer
// and returns the next one, which is a single line.
func (p *tuiPrompter) Read(b []byte) (int, error) {
	p.mu.Lock()
	if len(p.rest) == 0 {
		text := strings.TrimSpace(p.text.String())
		p.text.Reset()
		p.mu.Unlock()

		id := "startup-" + strconv.FormatInt(p.n.Add(1), 10)
		// The interface has its own way to tell what can be answered.
		trust := ""
		if i := strings.LastIndex(text, "Approve? ["); i >= 0 {
			if strings.Contains(text[i:], "t = trust") {
				trust = "trust this project from now on"
			}
			text = text[:i]
		}
		reason, cut := "This comes from the project directory and not from you.", displayCut.MatchString(text)
		if cut {
			reason = "Not all of it can be shown. " + reason
		}
		answer := make(chan string, 1)
		p.put(tui.Approval{
			ID: id, Title: "Before odek starts",
			Reason:  reason,
			Command: strings.TrimSpace(text), Where: "in this project",
			AllowTrust: trust != "", Trust: trust, Keep: true, Typed: cut,
			Answer: func(action string) {
				select {
				case answer <- action:
				default:
				}
			},
		})
		var rest []byte
		select {
		case action := <-answer:
			p.put(tui.Gone{ID: id})
			rest = []byte("n\n")
			switch action {
			case "approve":
				rest = []byte("y\n")
			case "trust":
				rest = []byte("t\n")
			}
		case <-p.ctx.Done():
			p.put(tui.Gone{ID: id})
			return 0, io.EOF
		}
		p.mu.Lock()
		p.rest = append(p.rest, rest...)
	}
	n := copy(b, p.rest)
	p.rest = p.rest[n:]
	p.mu.Unlock()
	return n, nil
}
