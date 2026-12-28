package main

import (
	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/session"
)

// conversation is the session state of one interactive client: which session
// its long-lived agent works on, and what has to happen when it moves to
// another one. All of it belongs to the goroutine that runs the turns.
type conversation struct {
	store *session.Store
	agent *odek.Agent
	info  *wsConnInfo

	sess *session.Session
	// Session-level token economics (cumulative across all turns).
	inputTokens, outputTokens int
	// ranOn is the session that ran a turn here since it was attached.
	// leave runs the end-of-session memory step for it when the client moves
	// to another session (or none), as a disconnect does; a session that was
	// only viewed is left without one.
	ranOn string
}

// leave ends the client's work on the current session unless it is nextID.
func (c *conversation) leave(nextID string) {
	if c.sess != nil && c.sess.ID == nextID {
		return
	}
	if c.sess != nil {
		// The engine's untrusted-span record belongs to the session being
		// left; the next one starts from its own file.
		leaveSessionTaint(c.store, c.agent, c.sess.ID)
		if c.sess.ID == c.ranOn {
			endWSSessionMemoryFn(c.agent.Memory(), c.sess)
		}
	}
	c.ranOn = ""
}

// detach leaves the client without a current session: the next prompt without
// a session_id creates a new one, starting from an empty memory buffer and
// zero session token totals, and background wakes for the previous session no
// longer target this client.
func (c *conversation) detach() {
	c.leave("")
	c.sess = nil
	c.inputTokens, c.outputTokens = 0, 0
	c.info.setLive("", false)
	c.agent.SetEventSessionID("")
	if mm := c.agent.Memory(); mm != nil {
		mm.ClearBuffer()
	}
}

// attach makes sess the current session and resets the in-memory buffer to
// its saved state. Without the clear, switching to a session whose saved
// buffer is empty keeps the PREVIOUS session's lines live: the turn runs with
// the old context and the post-turn save persists those lines into the new
// session's file (cross-session buffer bleed).
func (c *conversation) attach(sess *session.Session) {
	c.leave(sess.ID)
	c.sess = sess
	if mm := c.agent.Memory(); mm != nil {
		mm.ClearBuffer()
		if len(sess.Buffer) > 0 {
			mm.RestoreBuffer(sess.Buffer)
		}
	}
}

// ran records that a turn returned with sess as the current session.
func (c *conversation) ran(sess *session.Session) {
	c.sess = sess
	if sess != nil {
		c.ranOn = sess.ID
	}
}
