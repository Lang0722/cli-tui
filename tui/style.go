package tui

import (
	"image/color"
	"math"
	"os"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
)

// Palette follows the Codex style guide: default fg for most text, dim for
// secondary, bold for headers, cyan for accents/selection, green for success
// and additions, red for errors and deletions, magenta for the agent brand.
// Only ANSI colors are used for text so gnome-terminal's palette (Tango,
// Solarized, ...) is respected; RGB is used only for tinted backgrounds that
// are derived from the terminal's real background (queried via OSC 11).
type Styles struct {
	hlCache  map[hlKey][]Line // highlightLines results
	hlBytes  int
	hlLast   hlLast                         // the last block tokenized (to extend)
	hlExtend bool                           // a streaming answer is rendering
	hlStyles map[hlStyleKey]*lipgloss.Style // shared per token type

	Plain   lipgloss.Style
	Dim     lipgloss.Style
	Bold    lipgloss.Style
	Italic  lipgloss.Style
	Accent  lipgloss.Style // cyan
	AccentB lipgloss.Style // cyan bold
	Green   lipgloss.Style
	GreenB  lipgloss.Style
	Red     lipgloss.Style
	RedB    lipgloss.Style
	Magenta lipgloss.Style
	Yellow  lipgloss.Style
	Code    lipgloss.Style
	Link    lipgloss.Style
	ListNum lipgloss.Style // ordered list markers (Codex: light blue)

	// LinkLabelOnly shows markdown links as their label with an OSC 8
	// hyperlink (VTE/gnome-terminal, kitty, iTerm2, WezTerm, ...). Off for
	// terminals without OSC 8, which get "label (url)" like Codex does.
	LinkLabelOnly bool

	// Cwd is the session's working directory: local file links under it
	// show relative paths.
	Cwd string

	// UserBg is the band behind submitted/editable prompts. Zero when the
	// terminal background is unknown.
	UserBg    lipgloss.Style
	HistoryBg lipgloss.Style // submitted prompts: lighter than the composer
	DiffAdd   lipgloss.Style // diff row tints (truecolor + known background)
	DiffDel   lipgloss.Style
	diffTint  bool
	hasBg     bool
	hasFg     bool

	// Keys lets hints show the (possibly remapped) shortcut of an action.
	Keys      *keymap
	bg, fg    [3]uint8
	trueColor bool
}

func newStyles() *Styles {
	n := lipgloss.NewStyle()
	s := &Styles{
		Plain:         n,
		Dim:           n.Faint(true),
		Bold:          n.Bold(true),
		Italic:        n.Italic(true),
		Accent:        n.Foreground(lipgloss.Cyan),
		AccentB:       n.Foreground(lipgloss.Cyan).Bold(true),
		Green:         n.Foreground(lipgloss.Green),
		GreenB:        n.Foreground(lipgloss.Green).Bold(true),
		Red:           n.Foreground(lipgloss.Red),
		RedB:          n.Foreground(lipgloss.Red).Bold(true),
		Magenta:       n.Foreground(lipgloss.Magenta),
		Yellow:        n.Foreground(lipgloss.Yellow),
		Code:          n.Foreground(lipgloss.Cyan),
		Link:          n.Foreground(lipgloss.Cyan).Underline(true),
		ListNum:       n.Foreground(lipgloss.BrightBlue),
		UserBg:        n,
		HistoryBg:     n,
		LinkLabelOnly: linkLabelOnly(),
		fg:            [3]uint8{204, 204, 204},
		bg:            [3]uint8{0, 0, 0},
	}
	return s
}

func rgb(c color.Color) [3]uint8 {
	r, g, b, _ := c.RGBA()
	return [3]uint8{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)}
}

func isLight(c [3]uint8) bool {
	y := 0.299*float64(c[0]) + 0.587*float64(c[1]) + 0.114*float64(c[2])
	return y > 128
}

