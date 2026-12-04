package boards

import (
	"html/template"
	"math"
	"regexp"
	"strings"

	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

// Colour model
//
// A colour is either a lowercase "#rrggbb" or, for compatibility, a Planka palette name
// (labels and old lists store those) or one of the Weave presets below.
//
//   - boards.color and lists.color written through the ops are ALWAYS normalised to
//     lowercase #rrggbb (presets and Planka names are resolved on write), so the value
//     is portable (export/import, project page) and has exactly one validator.
//   - labels.color keeps whatever the caller sent (name or hex) after strict validation.
//   - Rendering resolves any stored value through ResolveColor; an unknown value renders
//     as "no colour", never as raw text. Inline style values are only ever emitted from a
//     validated #rrggbb (see colorVarAttr), never from the stored string.

var hexColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Colors are the label / list colour names accepted by Weave (Planka palette).
var Colors = []string{"muddy-grey", "autumn-leafs", "morning-sky", "antique-blue", "egg-yellow", "desert-sand", "dark-granite",
	"fresh-salad", "lagoon-blue", "midnight-blue", "light-orange", "pumpkin-orange", "light-concrete", "sunny-grass", "navy-blue",
	"lilac-eyes", "apricot-red", "orange-peel", "silver-glint", "bright-moss", "deep-ocean", "summer-sky", "berry-red", "light-cocoa",
	"grey-stone", "tank-green", "coral-green", "sugar-plum", "pink-tulip", "shady-rust", "wet-rock", "wet-moss", "turquoise-sea",
	"lavender-fields", "piggy-red", "light-mud", "gun-metal", "modern-green", "french-coast", "sweet-lilac", "red-burgundy", "pirate-gold"}

var colorHex = map[string]string{
	"muddy-grey": "#8a8f98", "autumn-leafs": "#b4572d", "morning-sky": "#8ec5e6", "antique-blue": "#5b7f95", "egg-yellow": "#f2d04c",
	"desert-sand": "#d9bc8c", "dark-granite": "#4b535c", "fresh-salad": "#7cc576", "lagoon-blue": "#2e9bb8", "midnight-blue": "#1f3a6e",
	"light-orange": "#f5a65b", "pumpkin-orange": "#e8741e", "light-concrete": "#c3c7cc", "sunny-grass": "#a6d142", "navy-blue": "#26407a",
	"lilac-eyes": "#a98bd0", "apricot-red": "#ee7d6a", "orange-peel": "#f59a2c", "silver-glint": "#aeb6bf", "bright-moss": "#5fae3d",
	"deep-ocean": "#1b5e86", "summer-sky": "#58b4e8", "berry-red": "#c8324a", "light-cocoa": "#a98672", "grey-stone": "#7d858e",
	"tank-green": "#4f6b3c", "coral-green": "#3fa88a", "sugar-plum": "#8c4a7d", "pink-tulip": "#ee86b4", "shady-rust": "#8c4b2f",
	"wet-rock": "#566370", "wet-moss": "#5d7a4f", "turquoise-sea": "#2bc3c0", "lavender-fields": "#9b95e0", "piggy-red": "#f29aa5",
	"light-mud": "#b9a58a", "gun-metal": "#3a4249", "modern-green": "#2f9e6a", "french-coast": "#4a7fd1", "sweet-lilac": "#c9a6e8",
	"red-burgundy": "#8a1f33", "pirate-gold": "#c9951f",
}

// validColor accepts exactly #rrggbb, a Planka palette name or a Weave preset name.
func validColor(c string) bool {
	_, ok := ResolveColor(c)
	return ok
}

// colorStr extracts a colour string from a string or *string template argument.
func colorStr(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case *string:
		if v != nil {
			return *v
		}
	}
	return ""
}

// Preset is a named palette colour: a mid-tone that stays legible as a flat 3px bar in
// both themes and is only ever used as a tint (12-22%) over large surfaces.
type Preset struct{ Name, Label, Hex string }

