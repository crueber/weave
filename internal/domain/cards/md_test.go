package cards

import (
	"strings"
	"testing"
	"time"
)

func TestRenderMarkdownOrderedLists(t *testing.T) {
	// Tight repeated "1." -> single <ol> with 3 items
	tight := string(RenderMarkdown("1. Alpha\n1. Beta\n1. Gamma"))
	if strings.Count(tight, "<ol>") != 1 || strings.Count(tight, "<li>") != 3 {
		t.Fatalf("tight 1. list: got %s", tight)
	}

	// Loose repeated "1." separated by blank lines -> still a single <ol>
	loose := string(RenderMarkdown("1. First\n\n1. Second\n\n1. Third"))
	if strings.Count(loose, "<ol>") != 1 || strings.Count(loose, "<li>") != 3 {
		t.Fatalf("loose 1. list must stay one <ol>: got %s", loose)
	}

	// Repeated "1." with nested sub-bullets and continuation lines -> single outer <ol>
	nested := string(RenderMarkdown("1. First item\n   - sub one\n   - sub two\n\n1. Second item\n   continued line\n1. Third item"))
	if strings.Count(nested, "<ol>") != 1 {
		t.Fatalf("nested sub-bullets split outer <ol>: got %s", nested)
	}
	if !strings.Contains(nested, "<ul><li>sub one</li><li>sub two</li></ul>") {
		t.Fatalf("missing nested <ul> inside <li>: got %s", nested)
	}
	if !strings.Contains(nested, "Second item<br>continued line") {
		t.Fatalf("missing indented continuation line: got %s", nested)
	}

	// Explicit start number > 1 preserved
	started := string(RenderMarkdown("4. Fourth\n5. Fifth"))
	if !strings.Contains(started, `<ol start="4">`) || strings.Count(started, "<li>") != 2 {
		t.Fatalf("explicit start number: got %s", started)
	}

	// Indented continuation after a nested sub-list must NOT split the outer <ol>.
	afterSub := string(RenderMarkdown("1. a\n   1. b\n   more text\n2. c"))
	if strings.Contains(afterSub, `start="2"`) || strings.Count(afterSub, "<ol>") != 2 {
		t.Fatalf("indented continuation after nested list split outer <ol>: got %s", afterSub)
	}
	if !strings.Contains(afterSub, "<ol><li>b</li></ol><br>more text</li><li>c</li></ol>") {
		t.Fatalf("unexpected HTML for continuation after nested list: %s", afterSub)
	}
}

func TestRenderMarkdownLinearOnBlankLineRuns(t *testing.T) {
	// Previously O(n^2): 20,000 blank lines inside a list took ~620-757ms, and 4x input scaled ~16x (~2.5-3s).
	// Verify both linear scaling (4x input << 16x time) and a tight wall-clock bound.
	measure := func(n int) time.Duration {
		in := "1. start\n" + strings.Repeat("\n", n) + "2. end"
		t0 := time.Now()
		out := string(RenderMarkdown(in))
		elapsed := time.Since(t0)
		if strings.Count(out, "<ol>") != 1 || !strings.Contains(out, "<li>end</li>") {
			t.Fatalf("n=%d unexpected render output: %s", n, out)
		}
		return elapsed
	}
	_ = measure(100) // warm up regexes / allocations
	// Best of three: one GC pause on a few-millisecond baseline otherwise makes the ratio meaningless.
	best := func(n int) time.Duration {
		d := time.Duration(1<<62 - 1)
		for i := 0; i < 3; i++ {
			if x := measure(n); x < d {
				d = x
			}
		}
		return d
	}
	dSmall := best(10000)
	dLarge := best(40000)
	// For 4x input O(n) is ~4x and O(n^2) ~16x. A 100ms floor absorbs GC jitter on a tiny baseline;
	// the absolute bound below still catches real super-linear behaviour (the old renderer took ~2.5s).
	if dLarge > 8*dSmall+100*time.Millisecond {
		t.Fatalf("RenderMarkdown scaled super-linearly: 10k=%v, 40k=%v (ratio=%.1fx)", dSmall, dLarge, float64(dLarge)/float64(max(dSmall, time.Nanosecond)))
	}
	// On 40,000 blank lines, O(n^2) takes ~2.5-3s (and >15s under -race); O(n) stays well under 1s even with -race.
	if dLarge > time.Second {
		t.Fatalf("RenderMarkdown took %v on 40,000 blank lines (expected linear O(n))", dLarge)
	}
}