func blend(top, bottom [3]uint8, alpha float64) [3]uint8 {
	var out [3]uint8
	for i := range 3 {
		out[i] = uint8(math.Round(float64(top[i])*alpha + float64(bottom[i])*(1-alpha)))
	}
	return out
}

func toColor(c [3]uint8) color.Color { return color.RGBA{c[0], c[1], c[2], 255} }

// stylesVersion is everything set after start that changes how cells
// render: the pager's cached transcript is redrawn when it changes.
type stylesVersion struct {
	bg, fg                         [3]uint8
	hasBg, hasFg, trueColor, label bool
	cwd                            string
	keys                           *keymap
}

func (s *Styles) version() stylesVersion {
	return stylesVersion{s.bg, s.fg, s.hasBg, s.hasFg, s.trueColor, s.LinkLabelOnly, s.Cwd, s.Keys}
}

// SetBackground is called with the terminal's reported background color.
// Like Codex, prompts get a fill 12% toward white on dark themes and 4%
// toward black on light themes.
func (s *Styles) SetBackground(c color.Color) {
	s.bg = rgb(c)
	s.hasBg = true
	var top [3]uint8
	alpha := 0.12
	if isLight(s.bg) {
		top, alpha = [3]uint8{0, 0, 0}, 0.04
	} else {
		top = [3]uint8{255, 255, 255}
	}
	s.UserBg = lipgloss.NewStyle().Background(toColor(blend(top, s.bg, alpha)))
	// Submitted prompts: white 16% on dark, black 2% on light (Codex
	// history_prompt_style).
	hAlpha := 0.16
	if isLight(s.bg) {
		hAlpha = 0.02
	}
	s.HistoryBg = lipgloss.NewStyle().Background(toColor(blend(top, s.bg, hAlpha)))
	s.updateDiffTint()
}

// SetTrueColor records whether the terminal renders 24-bit color.
func (s *Styles) SetTrueColor(v bool) {
	s.trueColor = v
	s.updateDiffTint()
}

// updateDiffTint sets Codex' diff backgrounds: dark #212922 / #3C170F,
// light GitHub-style pastels. Only with truecolor and a known background;
// otherwise diffs use foreground colors alone (like Codex on ANSI-16).
func (s *Styles) updateDiffTint() {
	s.diffTint = s.hasBg && s.trueColor
	if !s.diffTint {
		return
	}
	add, del := [3]uint8{0x21, 0x29, 0x22}, [3]uint8{0x3c, 0x17, 0x0f}
	if isLight(s.bg) {
		add, del = [3]uint8{0xe6, 0xff, 0xec}, [3]uint8{0xff, 0xeb, 0xe9}
	}
	s.DiffAdd = lipgloss.NewStyle().Background(toColor(add))
	s.DiffDel = lipgloss.NewStyle().Background(toColor(del))
}

// blinkOff alternates every 600 ms (Codex' running-bullet blink between
// "•" and a dim "◦").
func blinkOff() bool { return (time.Since(processStart)/(600*time.Millisecond))%2 == 1 }

func (s *Styles) SetForeground(c color.Color) { s.fg, s.hasFg = rgb(c), true }

// text is the terminal's text color (assumed from the background when
// the terminal didn't report it).
func (s *Styles) text() [3]uint8 {
	switch {
	case s.hasFg:
		return s.fg
	case isLight(s.bg):
		return [3]uint8{0, 0, 0}
	}
	return [3]uint8{229, 229, 229}
}

// reasoningTint styles reasoning text: italic and a gray between the
// text and background colors, so it reads apart from the answer even
// where bold would cancel faint (VTE). Spans with a color of their own
// (code, links) keep it, dimmed. Without a known background or truecolor
// it is Codex's dim italic.
func (s *Styles) reasoningTint(l Line) Line {
	tinted := s.hasBg && s.trueColor
	gray := toColor(blend(s.text(), s.bg, 0.6))
	out := make(Line, len(l))
	for i, sp := range l {
		x := sp.Style.Italic(true)
		_, none := x.GetForeground().(lipgloss.NoColor)
		if tinted && none {
			x = x.Foreground(gray)
		} else {
			x = x.Faint(true)
		}
		out[i] = Span{Text: sp.Text, Style: &x}
	}
	return out
}

