package boards

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

// LabelIconEntry is one selectable icon in the picker: either a built-in monochrome SVG slug or a strict BMP UTF-8 symbol.
type LabelIconEntry struct {
	Value    string `json:"value"`
	Label    string `json:"label"`
	Keywords string `json:"keywords"`
	Category string `json:"category"`
	IsSVG    bool   `json:"isSvg,omitempty"`
}

// LabelIconCategory groups related monochrome label icons for per-project settings and the picker UI.
type LabelIconCategory struct {
	ID          string           `json:"id"`
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Items       []LabelIconEntry `json:"items"`
}

var builtinIconEntries = []LabelIconEntry{
	{Value: "bug", Label: "Bug", Keywords: "defect issue error insect", Category: "builtin", IsSVG: true},
	{Value: "sparkle", Label: "Sparkle", Keywords: "feature shiny new magic star", Category: "builtin", IsSVG: true},
	{Value: "wrench", Label: "Wrench", Keywords: "tool fix repair chore maintenance", Category: "builtin", IsSVG: true},
	{Value: "bolt", Label: "Bolt", Keywords: "fast power lightning quick urgent", Category: "builtin", IsSVG: true},
	{Value: "layers", Label: "Layers", Keywords: "stack architecture frontend backend", Category: "builtin", IsSVG: true},
	{Value: "flame", Label: "Flame", Keywords: "hot fire critical burn blocker", Category: "builtin", IsSVG: true},
	{Value: "arrow-up", Label: "Arrow up", Keywords: "high priority raise", Category: "builtin", IsSVG: true},
	{Value: "minus", Label: "Medium", Keywords: "dash neutral normal middle", Category: "builtin", IsSVG: true},
	{Value: "arrow-down", Label: "Arrow down", Keywords: "low priority drop", Category: "builtin", IsSVG: true},
	{Value: "flag", Label: "Flag", Keywords: "milestone mark report goal", Category: "builtin", IsSVG: true},
	{Value: "shield", Label: "Shield", Keywords: "security guard protect safe", Category: "builtin", IsSVG: true},
	{Value: "lock", Label: "Lock", Keywords: "private auth secret blocked", Category: "builtin", IsSVG: true},
	{Value: "star", Label: "Star", Keywords: "favorite important highlight", Category: "builtin", IsSVG: true},
	{Value: "bookmark", Label: "Bookmark", Keywords: "save ref docs pinned", Category: "builtin", IsSVG: true},
	{Value: "clock", Label: "Clock", Keywords: "time wait schedule later", Category: "builtin", IsSVG: true},
	{Value: "eye", Label: "Eye", Keywords: "watch review inspect view", Category: "builtin", IsSVG: true},
	{Value: "check", Label: "Check", Keywords: "done verified ok pass", Category: "builtin", IsSVG: true},
	{Value: "alert", Label: "Alert", Keywords: "warning caution attention", Category: "builtin", IsSVG: true},
	{Value: "tag", Label: "Tag", Keywords: "label version release category", Category: "builtin", IsSVG: true},
	{Value: "rocket", Label: "Rocket", Keywords: "launch deploy ship fast", Category: "builtin", IsSVG: true},
	{Value: "compass", Label: "Compass", Keywords: "explore guide direction nav", Category: "builtin", IsSVG: true},
	{Value: "code", Label: "Code", Keywords: "dev engineer script syntax", Category: "builtin", IsSVG: true},
	{Value: "beaker", Label: "Beaker", Keywords: "test experiment lab qa science", Category: "builtin", IsSVG: true},
	{Value: "book", Label: "Book", Keywords: "docs manual guide read wiki", Category: "builtin", IsSVG: true},
}

func sym(cat, glyph, label, keywords string) LabelIconEntry {
	return LabelIconEntry{Value: glyph, Label: label, Keywords: keywords, Category: cat}
}

func svgIcon(cat, slug, label, keywords string) LabelIconEntry {
	return LabelIconEntry{Value: slug, Label: label, Keywords: keywords, Category: cat, IsSVG: true}
}

