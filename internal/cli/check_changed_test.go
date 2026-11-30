package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/pmlucero/retrace/internal/diff"
	"github.com/pmlucero/retrace/internal/divergence"
)

// entryPoint is a divergence point at a tool with a one-entry diff. An empty
// expected or received means the path is missing on that side.
func entryPoint(step int, tool, path, expected, received string) *diff.Point {
	p := toolPoint(step, "tool_use", tool)
	e := divergence.Entry{Path: path}
	if expected != "" {
		e.Expected = []byte(expected)
	}
	if received != "" {
		e.Received = []byte(received)
	}
	p.Diff = divergence.Diff{Entries: []divergence.Entry{e}}
	return p
}

func changedReport() checkReport {
	long := func(tail string) string { return `"` + strings.Repeat("x", 80) + tail + strings.Repeat("y", 80) + `"` }
	return checkReport{
		mode: "swap-model", model: "claude-haiku-4-5", repeat: 3, out: "out dir",
		sessions: []checkSession{
			{id: "short", replays: []replayOutcome{{outcome: outcomeIdentical}}},
			{id: "checkout-split", replays: []replayOutcome{
				// k=1 has no entry at step 3; k=2 has one, but k=1 wins.
				{outcome: outcomeDiverged, point: toolPoint(3, "tool_use", "search_orders")},
				{outcome: outcomeDiverged, point: entryPoint(3, "search_orders", "$.status", `"open"`, "")},
				{outcome: outcomeDiverged, point: entryPoint(5, "markup", "$.a", `"<b>[x](http://e.example)|</b>"`, `"2"`)},
			}},
			{id: "invoice-lookup", replays: []replayOutcome{
				// k=1 wins over k=2, whose entry differs.
				{outcome: outcomeDiverged, point: entryPoint(1, "get_invoice", "$.text", long("A"), long("B"))},
				{outcome: outcomeDiverged, point: entryPoint(1, "get_invoice", "$.other", `1`, `2`)},
				{outcome: outcomeDiverged, point: entryPoint(2, "lookup", "$.year", `2025`, `2026`)},
			}},
		},
	}
}

// AC-56: text and Markdown show the first entry of each point, from the
// lowest k, with a window for a long string, and keep session ids aligned.
func TestCheckChangedGolden(t *testing.T) {
	r := changedReport()
	var text bytes.Buffer
	if err := r.writeText(&text); err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "check/changed-text.txt", text.String())
	var md bytes.Buffer
	r.writeMarkdown(&md)
	checkGolden(t, "check/changed-markdown.txt", md.String())

	if !strings.Contains(text.String(), "replays in") || strings.Contains(md.String(), "replays in") {
		t.Errorf("replays in: text must have it, Markdown must not")
	}
	if strings.Contains(text.String(), "step 3 tool_use search_orders: ") {
		t.Errorf("a point whose lowest-k replay has no entry shows a line:\n%s", text.String())
	}
	if !strings.Contains(text.String(), "step 3 tool_use search_orders (2)") {
		t.Errorf("the point is not on the session line:\n%s", text.String())
	}
	if !strings.Contains(text.String(), "…") || strings.Contains(text.String(), "$.other") {
		t.Errorf("want a window for the long string and the entry of k=1 only:\n%s", text.String())
	}
	col := -1
	for _, l := range strings.Split(text.String(), "\n") {
		for _, id := range []string{"short", "checkout-split", "invoice-lookup"} {
			if strings.HasPrefix(l, "  "+id+" ") {
				rest := l[2+len(id):]
				c := 2 + len(id) + len(rest) - len(strings.TrimLeft(rest, " "))
				if col >= 0 && c != col {
					t.Errorf("session lines are not aligned: %q", l)
				}
				col = c
			}
		}
	}
	if strings.Contains(md.String(), "<b>") || strings.Contains(md.String(), "](http") {
		t.Errorf("Markdown markup in a diff value is not escaped:\n%s", md.String())
	}
}

// AC-56: at most 20 points with an entry show it; points without one do not
// count; the line says how many were not shown.
func TestCheckChangedLimit(t *testing.T) {
	var reps []replayOutcome
	for i := 1; i <= 23; i++ {
		reps = append(reps, replayOutcome{outcome: outcomeDiverged, point: entryPoint(i, "t", "$.a", `1`, `2`)})
		reps = append(reps, replayOutcome{outcome: outcomeDiverged, point: toolPoint(100+i, "tool_use", "t")})
	}
	r := checkReport{mode: "exact", repeat: 1, sessions: []checkSession{
		{id: "a", replays: reps[:20]}, {id: "b", replays: reps[20:]},
	}}
	shown, more := r.changedPoints()
	if len(shown) != maxChangedPoints || more != 3 {
		t.Fatalf("shown %d more %d, want %d and 3", len(shown), more, maxChangedPoints)
	}
	var text, md bytes.Buffer
	if err := r.writeText(&text); err != nil {
		t.Fatal(err)
	}
	r.writeMarkdown(&md)
	const note = "3 more divergence points not shown; --format json has every divergence"
	for name, out := range map[string]string{"text": text.String(), "markdown": md.String()} {
		want := note
		if name == "markdown" {
			want = markdownText(note)
		}
		if !strings.Contains(out, want) {
			t.Errorf("%s lacks %q:\n%s", name, want, out)
		}
		if n := strings.Count(out, "1 → 2"); n != maxChangedPoints {
			t.Errorf("%s shows %d entries, want %d", name, n, maxChangedPoints)
		}
	}
	r.sessions = r.sessions[:1]
	if _, more := r.changedPoints(); more != 0 {
		t.Errorf("more = %d, want 0 with 10 points that have an entry", more)
	}
}