var processStart = time.Now()

// Shimmer renders text with a moving highlight band (Codex "Working" header).
// Falls back to dim/plain/bold steps when the terminal bg is unknown.
func (s *Styles) Shimmer(text string) Line {
	runes := []rune(text)
	if len(runes) == 0 {
		return nil
	}
	const padding = 10
	period := len(runes) + padding*2
	sweep := 2.0
	elapsed := time.Since(processStart).Seconds()
	pos := int(math.Mod(elapsed, sweep) / sweep * float64(period))
	const half = 5.0
	out := make(Line, 0, len(runes))
	for i, r := range runes {
		dist := math.Abs(float64(i + padding - pos))
		t := 0.0
		if dist <= half {
			t = 0.5 * (1 + math.Cos(math.Pi*dist/half))
		}
		var st lipgloss.Style
		if s.hasBg && s.trueColor {
			base := blend(s.text(), s.bg, 0.55)
			c := blend(s.text(), base, t)
			st = lipgloss.NewStyle().Foreground(toColor(c)).Bold(true)
		} else {
			switch {
			case t < 0.2:
				st = s.Dim
			case t < 0.6:
				st = s.Plain
			default:
				st = s.Bold
			}
		}
		out = append(out, S(string(r), st))
	}
	return out
}

// spinner frames used for the terminal title while working.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func spinnerFrame() string {
	i := int(time.Since(processStart)/(80*time.Millisecond)) % len(spinnerFrames)
	return spinnerFrames[i]
}

// osc8Supported reports whether web links may show just their label (an
// OSC 8 hyperlink), like Codex markdown_render/web_links.rs: only in
// terminals known to click them, and never through a multiplexer, which
// may not pass the links on.
func osc8Supported() bool { return osc8For(os.Getenv) }

// linkLabelOnly is the default of Styles.LinkLabelOnly (tests pin it).
var linkLabelOnly = osc8Supported

func osc8For(env func(string) string) bool {
	term := env("TERM")
	if env("TMUX") != "" || env("TMUX_PANE") != "" || env("ZELLIJ") != "" || env("ZELLIJ_SESSION_NAME") != "" ||
		env("STY") != "" || term == "dumb" || strings.HasPrefix(term, "screen") || strings.HasPrefix(term, "tmux") {
		return false
	}
	switch env("TERM_PROGRAM") {
	case "Apple_Terminal", "WarpTerminal":
		return false
	case "ghostty", "iTerm.app", "WezTerm", "vscode", "rex":
		return true
	}
	for _, k := range []string{"KITTY_WINDOW_ID", "WEZTERM_EXECUTABLE", "WEZTERM_VERSION", "ALACRITTY_WINDOW_ID",
		"ALACRITTY_SOCKET", "WT_SESSION", "KONSOLE_VERSION", "VTE_VERSION", "GNOME_TERMINAL_SCREEN"} {
		if env(k) != "" {
			return true
		}
	}
	switch term {
	case "xterm-kitty", "xterm-ghostty", "alacritty", "wezterm":
		return true
	}
	return false // unknown terminal: keep destinations visible
}

// key is the hint label of a keymap action, "" when it is unbound.
func (st *Styles) key(id string) string {
	km := st.Keys
	if km == nil {
		km = defaultKeymap()
		st.Keys = km
	}
	return km.primary(id)
}

// transcriptHint is "(⌃t to view transcript)" with the current key.
func (st *Styles) transcriptHint() string {
	if k := st.key("global.open_transcript"); k != "" {
		return " (" + k + " to view transcript)"
	}
	return ""
}