// LabelIconCategories lists all 10 monochrome label icon categories in display order (all enabled by default).
var LabelIconCategories = []LabelIconCategory{
	{
		ID:          "builtin",
		Title:       "Built-in icons",
		Description: "Weave's crisp monochrome 16x16 SVG icons.",
		Items:       builtinIconEntries,
	},
	{
		ID:          "arrows",
		Title:       "Arrows",
		Description: "Directional, workflow, return, double, and curved monochrome arrows.",
		Items: []LabelIconEntry{
			sym("arrows", "←", "Left arrow", "west back previous"),
			sym("arrows", "↑", "Up arrow", "north raise high top"),
			sym("arrows", "→", "Right arrow", "east next forward go"),
			sym("arrows", "↓", "Down arrow", "south lower bottom drop"),
			sym("arrows", "↔", "Left right arrow", "horizontal both sync bidirectional"),
			sym("arrows", "↕", "Up down arrow", "vertical resize sort"),
			sym("arrows", "↖", "North west arrow", "up left corner"),
			sym("arrows", "↗", "North east arrow", "up right external grow"),
			sym("arrows", "↘", "South east arrow", "down right trend"),
			sym("arrows", "↙", "South west arrow", "down left"),
			sym("arrows", "↩", "Leftwards arrow with hook", "undo return reply"),
			sym("arrows", "↪", "Rightwards arrow with hook", "forward redo indent"),
			sym("arrows", "↰", "Upwards arrow with tip leftwards", "turn left"),
			sym("arrows", "↱", "Upwards arrow with tip rightwards", "turn right"),
			sym("arrows", "↲", "Downwards arrow with tip leftwards", "enter"),
			sym("arrows", "↳", "Downwards arrow with tip rightwards", "subitem nested"),
			sym("arrows", "↵", "Downwards arrow with corner leftwards", "return newline enter"),
			sym("arrows", "↶", "Anticlockwise top semicircle arrow", "undo back"),
			sym("arrows", "↷", "Clockwise top semicircle arrow", "redo"),
			sym("arrows", "↺", "Anticlockwise open circle arrow", "refresh undo reset"),
			sym("arrows", "↻", "Clockwise open circle arrow", "reload sync repeat"),
			sym("arrows", "⇄", "Rightwards arrow over leftwards arrow", "swap exchange trade"),
			sym("arrows", "⇅", "Upwards arrow leftwards of downwards arrow", "reorder sort"),
			sym("arrows", "⇆", "Leftwards arrow over rightwards arrow", "exchange cycle"),
			sym("arrows", "⇐", "Leftwards double arrow", "implies left"),
			sym("arrows", "⇑", "Upwards double arrow", "shift up"),
			sym("arrows", "⇒", "Rightwards double arrow", "implies next lead"),
			sym("arrows", "⇓", "Downwards double arrow", "down double"),
			sym("arrows", "⇔", "Left right double arrow", "iff equivalent bidirectional"),
			sym("arrows", "⇕", "Up down double arrow", "vertical double"),
			sym("arrows", "⇤", "Leftwards arrow to bar", "start home tab"),
			sym("arrows", "⇥", "Rightwards arrow to bar", "end tab finish"),
			sym("arrows", "⇧", "Upwards white arrow", "shift upload capslock"),
			sym("arrows", "⇩", "Downwards white arrow", "download"),
			sym("arrows", "➔", "Heavy wide-headed rightwards arrow", "next pointer"),
			sym("arrows", "➜", "Heavy round-tipped rightwards arrow", "go send"),
			sym("arrows", "➤", "Black rightwards arrowhead", "play pointer forward"),
			sym("arrows", "⟵", "Long leftwards arrow", "long back"),
			sym("arrows", "⟶", "Long rightwards arrow", "long forward"),
			sym("arrows", "⟷", "Long left right arrow", "span range"),
			sym("arrows", "⟸", "Long leftwards double arrow", "long implies left"),
			sym("arrows", "⟹", "Long rightwards double arrow", "long implies right"),
			sym("arrows", "⟺", "Long left right double arrow", "long iff"),
			sym("arrows", "⟲", "Anticlockwise gapped circle arrow", "rotate left retry"),
			sym("arrows", "⟳", "Clockwise gapped circle arrow", "rotate right loop"),
		},
	},
	{
		ID:          "geometric",
		Title:       "Geometric shapes",
		Description: "Solid and outline monochrome squares, triangles, circles, diamonds, and polygons.",
		Items: []LabelIconEntry{
			sym("geometric", "■", "Black square", "box solid block stop"),
			sym("geometric", "□", "White square", "box outline empty"),
			sym("geometric", "▢", "White square with rounded corners", "rounded box"),
			sym("geometric", "▣", "White square containing black square", "nested box"),
			sym("geometric", "▤", "Square horizontal fill", "lines"),
			sym("geometric", "▥", "Square vertical fill", "bars"),
			sym("geometric", "▦", "Square orthogonal crosshatch", "grid"),
			sym("geometric", "▧", "Square upper left to lower right fill", "hatch"),
			sym("geometric", "▨", "Square upper right to lower left fill", "hatch"),
			sym("geometric", "▩", "Square diagonal crosshatch", "grid"),
			sym("geometric", "▬", "Black rectangle", "bar wide"),
			sym("geometric", "▭", "White rectangle", "bar outline"),
			sym("geometric", "▮", "Black vertical rectangle", "pillar bar"),
			sym("geometric", "▯", "White vertical rectangle", "pillar outline"),
			sym("geometric", "▲", "Black up-pointing triangle", "delta high pyramid"),
			sym("geometric", "△", "White up-pointing triangle", "delta outline"),
			sym("geometric", "▴", "Small up-pointing triangle", "caret up"),
			sym("geometric", "▵", "Small white up-pointing triangle", "caret outline"),
			sym("geometric", "▸", "Small right-pointing triangle", "caret next"),
			sym("geometric", "▹", "Small white right-pointing triangle", "caret outline"),
			sym("geometric", "►", "Black right-pointing pointer", "pointer forward"),
			sym("geometric", "▻", "White right-pointing pointer", "pointer outline"),
			sym("geometric", "▼", "Black down-pointing triangle", "low dropdown"),
			sym("geometric", "▽", "White down-pointing triangle", "nabla outline"),
			sym("geometric", "▾", "Small down-pointing triangle", "caret down"),
			sym("geometric", "▿", "Small white down-pointing triangle", "caret outline"),
			sym("geometric", "◂", "Small left-pointing triangle", "caret prev"),
			sym("geometric", "◃", "Small white left-pointing triangle", "caret outline"),
			sym("geometric", "◄", "Black left-pointing pointer", "pointer back"),
			sym("geometric", "◅", "White left-pointing pointer", "pointer outline"),
			sym("geometric", "◆", "Black diamond", "gem rhombus milestone"),
			sym("geometric", "◇", "White diamond", "gem outline"),
			sym("geometric", "◈", "White diamond containing black diamond", "nested diamond"),
			sym("geometric", "◉", "Fisheye", "target bullseye dot"),
			sym("geometric", "◊", "Lozenge", "rhombus diamond"),
			sym("geometric", "○", "White circle", "ring hollow open"),
			sym("geometric", "◌", "Dotted circle", "dashed placeholder"),
			sym("geometric", "◎", "Bullseye", "target ring"),
			sym("geometric", "●", "Black circle", "dot bullet filled"),
			sym("geometric", "◐", "Circle left half black", "progress half contrast"),
			sym("geometric", "◑", "Circle right half black", "progress half"),
			sym("geometric", "◒", "Circle bottom half black", "half filled"),
			sym("geometric", "◓", "Circle top half black", "half filled"),
			sym("geometric", "◔", "Circle upper right quadrant black", "quarter progress"),
			sym("geometric", "◕", "Circle except upper left quadrant black", "three quarter progress"),
			sym("geometric", "◖", "Left half black circle", "semicircle left"),
			sym("geometric", "◗", "Right half black circle", "semicircle right"),
			sym("geometric", "⬟", "Black pentagon", "polygon 5"),
			sym("geometric", "⬠", "White pentagon", "polygon outline 5"),
			sym("geometric", "⬡", "White hexagon", "hex outline hive"),
			sym("geometric", "⬢", "Black hexagon", "hex filled"),
			sym("geometric", "★", "Black star", "rating favorite filled"),
			sym("geometric", "☆", "White star", "rating outline"),
			sym("geometric", "✦", "Black four pointed star", "sparkle glint"),
			sym("geometric", "✧", "White four pointed star", "sparkle outline"),
			sym("geometric", "❖", "Black diamond minus white X", "ornament four"),
		},
	},
	{
		ID:          "weather",
		Title:       "Weather",
		Description: "Monochrome sky, temperature, and weather glyphs.",
		Items: []LabelIconEntry{
			sym("weather", "☀", "Sun", "sunny bright clear warm"),
			sym("weather", "☁", "Cloud", "overcast cloudy"),
			sym("weather", "☂", "Umbrella", "rain wet"),
			sym("weather", "☃", "Snowman", "winter snow cold"),
			sym("weather", "☄", "Comet", "meteor space star"),
			sym("weather", "☇", "Lightning", "storm bolt"),
			sym("weather", "☈", "Thunderstorm", "storm rain lightning"),
			sym("weather", "☼", "White sun with rays", "sunshine daylight"),
			sym("weather", "☽", "First quarter moon", "moon night crescent"),
			sym("weather", "☾", "Last quarter moon", "moon night crescent"),
			sym("weather", "❄", "Snowflake", "snow ice freeze cold"),
			sym("weather", "❅", "Tight trifoliate snowflake", "snow frost"),
			sym("weather", "❆", "Heavy chevron snowflake", "blizzard snow"),
			sym("weather", "℃", "Degree Celsius", "temperature metric"),
			sym("weather", "℉", "Degree Fahrenheit", "temperature imperial"),
			sym("weather", "°", "Degree sign", "temperature angle"),
			sym("weather", "⛆", "Rain", "shower drizzle weather"),
			sym("weather", "⛇", "Black snowman", "winter frost"),
		},
	},
	{
		ID:          "card-suits",
		Title:       "Card suits",
		Description: "Filled and outline playing-card suits.",
		Items: []LabelIconEntry{
			sym("card-suits", "♠", "Spade suit", "cards poker filled"),
			sym("card-suits", "♡", "White heart suit", "cards love outline"),
			sym("card-suits", "♢", "White diamond suit", "cards outline"),
			sym("card-suits", "♣", "Club suit", "cards clover filled"),
			sym("card-suits", "♤", "White spade suit", "cards outline"),
			sym("card-suits", "♥", "Heart suit", "cards love filled"),
			sym("card-suits", "♦", "Diamond suit", "cards filled"),
			sym("card-suits", "♧", "White club suit", "cards outline"),
		},
	},
	{
		ID:          "music",
		Title:       "Music notes",
		Description: "Musical notes and accidentals.",
		Items: []LabelIconEntry{
			sym("music", "♩", "Quarter note", "music beat audio"),
			sym("music", "♪", "Eighth note", "music song melody"),
			sym("music", "♫", "Beamed eighth notes", "music audio sound"),
			sym("music", "♬", "Beamed sixteenth notes", "music melody"),
			sym("music", "♭", "Music flat sign", "music pitch accidental"),
			sym("music", "♮", "Music natural sign", "music pitch accidental"),
			sym("music", "♯", "Music sharp sign", "music pitch hashtag"),
		},
	},
	{
		ID:          "religious",
		Title:       "Religious symbols",
		Description: "Crisp monochrome 16x16 religious, cultural, and philosophical SVG icons.",
		Items: []LabelIconEntry{
			svgIcon("religious", "rel-cross", "Latin cross", "christian church faith cross ✝"),
			svgIcon("religious", "rel-cross-outline", "Outlined Latin cross", "christian cross outlined shadowed ✞ ✟"),
			svgIcon("religious", "rel-maltese-cross", "Maltese cross", "cross heraldry ✠"),
			svgIcon("religious", "rel-star-of-david", "Star of David", "judaism hexagram jewish ✡"),
			svgIcon("religious", "rel-ankh", "Ankh", "egypt life cross ☥"),
			svgIcon("religious", "rel-orthodox-cross", "Orthodox cross", "christian eastern ☦"),
			svgIcon("religious", "rel-chi-rho", "Chi Rho", "christogram christian ☧"),
			svgIcon("religious", "rel-lorraine-cross", "Cross of Lorraine", "cross lorraine ☨"),
			svgIcon("religious", "rel-jerusalem-cross", "Cross of Jerusalem", "cross jerusalem ☩"),
			svgIcon("religious", "rel-crescent-star", "Star and crescent", "islam muslim crescent moon ☪"),
			svgIcon("religious", "rel-farsi", "Farsi symbol", "emblem iran ☫"),
			svgIcon("religious", "rel-khanda", "Adi Shakti Khanda", "sikhism sikh khanda ☬"),
			svgIcon("religious", "rel-peace", "Peace symbol", "peace harmony ☮"),
			svgIcon("religious", "rel-yin-yang", "Yin Yang", "tao balance harmony taoism ☯"),
			svgIcon("religious", "rel-dharma-wheel", "Wheel of Dharma", "buddhism dharma wheel ☸"),
			svgIcon("religious", "rel-om", "Devanagari Om", "hinduism om aum mantra ॐ"),
			svgIcon("religious", "rel-west-syriac-cross", "West Syriac cross", "cross syriac ♰"),
			svgIcon("religious", "rel-east-syriac-cross", "East Syriac cross", "cross syriac ♱"),
		},
	},
	{
		ID:          "dice",
		Title:       "Dice",
		Description: "Monochrome six-sided die faces (1–6).",
		Items: []LabelIconEntry{
			sym("dice", "⚀", "Die face 1", "one pip random game"),
			sym("dice", "⚁", "Die face 2", "two pips game"),
			sym("dice", "⚂", "Die face 3", "three pips game"),
			sym("dice", "⚃", "Die face 4", "four pips game"),
			sym("dice", "⚄", "Die face 5", "five pips game"),
			sym("dice", "⚅", "Die face 6", "six pips game"),
		},
	},
	{
		ID:          "zodiac",
		Title:       "Zodiac signs",
		Description: "Monochrome astrological zodiac symbols.",
		Items: []LabelIconEntry{
			sym("zodiac", "♈", "Aries", "ram astrology"),
			sym("zodiac", "♉", "Taurus", "bull astrology"),
			sym("zodiac", "♊", "Gemini", "twins astrology"),
			sym("zodiac", "♋", "Cancer", "crab astrology"),
			sym("zodiac", "♌", "Leo", "lion astrology"),
			sym("zodiac", "♍", "Virgo", "maiden astrology"),
			sym("zodiac", "♎", "Libra", "scales balance astrology"),
			sym("zodiac", "♏", "Scorpio", "scorpion astrology"),
			sym("zodiac", "♐", "Sagittarius", "archer astrology"),
			sym("zodiac", "♑", "Capricorn", "goat astrology"),
			sym("zodiac", "♒", "Aquarius", "water bearer astrology"),
			sym("zodiac", "♓", "Pisces", "fish astrology"),
		},
	},
	{
		ID:          "math",
		Title:       "Mathematical operators",
		Description: "Algebra, calculus, set theory, and logic symbols.",
		Items: []LabelIconEntry{
			sym("math", "±", "Plus-minus", "tolerance error margin"),
			sym("math", "×", "Multiplication", "times cross product"),
			sym("math", "÷", "Division", "divide obelus"),
			sym("math", "∀", "For all", "universal quantifier logic"),
			sym("math", "∂", "Partial differential", "calculus derivative"),
			sym("math", "∃", "There exists", "existential quantifier logic"),
			sym("math", "∅", "Empty set", "null void zero nothing"),
			sym("math", "∆", "Increment delta", "change diff triangle"),
			sym("math", "∇", "Nabla gradient", "del vector calculus"),
			sym("math", "∈", "Element of", "member set in"),
			sym("math", "∉", "Not an element of", "not member set"),
			sym("math", "∋", "Contains as member", "set owns"),
			sym("math", "∏", "N-ary product", "pi multiply"),
			sym("math", "∑", "N-ary summation", "sigma sum total"),
			sym("math", "−", "Minus sign", "subtract negative"),
			sym("math", "∓", "Minus-or-plus", "tolerance"),
			sym("math", "∗", "Asterisk operator", "star convolve"),
			sym("math", "∘", "Ring operator", "compose function degree"),
			sym("math", "√", "Square root", "radical check root"),
			sym("math", "∛", "Cube root", "radical root"),
			sym("math", "∝", "Proportional to", "ratio scale"),
			sym("math", "∞", "Infinity", "loop forever endless"),
			sym("math", "∠", "Angle", "geometry measure"),
			sym("math", "∧", "Logical and", "conjunction meet"),
			sym("math", "∨", "Logical or", "disjunction join"),
			sym("math", "∩", "Intersection", "set cap overlap"),
			sym("math", "∪", "Union", "set cup merge"),
			sym("math", "∫", "Integral", "calculus area"),
			sym("math", "∬", "Double integral", "calculus surface"),
			sym("math", "∮", "Contour integral", "calculus loop"),
			sym("math", "∴", "Therefore", "proof logic conclusion"),
			sym("math", "∵", "Because", "proof logic reason"),
			sym("math", "∼", "Tilde operator", "similar approx"),
			sym("math", "≅", "Approximately equal", "congruent isomorphic"),
			sym("math", "≈", "Almost equal", "estimate roughly"),
			sym("math", "≠", "Not equal", "different mismatch"),
			sym("math", "≡", "Identical to", "modulo congruent exact"),
			sym("math", "≤", "Less-than or equal to", "bound min"),
			sym("math", "≥", "Greater-than or equal to", "bound max"),
			sym("math", "≪", "Much less-than", "tiny shift"),
			sym("math", "≫", "Much greater-than", "huge shift"),
			sym("math", "⊂", "Subset of", "set child inside"),
			sym("math", "⊃", "Superset of", "set parent contains"),
			sym("math", "⊆", "Subset of or equal to", "set child"),
			sym("math", "⊇", "Superset of or equal to", "set parent"),
			sym("math", "⊕", "Circled plus", "xor direct sum"),
			sym("math", "⊖", "Circled minus", "symmetric difference"),
			sym("math", "⊗", "Circled times", "tensor cross"),
			sym("math", "⊘", "Circled division slash", "blocked quotient"),
			sym("math", "⊥", "Up tack", "perpendicular orthogonal bottom false"),
			sym("math", "⊢", "Right tack", "proves yields assertion"),
			sym("math", "⊨", "True", "entails satisfies models"),
			sym("math", "⋅", "Dot operator", "multiply dot scalar"),
			sym("math", "⋆", "Star operator", "star hodge"),
			sym("math", "⋮", "Vertical ellipsis", "more column"),
			sym("math", "⋯", "Midline horizontal ellipsis", "more continue"),
		},
	},
}