// Presets is the curated palette offered by the board and list colour pickers.
var Presets = []Preset{
	{"crimson", "Crimson", "#d6455d"},
	{"orange", "Orange", "#e8772e"},
	{"amber", "Amber", "#e0a526"},
	{"lime", "Lime", "#7fb83f"},
	{"green", "Green", "#2f9e6a"},
	{"teal", "Teal", "#1fa1a1"},
	{"sky", "Sky", "#3a9bdc"},
	{"blue", "Blue", "#3e63dd"},
	{"indigo", "Indigo", "#6a5fd6"},
	{"violet", "Violet", "#9a5fd0"},
	{"pink", "Pink", "#d6579a"},
	{"slate", "Slate", "#6b7a8c"},
}

var presetHex = func() map[string]string {
	m := map[string]string{}
	for _, p := range Presets {
		m[p.Name] = p.Hex
	}
	return m
}()

// IsHexColor reports whether s is exactly #rrggbb.
func IsHexColor(s string) bool { return hexColorRe.MatchString(s) }

// ResolveColor maps a stored/accepted colour (hex, preset name or Planka name) to a
// lowercase #rrggbb. ok is false for anything else (including the empty string).
func ResolveColor(s string) (hex string, ok bool) {
	s = strings.TrimSpace(s)
	switch {
	case IsHexColor(s):
		return strings.ToLower(s), true
	case presetHex[s] != "":
		return presetHex[s], true
	case colorHex[s] != "":
		return colorHex[s], true
	}
	return "", false
}

// NormalizeColor validates a colour for a board or list: "" clears it (returns ""), a
// preset or Planka name resolves to hex, #rrggbb is lowercased; anything else is an error.
func NormalizeColor(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if h, ok := ResolveColor(s); ok {
		return h, nil
	}
	return "", ops.Invalid("invalid color: use #rrggbb, a preset name (" + presetNames() + ") or empty to clear")
}

func presetNames() string {
	n := make([]string, len(Presets))
	for i, p := range Presets {
		n[i] = p.Name
	}
	return strings.Join(n, ", ")
}

// Card colouring modes (boards.card_color_mode).
const (
	CardColorPill = "pill"
	CardColorFill = "fill"
)

func validCardColorMode(m string) bool { return m == CardColorPill || m == CardColorFill }

func fillColorIdx(mode string, labels []TileLabel) (string, int) {
	if mode != CardColorFill || len(labels) == 0 {
		return "", -1
	}
	for i, l := range labels {
		if strings.TrimSpace(l.Color) == "" {
			continue // explicitly colourless label: never hijacks card colour
		}
		if h, ok := ResolveColor(l.Color); ok {
			return h, i
		}
		return "", -1 // unresolvable colour does not fall through
	}
	return "", -1
}

// FillColor is the card-fill precedence rule: the FIRST label with a resolvable colour
// (labels are ordered by group position then label position) decides the colour; colourless
// labels are skipped so pattern/icon-only labels never hijack a card's colour. Colours are
// never mixed. Returns "" when the board is not in fill mode or no label has a colour.
func FillColor(mode string, labels []TileLabel) string {
	h, _ := fillColorIdx(mode, labels)
	return h
}

// FillPattern returns the first valid label pattern on a card when in fill mode ("" otherwise).
func FillPattern(mode string, labels []TileLabel) string {
	if mode != CardColorFill || len(labels) == 0 {
		return ""
	}
	for _, l := range labels {
		if ValidLabelPattern(l.Pattern) {
			return l.Pattern
		}
	}
	return ""
}

// PillPattern returns the pattern slug to render on a pill in pill mode: the label's own
// pattern when set, or else—when the label is coloured—the first pattern from a colourless
// modifier label on the same card so pattern always patterns the colour however it is present.
func PillPattern(l TileLabel, labels []TileLabel) string {
	if ValidLabelPattern(l.Pattern) {
		return l.Pattern
	}
	if _, hasColor := ResolveColor(l.Color); !hasColor {
		return ""
	}
	for _, other := range labels {
		if _, ok := ResolveColor(other.Color); !ok && ValidLabelPattern(other.Pattern) {
			return other.Pattern
		}
	}
	return ""
}

