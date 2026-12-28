// Package tui is the full-screen terminal interface of odek.
//
// It only knows how to show things and what the operator wants. Everything
// that takes time or touches the disk, the network or the agent is behind
// Backend, which never runs on the goroutine that draws. The backend reports
// what happens as events, posted through a Mail.
//
// There are three surfaces: the transcript, the composer below it, and the
// browser, which shows every kind of record as a list with details. A sheet
// above the composer asks for decisions.
package tui

import (
	"context"
	"image"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// Backend runs the agent and keeps the records. Methods without a context
// return at once and are all called from one goroutine; those with one may
// take their time and are called on a goroutine of their own.
//
// In return, a backend reports events in this order:
//
//   - Ready once, before anything about turns.
//   - For each Prompt: Started, the events of the turn, Done or Failed, and
//     Idle. A prompt that is refused has no Started. A turn that the backend
//     begins on its own looks the same. Between Idle and the next turn there
//     are no Text, ToolCall, ToolResult, Approval, Question, Done or Failed.
//   - For the last of several calls of Open: Opened with the number of that
//     call, the history, and Restored. Earlier calls may go unanswered.
//     Whatever comes before that Opened belongs to what the operator has
//     left, and the interface drops it.
type Backend interface {
	// Prompt starts a turn. It is only called after Ready, and not between
	// Prompt and Idle or between Open and Restored.
	Prompt(p Prompt)
	// Stop cancels the running turn. Its end is still reported.
	Stop()
	// Open leaves the current session, stops its turn, and continues another
	// one, or a new one if id is "". The number is that of the call, from 1.
	Open(n int, id string)
	// Save remembers the preferences for the next start.
	Save(p Prefs)

	// Complete lists what can stand in for the word after an @.
	Complete(ctx context.Context, query string) []Choice
	// Models lists the models of the provider.
	Models(ctx context.Context) ([]Choice, error)
	// Attach reads a file to send along with the next prompt.
	Attach(ctx context.Context, path string) (Attachment, error)
	// Grab does the same with the image in the clipboard, or with a
	// screenshot of what the operator selects.
	Grab(ctx context.Context, screen bool) (Attachment, error)
	// Page returns the records of a tab of the browser.
	Page(ctx context.Context, tab Tab) (Page, error)
	// Command runs a slash command that is not about the interface.
	Command(ctx context.Context, name, arg string) (Result, error)
	// Write stores text in a private file and returns where.
	Write(ctx context.Context, name, text string) (string, error)
}

// Prompt is what the operator sends, with the settings at that time.
type Prompt struct {
	Text        string
	Attachments []Attachment
	Model       string // "" means as configured
	Thinking    string
	Limits      Limits
	Recovery    *Recovery // the checkpoint that the operator has reviewed

	id   int  // tells those in the queue apart
	held bool // in the queue until the operator lets it go
}

// Recovery identifies the state of a session that the operator reviewed
// before continuing it. If it has changed since, the prompt is refused.
type Recovery struct {
	Revision   uint64
	Generation string
}

// Attachment is a file that the backend has read.
type Attachment struct {
	Name   string
	Size   int
	Data   any                                // for the backend
	Detail func(context.Context) (Doc, error) // what is in it
}

// Limits tighten the configured budget of a turn. Zero means no change.
type Limits struct {
	Seconds int64   `json:"seconds,omitempty"`
	Tools   int64   `json:"tools,omitempty"`
	Input   int64   `json:"input,omitempty"`
	Output  int64   `json:"output,omitempty"`
	Cost    float64 `json:"cost,omitempty"`
}

// Prefs is what the interface remembers between starts.
type Prefs struct {
	Theme    string   `json:"theme,omitempty"`
	Notify   bool     `json:"notify,omitempty"`
	Model    string   `json:"model,omitempty"`
	Thinking string   `json:"thinking,omitempty"`
	Limits   Limits   `json:"limits,omitzero"`
	History  []string `json:"history,omitempty"`
}

// Choice is an entry of a completion list.
type Choice struct {
	Text string // what is inserted
	Help string
}

// The events that a backend reports.
type (
	// Phase tells what is being prepared, before Ready.
	Phase struct{ Text string }

	// Ready tells that the agent accepts prompts.
	Ready struct {
		Host     bool // tools run on the host, without a sandbox
		Dir      string
		Model    string // as configured
		Thinking string
	}

	// Last names the most recent session, which can be continued.
	Last struct{ ID, Title string }

	// Opened replaces the transcript. The events of its history follow. N is
	// the number of the call of Open that it answers, or 0 if there was none.
	// If Error is set, the session cannot be opened, and nothing follows.
	Opened struct {
		N         int
		ID, Title string
		Error     string
	}

	// Session tells that a new conversation got an ID.
	Session struct{ ID, Title string }

	// UserText is a prompt of the history.
	UserText struct{ Text string }

	// Restored tells that the history is complete.
	Restored struct{}

	// Started tells that a turn runs. Wake is set if a background job caused
	// it and not the operator.
	Started struct{ Wake bool }

	// Text is a piece of the answer or, if Thought is set, of the reasoning.
	Text struct {
		Thought bool
		Text    string
	}

	// Superseded tells that the answer so far was a draft.
	Superseded struct{ Reason string }

	// ToolCall and ToolResult belong together if they have the same ID.
	ToolCall struct {
		ID, Name, Args string
		Brief          string // what it is about, if the first line of Args does not say it
	}
	ToolResult struct {
		ID, Name, Output string
		Outcome          string // completed, failed, denied, …
	}

	// Subagent is the state of a task that was delegated.
	Subagent struct {
		ID, Goal, Phase, Status, Tool string
		Step                          int
		Log                           string // a line to add
	}

	// Notice is a line of the runtime in the transcript.
	Notice struct {
		Text string
		Bad  bool
	}

	// Activity replaces what the rail says about a running turn, for example
	// that a call is tried again.
	Activity struct{ Text string }

	// Done tells that a turn has ended with an answer. Failed tells that it
	// has not. Idle follows either and means that the next one may start.
	Done struct {
		Stats      string
		Unverified bool
	}
	Failed struct {
		Text      string
		Cancelled bool
	}
	Idle struct{}

	// Context is how much of the context window is used, in tokens. Window is
	// 0 if its size is not known.
	Context struct{ Used, Window int }

	// Plan is how far the plan of the agent is.
	Plan struct{ Done, Total int }

	// Jobs is the number of background jobs that run.
	Jobs struct{ Running int }

	// Approval asks whether something may be done. Everything in it was made
	// safe to display. Answer may be called once, with approve, deny or trust.
	Approval struct {
		ID          string
		Title       string
		Risk        string
		Reason      string // what the risk means
		Command     string
		Fact        string // what odek has found out about it
		Explanation string // by the agent, unverified
		Where       string // where it takes place
		AllowTrust  bool
		Trust       string // what trust does, if it is not about the risk
		Typed       bool   // needs the word and not just a key
		Friction    bool   // many were approved lately
		Timeout     time.Duration
		// Keep means that it is not about the running turn, so that the end
		// of that is not the end of it.
		Keep   bool
		Answer func(action string)
		// Do, if set, is done when it was approved.
		Do func(ctx context.Context) (Result, error)
	}

	// Question asks the operator for an answer in words. Answer is called
	// with skip set if there is none.
	Question struct {
		ID, Text string
		Timeout  time.Duration
		Answer   func(text string, skip bool)
	}

	// Gone tells that an approval or question was settled or has expired.
	Gone struct {
		ID      string
		Expired bool
		Reason  string // set if the answer was refused and can be changed
	}

	// Ask shows a text and a few actions to choose from.
	Ask struct {
		Title, Text string
		Actions     []Action
		Must        bool // cannot be dismissed
	}

	// Refresh tells that the records of a tab may have changed.
	Refresh struct{ Tab Tab }

	// Bye asks the interface to quit.
	Bye struct{}
)

// Tab is a tab of the browser.
type Tab int

// The tabs of the browser.
const (
	Sessions Tab = iota
	Now
	Results
	Knowledge
	Schedules
	System
	Settings
	tabs
)

func (t Tab) String() string {
	return [...]string{"Sessions", "Now", "Results", "Knowledge", "Schedules", "System", "Settings"}[t]
}

// Page is what a tab shows: a list of rows and what can be done with them.
type Page struct {
	Rows    []Row
	Actions []Action      // that do not depend on a row
	Empty   string        // shown if there are no rows
	Every   time.Duration // reload interval while the page is visible
}

// Row is an entry of a page.
type Row struct {
	Key  string // identifies it across reloads
	Head bool   // it is just a heading
	Mark string // one column in front of the text
	Tone Tone
	Text string
	Meta string // to the right of the text
	// Detail returns what is shown for the row next to the list.
	Detail  func(ctx context.Context) (Doc, error)
	Actions []Action
}

// Doc is a text to read, or an image. Markdown is set if the text is written
// in that.
type Doc struct {
	Title, Text string
	Markdown    bool
	Image       image.Image
}

// Text returns a Detail that is known already.
func (d Doc) Detail(context.Context) (Doc, error) { return d, nil }

// Tone is the meaning of a colour.
type Tone uint8

// The tones.
const (
	Plain Tone = iota
	Quiet
	Good
	Bad
	Strong
)

// Action is something that can be done with a key.
type Action struct {
	Key    ktui.Key
	Label  string
	Fields []Field // asked for first
	// Confirm is a question to answer with y first. If Word is set, that has
	// to be typed instead.
	Confirm, Word string
	// Do does it. The values are those of the fields by their names.
	Do func(ctx context.Context, values map[string]string) (Result, error)
	// local does it on the goroutine of the interface instead.
	local func(u *UI, values map[string]string)
}

// Field is an entry of a form.
type Field struct {
	Name, Label, Value, Hint string
	Options                  []string // the only values, if set
	Lines                    bool     // the value may have several lines
}

// Result tells the interface what to do after an action.
type Result struct {
	Notice string
	Prompt string    // text to put into the composer, never sent on its own
	Resume *Recovery // to send along with it
	Open   string    // the session to open
	New    bool      // start a new session
	Show   string    // the ID of a step in the transcript to go to
	Doc    *Doc      // to show
	Ask    *Approval
	Copy   string
	Reload bool // the page
}