var (
	allCategoryIDs  []string
	validCategoryID = map[string]bool{}
	validSVGIconSet = map[string]bool{}
	validSymbolSet  = map[string]bool{}
	allIconMap      = map[string]LabelIconEntry{}
)

// legacyReligiousSVG preserves existing stored labels/imports/inputs that used the older UTF-8 religious symbols.
var legacyReligiousSVG = map[string]string{
	"✝": "rel-cross",
	"✞": "rel-cross-outline",
	"✟": "rel-cross-outline",
	"✠": "rel-maltese-cross",
	"✡": "rel-star-of-david",
	"☥": "rel-ankh",
	"☦": "rel-orthodox-cross",
	"☧": "rel-chi-rho",
	"☨": "rel-lorraine-cross",
	"☩": "rel-jerusalem-cross",
	"☪": "rel-crescent-star",
	"☫": "rel-farsi",
	"☬": "rel-khanda",
	"☮": "rel-peace",
	"☯": "rel-yin-yang",
	"☸": "rel-dharma-wheel",
	"ॐ": "rel-om",
	"♰": "rel-west-syriac-cross",
	"♱": "rel-east-syriac-cross",
}

func init() {
	for _, cat := range LabelIconCategories {
		allCategoryIDs = append(allCategoryIDs, cat.ID)
		validCategoryID[cat.ID] = true
		for _, item := range cat.Items {
			allIconMap[item.Value] = item
			if item.IsSVG {
				validSVGIconSet[item.Value] = true
			} else {
				validSymbolSet[item.Value] = true
			}
		}
	}
}

