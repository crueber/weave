package cards

import (
	"html"
	"html/template"
	"regexp"
	"strconv"
	"strings"

	"github.com/crueber/weave/internal/realtime"
)

func rtEvent(name, room string, data any) realtime.Event {
	return realtime.Event{Name: name, Room: room, Data: data}
}

var (
	reCode        = regexp.MustCompile("`([^`\n]+)`")
	reBold        = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	reItalicStar  = regexp.MustCompile(`(^|[^*\w])\*([^*\n]+)\*($|[^*\w])`)
	reItalicUnder = regexp.MustCompile(`(^|[^_\w])_([^_\n]+)_($|[^_\w])`)
	reStrike      = regexp.MustCompile(`~~([^~\n]+)~~`)
	reLink        = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^\s)]+|mailto:[^\s)]+)\)`)
	reHead        = regexp.MustCompile(`^(#{1,3})\s+(.*)$`)
	reUL          = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	reOL          = regexp.MustCompile(`^(\s*)(\d+)[.)]\s+(.*)$`)
	reTask        = regexp.MustCompile(`^\[([ xX])\]\s+(.*)$`)
)

func formatEmphasis(s string) string {
	s = reBold.ReplaceAllString(s, "<strong>$1</strong>")
	s = reItalicStar.ReplaceAllString(s, "$1<em>$2</em>$3")
	s = reItalicUnder.ReplaceAllString(s, "$1<em>$2</em>$3")
	s = reStrike.ReplaceAllString(s, "<del>$1</del>")
	return s
}

func inline(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = html.EscapeString(s)
	var codes []string
	s = reCode.ReplaceAllStringFunc(s, func(m string) string {
		inner := m[1 : len(m)-1]
		tok := "\x00C" + strconv.Itoa(len(codes)) + "\x00"
		codes = append(codes, "<code>"+inner+"</code>")
		return tok
	})
	var links []string
	s = reLink.ReplaceAllStringFunc(s, func(m string) string {
		sub := reLink.FindStringSubmatch(m)
		tok := "\x00L" + strconv.Itoa(len(links)) + "\x00"
		links = append(links, `<a href="`+sub[2]+`" target="_blank" rel="noopener nofollow ugc">`+formatEmphasis(sub[1])+`</a>`)
		return tok
	})
	s = formatEmphasis(s)
	for i, l := range links {
		s = strings.ReplaceAll(s, "\x00L"+strconv.Itoa(i)+"\x00", l)
	}
	for i, c := range codes {
		s = strings.ReplaceAll(s, "\x00C"+strconv.Itoa(i)+"\x00", c)
	}
	return s
}

func indentWidth(s string) int {
	n := 0
	for _, r := range s {
		if r == '\t' {
			n += 4
		} else {
			n++
		}
	}
	return n
}

func renderListItem(text string) string {
	if t := reTask.FindStringSubmatch(text); t != nil {
		chk := ""
		if t[1] != " " {
			chk = " checked"
		}
		return `<li class="cards-task"><input type="checkbox" disabled` + chk + "> " + inline(t[2])
	}
	return "<li>" + inline(text)
}