func TestRenderMarkdownTables(t *testing.T) {
	// Standard GFM table with empty leading header cell, empty trailing body cell, and inline formatting (mirrors card screenshot).
	src := strings.Join([]string{
		"What needs the owner",
		"",
		"| | Real-feed update | Tauri-to-Go bridge | Other |",
		"| --- | --- | --- | --- |",
		"| macOS | **Needs you.** See [docs](https://example.com) | Proven locally | |",
		"| Linux | `container` | Real feed | _Wayland_ |",
		"",
		"After table.",
	}, "\n")
	got := string(RenderMarkdown(src))
	for _, want := range []string{
		`<p>What needs the owner</p>`,
		`<div class="cards-md-table"><table><thead><tr><th></th><th>Real-feed update</th><th>Tauri-to-Go bridge</th><th>Other</th></tr></thead><tbody>`,
		`<tr><td>macOS</td><td><strong>Needs you.</strong> See <a href="https://example.com" target="_blank" rel="noopener nofollow ugc">docs</a></td><td>Proven locally</td><td></td></tr>`,
		`<tr><td>Linux</td><td><code>container</code></td><td>Real feed</td><td><em>Wayland</em></td></tr>`,
		`</tbody></table></div><p>After table.</p>`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("table render missing %q\ngot: %s", want, got)
		}
	}

	// Column alignment (left, center, right) using CSP-safe classes (no inline style=).
	aligned := string(RenderMarkdown("Left | Center | Right\n:--- | :---: | ---:\na | b | c"))
	if strings.Contains(aligned, "style=") {
		t.Fatalf("table must not emit inline styles: %s", aligned)
	}
	wantAligned := `<div class="cards-md-table"><table><thead><tr><th>Left</th><th class="cards-ta-c">Center</th><th class="cards-ta-r">Right</th></tr></thead><tbody><tr><td>a</td><td class="cards-ta-c">b</td><td class="cards-ta-r">c</td></tr></tbody></table></div>`
	if aligned != wantAligned {
		t.Fatalf("aligned table:\n got: %s\nwant: %s", aligned, wantAligned)
	}

	// Escaped pipes and pipes inside inline code spans stay inside their cell.
	pipes := string(RenderMarkdown("| Expr | Notes |\n| --- | --- |\n| `a|b` | foo \\| bar |"))
	if !strings.Contains(pipes, "<td><code>a|b</code></td><td>foo | bar</td>") {
		t.Fatalf("escaped/code pipes broke cell split: %s", pipes)
	}

	// Short rows are padded; extra cells are truncated to the header column count.
	uneven := string(RenderMarkdown("| A | B |\n| --- | --- |\n| only-one |\n| one | two | three |"))
	if !strings.Contains(uneven, "<tr><td>only-one</td><td></td></tr><tr><td>one</td><td>two</td></tr>") {
		t.Fatalf("uneven rows: %s", uneven)
	}

	// Header-only table (no body rows) renders thead without empty tbody.
	hdrOnly := string(RenderMarkdown("| Col |\n| --- |"))
	if hdrOnly != `<div class="cards-md-table"><table><thead><tr><th>Col</th></tr></thead></table></div>` {
		t.Fatalf("header-only table: %s", hdrOnly)
	}

	// Non-tables: mismatched column count, missing pipe in delimiter, or table inside fenced code.
	mismatch := string(RenderMarkdown("| A | B |\n| --- |"))
	if strings.Contains(mismatch, "<table>") {
		t.Fatalf("mismatched delimiter must not render as table: %s", mismatch)
	}
	noPipe := string(RenderMarkdown("Heading\n---\nBody"))
	if strings.Contains(noPipe, "<table>") {
		t.Fatalf("non-pipe separator must not render as table: %s", noPipe)
	}
	fenced := string(RenderMarkdown("```\n| A | B |\n| --- | --- |\n| 1 | 2 |\n```"))
	if strings.Contains(fenced, "<table>") {
		t.Fatalf("table inside fenced code must stay code: %s", fenced)
	}

	// XSS / escaping inside table header and body cells.
	xss := string(RenderMarkdown("| <script>alert(1)</script> | [bad](javascript:alert(1)) |\n| --- | --- |\n| <img onerror=alert(1) src=x> | safe |"))
	for _, bad := range []string{"<script>", `href="javascript:`, "<a ", "<img"} {
		if strings.Contains(xss, bad) {
			t.Fatalf("table leaked unescaped %q: %s", bad, xss)
		}
	}
	if !strings.Contains(xss, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("expected escaped script text: %s", xss)
	}
}
