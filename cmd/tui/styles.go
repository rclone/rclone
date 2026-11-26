//go:build !plan9 && !js && !aix

package tui

import (
	"fmt"
	"image/color"
	"os"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/textinput"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// palette is a set of colours, after the Catppuccin themes
type palette struct {
	mantle, crust, surface0, surface1, overlay, text, subtext    string
	mauve, blue, teal, green, peach, yellow, red, pink, lavender string
}

// mocha is for dark terminals
var mocha = palette{
	mantle: "#181825", crust: "#11111b", surface0: "#313244", surface1: "#45475a",
	overlay: "#6c7086", text: "#cdd6f4", subtext: "#a6adc8",
	mauve: "#cba6f7", blue: "#89b4fa", teal: "#94e2d5", green: "#a6e3a1",
	peach: "#fab387", yellow: "#f9e2af", red: "#f38ba8", pink: "#f5c2e7", lavender: "#b4befe",
}

// latte is for light terminals
var latte = palette{
	mantle: "#e6e9ef", crust: "#dce0e8", surface0: "#ccd0da", surface1: "#bcc0cc",
	overlay: "#8c8fa1", text: "#4c4f69", subtext: "#6c6f85",
	mauve: "#8839ef", blue: "#1e66f5", teal: "#179299", green: "#40a02b",
	peach: "#fe640b", yellow: "#df8e1d", red: "#d20f39", pink: "#ea76cb", lavender: "#7287fd",
}

// The colours and styles in use. applyTheme sets them.
var (
	pal palette

	colorAccent, colorTeal color.Color

	styleTitle, styleDim, styleError, styleOK, styleWarn, styleDir, styleMarked lipgloss.Style
	styleCursor, styleCursorDim, styleBorder, styleBorderFocus                  lipgloss.Style
	styleBadge, styleBadgeDanger, styleBadgeInfo, styleKey, styleHead           lipgloss.Style
	styleButton, styleButtonFocus, styleDangerFocus                             lipgloss.Style
	stylePill, stylePillActive, stylePillPath, styleField                       lipgloss.Style
)

func init() {
	applyTheme(true)
}

// setTheme chooses the colours. With "auto" a first guess comes from
// COLORFGBG, and the background colour that the terminal reports wins.
func (a *app) setTheme(name string) error {
	switch name {
	case "dark", "light":
		applyTheme(name == "dark")
	case "auto":
		if dark, ok := darkFromEnv(os.Getenv("COLORFGBG")); ok {
			applyTheme(dark)
		}
	default:
		return fmt.Errorf("unknown --theme %q: use auto, dark or light", name)
	}
	a.theme = name
	a.help = newHelp()
	return nil
}

// darkFromEnv reads COLORFGBG, which many terminals set to "fg;bg" with
// ANSI colour numbers. Background 7 and 9 to 15 are light colours.
func darkFromEnv(v string) (dark, ok bool) {
	if v == "" {
		return false, false
	}
	parts := strings.Split(v, ";")
	bg, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil {
		return false, false
	}
	return !(bg == 7 || (bg >= 9 && bg <= 15)), true
}

// applyTheme picks the dark or the light palette
func applyTheme(dark bool) {
	p := latte
	if dark {
		p = mocha
	}
	pal = p
	c := lipgloss.Color
	colorAccent = c(p.mauve)
	colorTeal = c(p.teal)
	s := lipgloss.NewStyle
	styleTitle = s().Bold(true)
	styleDim = s().Foreground(c(p.overlay))
	styleError = s().Foreground(c(p.red))
	styleOK = s().Foreground(c(p.green))
	styleWarn = s().Foreground(c(p.yellow))
	styleDir = s().Foreground(c(p.blue)).Bold(true)
	styleMarked = s().Foreground(c(p.peach)).Bold(true)
	styleCursor = s().Background(c(p.surface0))
	styleCursorDim = s().Background(c(p.mantle))
	styleBorder = s().Foreground(c(p.surface1))
	styleBorderFocus = s().Foreground(c(p.mauve))
	styleBadge = s().Foreground(c(p.crust)).Background(c(p.peach)).Bold(true)
	styleBadgeDanger = s().Foreground(c(p.crust)).Background(c(p.red)).Bold(true)
	styleBadgeInfo = s().Foreground(c(p.crust)).Background(c(p.teal))
	styleKey = s().Foreground(c(p.mauve)).Bold(true)
	styleHead = s().Foreground(c(p.overlay)).Bold(true)
	styleButton = s().Padding(0, 1).Foreground(c(p.text)).Background(c(p.surface0))
	styleButtonFocus = s().Padding(0, 1).Foreground(c(p.crust)).Background(c(p.mauve)).Bold(true)
	styleDangerFocus = s().Padding(0, 1).Foreground(c(p.crust)).Background(c(p.red)).Bold(true)
	stylePill = s().Foreground(c(p.text)).Background(c(p.surface1))
	stylePillActive = s().Foreground(c(p.crust)).Background(c(p.mauve)).Bold(true)
	stylePillPath = s().Foreground(c(p.text)).Background(c(p.surface0))
	styleField = s().Foreground(c(p.text)).Background(c(p.surface0))
}

func newHelp() help.Model {
	h := help.New()
	h.Styles.ShortKey = styleKey
	h.Styles.ShortDesc = styleDim
	h.Styles.ShortSeparator = styleDim
	h.Styles.FullKey = styleKey
	h.Styles.FullDesc = lipgloss.NewStyle()
	h.Styles.FullSeparator = styleDim
	h.Styles.Ellipsis = styleDim
	return h
}

// newInput makes a single line text input with a steady cursor
func newInput(prompt, value string) textinput.Model {
	in := textinput.New()
	s := textinput.DefaultDarkStyles()
	s.Cursor.Blink = false
	s.Focused.Prompt = styleKey
	s.Focused.Text = lipgloss.NewStyle()
	s.Blurred.Text = lipgloss.NewStyle()
	in.SetStyles(s)
	in.Prompt = prompt
	in.SetValue(value)
	in.Focus()
	return in
}

// fit pads or truncates s to exactly width cells
func fit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := ansi.StringWidth(s)
	if w > width {
		return ansi.Truncate(s, width, "…")
	}
	return s + strings.Repeat(" ", width-w)
}