// RenderMarkdown renders the markdown-lite subset used by card descriptions:
// headings, bold, italic, strike, inline code, fenced code, links (http/https/mailto),
// bullet/numbered/task lists (including loose lists and nested sub-lists) and quotes.
// Input is HTML-escaped first, so the output is safe.
func RenderMarkdown(src string) template.HTML {
	var b strings.Builder
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var para []string
	list := ""      // active outer list tag: "" | "ul" | "ol"
	listIndent := 0 // leading indent of the active outer list
	inLI := false   // whether an outer <li> is currently open
	subList := ""   // active nested sub-list tag inside the open <li>: "" | "ul" | "ol"
	flushPara := func() {
		if len(para) > 0 {
			b.WriteString("<p>" + strings.Join(para, "<br>") + "</p>")
			para = nil
		}
	}
	closeSubList := func() {
		if subList != "" {
			b.WriteString("</" + subList + ">")
			subList = ""
		}
	}
	closeLI := func() {
		closeSubList()
		if inLI {
			b.WriteString("</li>")
			inLI = false
		}
	}
	closeList := func() {
		closeLI()
		if list != "" {
			b.WriteString("</" + list + ">")
			list = ""
			listIndent = 0
		}
	}
	openList := func(t string, indent, start int) {
		if list != t {
			closeList()
			if t == "ol" && start > 1 {
				b.WriteString(`<ol start="` + strconv.Itoa(start) + `">`)
			} else {
				b.WriteString("<" + t + ">")
			}
			list = t
			listIndent = indent
		} else {
			closeLI()
		}
	}
	openSubList := func(t string, start int) {
		if subList != t {
			closeSubList()
			if t == "ol" && start > 1 {
				b.WriteString(`<ol start="` + strconv.Itoa(start) + `">`)
			} else {
				b.WriteString("<" + t + ">")
			}
			subList = t
		}
	}
	// O(n) monotonic cursor for next non-blank line (prevents O(n^2) scans on long blank runs).
	scanPos := 0
	nextNonBlank := func(from int) string {
		if scanPos < from {
			scanPos = from
		}
		for scanPos < len(lines) && strings.TrimSpace(lines[scanPos]) == "" {
			scanPos++
		}
		if scanPos < len(lines) {
			return lines[scanPos]
		}
		return ""
	}
	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		if strings.HasPrefix(strings.TrimSpace(ln), "```") {
			flushPara()
			closeList()
			var code []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
				code = append(code, lines[i])
			}
			b.WriteString("<pre><code>" + html.EscapeString(strings.Join(code, "\n")) + "</code></pre>")
			continue
		}
		if strings.TrimSpace(ln) == "" {
			flushPara()
			if list != "" {
				// Keep loose ordered/unordered lists open when the next non-blank line continues the same list,
				// is an indented nested sub-list item, or is an indented continuation of the current item.
				nxt := nextNonBlank(i + 1)
				keep := false
				if m := reOL.FindStringSubmatch(nxt); m != nil {
					ind := indentWidth(m[1])
					keep = (list == "ol" && ind <= listIndent+1) || (inLI && ind >= listIndent+2)
				} else if m := reUL.FindStringSubmatch(nxt); m != nil {
					ind := indentWidth(m[1])
					keep = (list == "ul" && ind <= listIndent+1) || (inLI && ind >= listIndent+2)
				} else if inLI && nxt != "" && indentWidth(nxt[:len(nxt)-len(strings.TrimLeft(nxt, " \t"))]) >= listIndent+2 {
					keep = true
				}
				if !keep {
					closeList()
				}
			}
			continue
		}
		if m := reHead.FindStringSubmatch(ln); m != nil {
			flushPara()
			closeList()
			n := string(rune('0' + len(m[1]) + 2))
			b.WriteString("<h" + n + ">" + inline(m[2]) + "</h" + n + ">")
			continue
		}
		if m := reUL.FindStringSubmatch(ln); m != nil {
			flushPara()
			ind := indentWidth(m[1])
			if inLI && ind >= listIndent+2 {
				openSubList("ul", 1)
				b.WriteString(renderListItem(m[2]) + "</li>")
			} else {
				openList("ul", ind, 1)
				b.WriteString(renderListItem(m[2]))
				inLI = true
			}
			continue
		}
		if m := reOL.FindStringSubmatch(ln); m != nil {
			flushPara()
			ind := indentWidth(m[1])
			start, _ := strconv.Atoi(m[2])
			if inLI && ind >= listIndent+2 {
				openSubList("ol", start)
				b.WriteString("<li>" + inline(m[3]) + "</li>")
			} else {
				openList("ol", ind, start)
				b.WriteString("<li>" + inline(m[3]))
				inLI = true
			}
			continue
		}
		if strings.HasPrefix(ln, ">") {
			flushPara()
			closeList()
			b.WriteString("<blockquote>" + inline(strings.TrimSpace(strings.TrimPrefix(ln, ">"))) + "</blockquote>")
			continue
		}
		// Indented continuation line inside an active list item stays inside the <li> (closing any nested sub-list first).
		if inLI && indentWidth(ln[:len(ln)-len(strings.TrimLeft(ln, " \t"))]) >= listIndent+2 {
			closeSubList()
			b.WriteString("<br>" + inline(strings.TrimSpace(ln)))
			continue
		}
		closeList()
		para = append(para, inline(ln))
	}
	flushPara()
	closeList()
	return template.HTML(b.String())
}
