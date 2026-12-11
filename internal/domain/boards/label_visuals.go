package boards

import (
	"html/template"
	"strings"

	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

// LabelIconInfo describes one selectable monochrome icon for labels.
// Every icon is defined in internal/web/templates/_label_icons.html under symbol id="li-<Slug>".
type LabelIconInfo struct {
	Slug  string `json:"slug"`
	Label string `json:"label"`
}

// LabelPatterns is the curated set of 12 flat SVG patterns selectable for labels
// (every board background pattern except "fill", which is reserved for the board canvas).
var LabelPatterns = func() []BackgroundPatternInfo {
	out := make([]BackgroundPatternInfo, 0, len(BackgroundPatterns))
	for _, p := range BackgroundPatterns {
		if p.Slug == "fill" {
			continue
		}
		out = append(out, p)
	}
	return out
}()

var validLabelPatternSet = func() map[string]bool {
	m := make(map[string]bool, len(LabelPatterns))
	for _, p := range LabelPatterns {
		m[p.Slug] = true
	}
	return m
}()

// ValidLabelPattern reports whether s is a supported label pattern slug.
func ValidLabelPattern(s string) bool { return validLabelPatternSet[s] }

// NormalizeLabelPattern validates a label pattern slug: "" clears it; unknown slugs return ops.Invalid.
func NormalizeLabelPattern(s string) (string, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return "", nil
	}
	if validLabelPatternSet[s] {
		return s, nil
	}
	names := make([]string, len(LabelPatterns))
	for i, p := range LabelPatterns {
		names[i] = p.Slug
	}
	return "", ops.Invalid("invalid pattern: use " + strings.Join(names, ", ") + " or empty to clear")
}

// LabelIcons is the curated set of 24 monochrome 16x16 icons selectable for labels.
var LabelIcons = []LabelIconInfo{
	{Slug: "bug", Label: "Bug"},
	{Slug: "sparkle", Label: "Sparkle"},
	{Slug: "wrench", Label: "Wrench"},
	{Slug: "bolt", Label: "Bolt"},
	{Slug: "layers", Label: "Layers"},
	{Slug: "flame", Label: "Flame"},
	{Slug: "arrow-up", Label: "Arrow up"},
	{Slug: "minus", Label: "Medium"},
	{Slug: "arrow-down", Label: "Arrow down"},
	{Slug: "flag", Label: "Flag"},
	{Slug: "shield", Label: "Shield"},
	{Slug: "lock", Label: "Lock"},
	{Slug: "star", Label: "Star"},
	{Slug: "bookmark", Label: "Bookmark"},
	{Slug: "clock", Label: "Clock"},
	{Slug: "eye", Label: "Eye"},
	{Slug: "check", Label: "Check"},
	{Slug: "alert", Label: "Alert"},
	{Slug: "tag", Label: "Tag"},
	{Slug: "rocket", Label: "Rocket"},
	{Slug: "compass", Label: "Compass"},
	{Slug: "code", Label: "Code"},
	{Slug: "beaker", Label: "Beaker"},
	{Slug: "book", Label: "Book"},
}

var validLabelIconSet = func() map[string]bool {
	m := make(map[string]bool, len(LabelIcons))
	for _, ic := range LabelIcons {
		m[ic.Slug] = true
	}
	return m
}()

// ValidLabelIcon reports whether s is a supported built-in/religious SVG icon slug or monochrome symbol.
func ValidLabelIcon(s string) bool { return IsSVGLabelIcon(s) || validSymbolSet[s] }

// NormalizeLabelIcon validates a label icon (built-in/religious SVG slug or single monochrome catalog UTF-8 symbol):
// "" clears it; unknown slugs or colored emojis return ops.Invalid.
func NormalizeLabelIcon(s string) (string, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", nil
	}
	lower := strings.ToLower(trimmed)
	if validSVGIconSet[lower] {
		return lower, nil
	}
	sym := stripVariationSelector(trimmed)
	if slug, ok := legacyReligiousSVG[sym]; ok {
		return slug, nil
	}
	if validSymbolSet[sym] {
		return sym, nil
	}
	names := make([]string, len(LabelIcons))
	for i, ic := range LabelIcons {
		names[i] = ic.Slug
	}
	return "", ops.Invalid("invalid icon: use one of the monochrome UTF-8 symbols, built-in slugs (" + strings.Join(names, ", ") + "), religious SVG slugs (rel-*), or empty to clear")
}

func init() {
	web.AddFuncs(template.FuncMap{
		"boardsLabelPatterns":       func() []BackgroundPatternInfo { return LabelPatterns },
		"boardsLabelIcons":          func() []LabelIconInfo { return LabelIcons },
		"boardsLabelIconCategories": func() []LabelIconCategory { return LabelIconCategories },
		"boardsValidLabelPattern":   ValidLabelPattern,
		"boardsValidLabelIcon":      ValidLabelIcon,
		"boardsIsSVGIcon":           IsSVGLabelIcon,
		"boardsSVGIconSlug":         SVGLabelIconSlug,
		"boardsSymbolGlyph":         LabelSymbolGlyph,
	})
}