// fitLeft is like fit but cuts from the left, which keeps the end of a path
func fitLeft(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := ansi.StringWidth(s)
	if w > width {
		return ansi.TruncateLeft(s, w-width+1, "…")
	}
	return s + strings.Repeat(" ", width-w)
}

// alignRight pads s on the left to width cells
func alignRight(s string, width int) string {
	w := ansi.StringWidth(s)
	if w >= width {
		return fit(s, width)
	}
	return strings.Repeat(" ", width-w) + s
}

// pillBox draws a rounded box with a ready made title in the top border
func pillBox(title string, lines []string, width, height int, border lipgloss.Style) string {
	if width < 6 || height < 2 {
		return ""
	}
	inner := width - 2
	top := border.Render("─") + title
	if ansi.StringWidth(top) > inner {
		top = ansi.Truncate(top, inner, "…")
	}
	top += border.Render(strings.Repeat("─", inner-ansi.StringWidth(top)))
	var sb strings.Builder
	sb.WriteString(border.Render("╭") + top + border.Render("╮") + "\n")
	for i := 0; i < height-2; i++ {
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		sb.WriteString(border.Render("│") + fit(line, inner) + border.Render("│") + "\n")
	}
	sb.WriteString(border.Render("╰" + strings.Repeat("─", inner) + "╯"))
	return sb.String()
}

// wrap word wraps text to width
func wrap(text string, width int) []string {
	if width < 10 {
		width = 10
	}
	return strings.Split(ansi.Wrap(text, width, ""), "\n")
}
