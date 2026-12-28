package tui

import ktui "github.com/BackendStack21/kTerminalUI"

// theme is a set of styles. There is one accent colour, and meaning is never
// carried by colour alone.
type theme struct {
	name                         string
	base                         ktui.Style // everything, if it has a background
	text, quiet, accent          ktui.Style
	good, bad, strong, sel, mark ktui.Style
	code                         ktui.Style
}

func newTheme(name string, fg, bg, accent, good, bad ktui.Color) theme {
	code := ktui.Style{Fg: accent}
	if accent == 0 {
		code.Attr = ktui.Bold // no style at all would mean the one of the library
	}
	return theme{
		name:   name,
		base:   ktui.Style{Fg: fg, Bg: bg},
		quiet:  ktui.Style{Attr: ktui.Dim},
		accent: ktui.Style{Fg: accent},
		code:   code,
		good:   ktui.Style{Fg: good},
		bad:    ktui.Style{Fg: bad},
		strong: ktui.Style{Attr: ktui.Bold},
		sel:    ktui.Style{Fg: accent, Attr: ktui.Bold},
		mark:   ktui.Style{Attr: ktui.Reverse},
	}
}

var themes = []theme{
	newTheme("terminal", 0, 0, ktui.Cyan, ktui.Green, ktui.Red),
	newTheme("dark", ktui.RGB(0xd8dee9), ktui.RGB(0x16181d), ktui.RGB(0x7fb8d8), ktui.RGB(0x8fbf8f), ktui.RGB(0xe06c75)),
	newTheme("light", ktui.RGB(0x24292f), ktui.RGB(0xfbfaf7), ktui.RGB(0x0b6e99), ktui.RGB(0x2f7d4f), ktui.RGB(0xc0392b)),
	newTheme("mono", 0, 0, 0, 0, 0),
}

func themeNames() []string {
	names := make([]string, len(themes))
	for i, t := range themes {
		names[i] = t.name
	}
	return names
}

func themeNamed(name string) *theme {
	for i := range themes {
		if themes[i].name == name {
			return &themes[i]
		}
	}
	return &themes[0]
}

func (t *theme) tone(tone Tone) ktui.Style {
	switch tone {
	case Quiet:
		return t.quiet
	case Good:
		return t.good
	case Bad:
		return t.bad
	case Strong:
		return t.strong
	}
	return t.text
}
