package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/pmlucero/retrace/internal/diff"
	"github.com/pmlucero/retrace/internal/divergence"
	"github.com/pmlucero/retrace/internal/replay"
)

// rep repeats s n times.
func rep(s string, n int) string { return strings.Repeat(s, n) }

// jstr is a compact JSON string: head, the changed character mark, tail.
func jstr(head, mark, tail string) []byte { return []byte(`"` + head + mark + tail + `"`) }

// AC-55: diff values are a window around the change (spec §6.4).
func TestDiffValues(t *testing.T) {
	const ell = "…"
	for _, tc := range []struct {
		name         string
		a, b         []byte
		wantA, wantB string
	}{
		{
			// The quote is position 0, so the first mark is at position 59.
			name:  "differ at 59 is cut at the end",
			a:     jstr(rep("a", 58), "X", rep("b", 100)),
			b:     jstr(rep("a", 58), "Y", rep("b", 100)),
			wantA: `"` + rep("a", 58) + "X" + rep("b", 19) + ell,
			wantB: `"` + rep("a", 58) + "Y" + rep("b", 19) + ell,
		},
		{
			name:  "differ at 60 is a window",
			a:     jstr(rep("a", 59), "X", rep("b", 100)),
			b:     jstr(rep("a", 59), "Y", rep("b", 100)),
			wantA: ell + rep("a", 20) + "X" + rep("b", 57) + ell,
			wantB: ell + rep("a", 20) + "Y" + rep("b", 57) + ell,
		},
		{
			name:  "differ at 100 is a window that ends the value",
			a:     jstr(rep("a", 99), "X", rep("b", 20)),
			b:     jstr(rep("a", 99), "Y", rep("b", 20)),
			wantA: ell + rep("a", 20) + "X" + rep("b", 20) + `"`,
			wantB: ell + rep("a", 20) + "Y" + rep("b", 20) + `"`,
		},
		{
			// Position 100, so the window would start at 80, inside \n
			// (positions 79 and 80).
			name:  "window start inside \\n moves back",
			a:     jstr(rep("a", 78)+`\n`+rep("a", 19), "X", rep("b", 100)),
			b:     jstr(rep("a", 78)+`\n`+rep("a", 19), "Y", rep("b", 100)),
			wantA: ell + `\n` + rep("a", 19) + "X" + rep("b", 56) + ell,
			wantB: ell + `\n` + rep("a", 19) + "Y" + rep("b", 56) + ell,
		},
		{
			// \u00e9 is positions 77 to 82.
			name:  "window start inside \\uXXXX moves back",
			a:     jstr(rep("a", 76)+`\u00e9`+rep("a", 17), "X", rep("b", 100)),
			b:     jstr(rep("a", 76)+`\u00e9`+rep("a", 17), "Y", rep("b", 100)),
			wantA: ell + `\u00e9` + rep("a", 17) + "X" + rep("b", 54) + ell,
			wantB: ell + `\u00e9` + rep("a", 17) + "Y" + rep("b", 54) + ell,
		},
		{
			// The pair is positions 70 to 81, and the start, 80, is in its
			// second half: the whole pair is one sequence.
			name:  "window start inside a surrogate pair moves to the pair",
			a:     jstr(rep("a", 69)+`\ud83d\ude00`+rep("a", 18), "X", rep("b", 100)),
			b:     jstr(rep("a", 69)+`\ud83d\ude00`+rep("a", 18), "Y", rep("b", 100)),
			wantA: ell + `\ud83d\ude00` + rep("a", 18) + "X" + rep("b", 47) + ell,
			wantB: ell + `\ud83d\ude00` + rep("a", 18) + "Y" + rep("b", 47) + ell,
		},
		{
			// b has 72 characters, so it is whole; a is a window.
			name:  "only one side longer than 80",
			a:     jstr(rep("a", 69), "X", rep("b", 50)),
			b:     jstr(rep("a", 69), "Y", ""),
			wantA: ell + rep("a", 20) + "X" + rep("b", 50) + `"`,
			wantB: `"` + rep("a", 69) + `Y"`,
		},
		{
			name:  "not strings are cut at the end",
			a:     []byte(`{"k":"` + rep("a", 100) + `X"}`),
			b:     []byte(`{"k":"` + rep("a", 100) + `Y"}`),
			wantA: `{"k":"` + rep("a", 73) + ell,
			wantB: `{"k":"` + rep("a", 73) + ell,
		},
		{
			name:  "string against a number is cut at the end",
			a:     jstr(rep("a", 100), "", ""),
			b:     []byte(`1`),
			wantA: `"` + rep("a", 78) + ell,
			wantB: `1`,
		},
		{
			name:  "a nil side is missing",
			a:     nil,
			b:     jstr(rep("a", 100), "", ""),
			wantA: "(missing)",
			wantB: `"` + rep("a", 78) + ell,
		},
		{
			// Characters are code points, not bytes.
			name:  "multi-byte code points",
			a:     jstr(rep("é", 99), "X", rep("日", 100)),
			b:     jstr(rep("é", 99), "Y", rep("日", 100)),
			wantA: ell + rep("é", 20) + "X" + rep("日", 57) + ell,
			wantB: ell + rep("é", 20) + "Y" + rep("日", 57) + ell,
		},
		{
			name:  "equal prefix, one side ends there",
			a:     jstr(rep("a", 99), "", rep("b", 30)),
			b:     jstr(rep("a", 99), "", ""),
			wantA: ell + rep("a", 20) + rep("b", 30) + `"`,
			wantB: ell + rep("a", 20) + `"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotA, gotB := diffValues(tc.a, tc.b)
			if gotA != tc.wantA || gotB != tc.wantB {
				t.Errorf("diffValues:\n got %s\n     %s\nwant %s\n     %s", gotA, gotB, tc.wantA, tc.wantB)
			}
			for _, s := range []string{gotA, gotB} {
				if n := len([]rune(s)); n > reportValueRunes {
					t.Errorf("%q has %d characters, want at most %d", s, n, reportValueRunes)
				}
			}
		})
	}
}

// windowEntries are diff entries that the window rule treats differently.
func windowEntries() []divergence.Entry {
	return []divergence.Entry{
		{Path: "$.result.text", Expected: jstr(rep("a", 99), "X", rep("b", 100)), Received: jstr(rep("a", 99), "Y", rep("b", 100))},
		{Path: "$.result.escaped", Expected: jstr(rep("a", 78)+`\n`+rep("a", 19), "X", rep("b", 100)), Received: jstr(rep("a", 78)+`\n`+rep("a", 19), "Y", rep("b", 100))},
		{Path: "$.result.early", Expected: jstr(rep("a", 58), "X", rep("b", 100)), Received: jstr(rep("a", 58), "Y", rep("b", 100))},
		{Path: "$.result.short", Expected: jstr(rep("a", 69), "X", rep("b", 50)), Received: jstr(rep("a", 69), "Y", "")},
	}
}

// AC-55: the golden file of the divergence report with window values.
func TestDivergenceReportWindow(t *testing.T) {
	var b bytes.Buffer
	divergenceReport{source: "s", replay: "s.exact.1", misses: 1, first: replay.MissReport{
		Upstream: "mcp:orders", Request: "tools/call search_orders", Diff: windowEntries(),
	}}.write(&b)
	checkGolden(t, "report/window.txt", b.String())
}

// AC-55: the golden file of the diff text output with window values.
func TestDiffPointWindow(t *testing.T) {
	a := toolUse(2, 1, "search_orders", `{"a":1}`)
	b := toolUse(2, 1, "search_orders", `{"a":2}`)
	var out strings.Builder
	writePoint(&out, diff.Point{
		Step: 1, Kind: "tool_use", A: &a, B: &b, Field: diff.FieldArguments,
		Diff: divergence.Diff{Entries: windowEntries()},
	})
	checkGolden(t, "diff/window.txt", out.String())
}