// AllLabelIconCategoryIDs returns the canonical ordered list of all label icon category IDs.
func AllLabelIconCategoryIDs() []string {
	out := make([]string, len(allCategoryIDs))
	copy(out, allCategoryIDs)
	return out
}

// ValidLabelIconCategory reports whether id is a recognized label icon category.
func ValidLabelIconCategory(id string) bool { return validCategoryID[id] }

// NormalizeLabelIconCategories validates, deduplicates, and canonically orders icon category IDs.
func NormalizeLabelIconCategories(in []string) ([]string, error) {
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(strings.ToLower(raw))
		if id == "" {
			continue
		}
		if !validCategoryID[id] {
			return nil, ops.Invalid("invalid labelIconCategory " + raw + "; valid: " + strings.Join(allCategoryIDs, ", "))
		}
		seen[id] = true
	}
	out := make([]string, 0, len(seen))
	for _, id := range allCategoryIDs {
		if seen[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// EnabledLabelIconCategories returns the icon categories enabled for projectID (inheriting ancestor overrides).
func EnabledLabelIconCategories(ctx context.Context, q db.ProjectQuerier, projectID string) []LabelIconCategory {
	eff := db.EffectiveLabelIconCategories(ctx, q, projectID, allCategoryIDs)
	enabled := make(map[string]bool, len(eff.Values))
	for _, id := range eff.Values {
		enabled[id] = true
	}
	out := make([]LabelIconCategory, 0, len(eff.Values))
	for _, cat := range LabelIconCategories {
		if enabled[cat.ID] {
			out = append(out, cat)
		}
	}
	return out
}

// SVGLabelIconSlug returns the SVG sprite slug for s (built-in or religious SVG slug, or legacy religious UTF-8 symbol).
func SVGLabelIconSlug(s string) string {
	if validSVGIconSet[s] {
		return s
	}
	return legacyReligiousSVG[stripVariationSelector(s)]
}

// IsSVGLabelIcon reports whether s resolves to a monochrome SVG icon in the sprite sheet.
func IsSVGLabelIcon(s string) bool { return SVGLabelIconSlug(s) != "" }

// LabelSymbolGlyph returns s with an explicit text variation selector (U+FE0E) when s is a valid catalog UTF-8 symbol.
func LabelSymbolGlyph(s string) string {
	if validSymbolSet[s] {
		return s + "\uFE0E"
	}
	return ""
}

func stripVariationSelector(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, "\uFE0E")
	s = strings.TrimSuffix(s, "\uFE0F")
	// Reject surrogate/multi-rune inputs when expecting a single symbol, after stripping VS15/VS16.
	if utf8.RuneCountInString(s) == 1 {
		return s
	}
	return s
}