// TileIcons returns the card's labels that carry a valid icon, in display order.
func TileIcons(labels []TileLabel) []TileLabel {
	var out []TileLabel
	for _, l := range labels {
		if ValidLabelIcon(l.Icon) {
			out = append(out, l)
		}
	}
	return out
}

// ChipLabels returns the labels of a filled card that still get a chip. The label whose
// colour drove the card fill is skipped; unnamed labels carry no text and are skipped.
func ChipLabels(mode string, labels []TileLabel) []TileLabel {
	h, idx := fillColorIdx(mode, labels)
	if h == "" || idx < 0 {
		return nil
	}
	var out []TileLabel
	for i, l := range labels {
		if i == idx {
			continue
		}
		if l.Name != "" {
			out = append(out, l)
		}
	}
	return out
}

// LabelClassAndStyle returns the CSS class suffix and inline CSS variable attribute for any label
// colour (named Planka/preset colour -> cards-color-<name>, #rrggbb -> is-hex + --lc/--lc-fg, empty -> is-neutral).
func LabelClassAndStyle(c string) (cls string, style template.HTMLAttr) {
	c = strings.TrimSpace(c)
	h, ok := ResolveColor(c)
	if !ok {
		return "is-neutral", ""
	}
	if IsHexColor(c) {
		return "is-hex", template.HTMLAttr(` style="--lc:` + h + `;--lc-fg:` + ReadableOn(h) + `"`)
	}
	return "cards-color-" + c, ""
}

// LabelPatternAttr emits data-label-pattern="<pat>" when pat is a valid label pattern.
func LabelPatternAttr(pat string) template.HTMLAttr {
	if !ValidLabelPattern(pat) {
		return ""
	}
	return template.HTMLAttr(` data-label-pattern="` + pat + `"`)
}

// colorVarAttr renders ` <extra> style="--name:#rrggbb"` from a validated colour, or ""
// when c does not resolve. Only the validated hex ever reaches the attribute.
func colorVarAttr(name, extra string, c any) template.HTMLAttr {
	h, ok := ResolveColor(colorStr(c))
	if !ok {
		return ""
	}
	return template.HTMLAttr(" " + extra + ` style="` + name + `:` + h + `"`)
}

// Contrast helpers (WCAG relative luminance); used for tests and available to renderers
// that need a readable foreground on a saturated fill. The shipped design uses tints so
// --fg always works.

func srgbLin(v float64) float64 {
	if v <= 0.03928 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}

// Luminance returns the WCAG relative luminance of #rrggbb (0 for invalid input).
func Luminance(hex string) float64 {
	h, ok := ResolveColor(hex)
	if !ok {
		return 0
	}
	var c [3]float64
	for i := 0; i < 3; i++ {
		var n int
		for _, ch := range h[1+2*i : 3+2*i] {
			n = n*16 + hexVal(byte(ch))
		}
		c[i] = srgbLin(float64(n) / 255)
	}
	return 0.2126*c[0] + 0.7152*c[1] + 0.0722*c[2]
}

func hexVal(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	}
	return 0
}

