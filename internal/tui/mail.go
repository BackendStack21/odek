package tui

import "sync"

// Mail hands events to the interface. Text that arrives faster than it can be
// drawn is joined, so that a fast model costs a few large updates instead of
// thousands of small ones.
type Mail struct {
	// Post wakes the interface up, like ktui.Term.Post.
	Post func(data any)

	mu     sync.Mutex
	events []any
	posted bool
}

type mailed struct{ m *Mail }

// Put adds an event. It never blocks and may be called from any goroutine.
func (m *Mail) Put(ev any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := ev.(Text); ok && len(m.events) > 0 {
		if last, ok := m.events[len(m.events)-1].(*textRun); ok && last.thought == t.Thought {
			last.text = append(last.text, t.Text...)
			return
		}
	}
	if t, ok := ev.(Text); ok {
		ev = &textRun{thought: t.Thought, text: []byte(t.Text)}
	}
	m.events = append(m.events, ev)
	if !m.posted {
		m.posted = true
		m.Post(mailed{m})
	}
}

type textRun struct {
	thought bool
	text    []byte
}

func (m *Mail) take() []any {
	m.mu.Lock()
	defer m.mu.Unlock()
	events := m.events
	m.events, m.posted = nil, false
	return events
}