// Contrast is the WCAG contrast ratio between two colours.
func Contrast(a, b string) float64 {
	la, lb := Luminance(a), Luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// ReadableOn returns "#ffffff" or "#000000", whichever has the higher contrast on bg.
func ReadableOn(bg string) string {
	if Contrast(bg, "#ffffff") >= Contrast(bg, "#000000") {
		return "#ffffff"
	}
	return "#000000"
}

func init() {
	web.AddFuncs(template.FuncMap{
		// boardsListAttr: attributes for a column root; empty when the list has no colour.
		"boardsListAttr": func(c any) template.HTMLAttr { return colorVarAttr("--list-color", "data-colored", c) },
		// boardsBoardAttr: attributes for the board shell (colour, pattern, image).
		"boardsBoardAttr": func(b Board) template.HTMLAttr {
			var sb strings.Builder
			if b.Color != nil {
				sb.WriteString(string(colorVarAttr("--board-color", "data-board-color", *b.Color)))
			}
			hasImg := b.BackgroundImageID != nil && *b.BackgroundImageID != ""
			hasPat := !hasImg && b.BackgroundPattern != nil && ValidPattern(*b.BackgroundPattern)
			switch {
			case hasImg:
				sb.WriteString(` data-board-bg="image"`)
			case hasPat:
				sb.WriteString(` data-board-bg="pattern" data-board-pattern="` + *b.BackgroundPattern + `"`)
			case b.Color != nil && *b.Color != "":
				sb.WriteString(` data-board-bg="color"`)
			}
			return template.HTMLAttr(sb.String())
		},
		// boardsTileFill: attributes for a tile root in fill mode (colour and/or pattern).
		"boardsTileFill": func(t Tile, p *PageData) template.HTMLAttr {
			if p == nil {
				return ""
			}
			h := FillColor(p.Board.CardColorMode, t.Labels)
			pat := FillPattern(p.Board.CardColorMode, t.Labels)
			var sb strings.Builder
			if h != "" {
				sb.WriteString(` data-card-fill="1" style="--card-color:` + h + `"`)
			}
			if pat != "" {
				sb.WriteString(` data-card-pattern="` + pat + `"`)
			}
			return template.HTMLAttr(sb.String())
		},
		// boardsTileFilled: true when the tile is drawn as a filled card (fill mode and a label has a colour).
		"boardsTileFilled": func(t Tile, p *PageData) bool { return p != nil && FillColor(p.Board.CardColorMode, t.Labels) != "" },
		// boardsTileFillLabel: returns the label driving the fill colour, if any (for screen-reader labels).
		"boardsTileFillLabel": func(t Tile, p *PageData) *TileLabel {
			if p == nil {
				return nil
			}
			_, idx := fillColorIdx(p.Board.CardColorMode, t.Labels)
			if idx < 0 {
				return nil
			}
			l := t.Labels[idx]
			return &l
		},
		// boardsPillPattern: pattern slug to overlay on a pill in pill mode (or "" when none).
		"boardsPillPattern": func(l TileLabel, t Tile) string { return PillPattern(l, t.Labels) },
		// boardsTileIcons: labels on the tile that carry a monochrome icon.
		"boardsTileIcons": func(t Tile) []TileLabel { return TileIcons(t.Labels) },
		// boardsChipLabels: in fill mode, the labels that still get a (neutral text) chip: every named label except
		// the one whose colour is the card fill. Unnamed labels carry no text and are skipped.
		"boardsChipLabels": func(t Tile, p *PageData) []TileLabel { return ChipLabels(p.Board.CardColorMode, t.Labels) },
		"boardsPresets":    func() []Preset { return Presets },
		"boardsHexOf": func(c any) string {
			h, _ := ResolveColor(colorStr(c))
			return h
		},
		"boardsHasColor": func(c any) bool {
			_, ok := ResolveColor(colorStr(c))
			return ok
		},
		"boardsLabelStyle": func(c any) template.HTMLAttr { return colorVarAttr("--lc", "", c) },
		"boardsLabelClass": func(c any) string {
			cls, _ := LabelClassAndStyle(colorStr(c))
			return cls
		},
		"boardsLabelAttr": func(c any) template.HTMLAttr {
			_, st := LabelClassAndStyle(colorStr(c))
			return st
		},
		"boardsLabelPatAttr": func(pat string) template.HTMLAttr { return LabelPatternAttr(pat) },
		"boardsPillAttrs": func(c any) template.HTMLAttr {
			s := strings.TrimSpace(colorStr(c))
			if s == "" {
				return template.HTMLAttr(` data-label-neutral="1"`)
			}
			if h, ok := ResolveColor(s); ok {
				return template.HTMLAttr(` style="background:` + h + `;color:` + ReadableOn(h) + `;--lc-fg:` + ReadableOn(h) + `"`)
			}
			return template.HTMLAttr(` data-label-neutral="1"`)
		},
	})
}
