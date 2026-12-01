package cli

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pmlucero/retrace/internal/cassette"
)

var insightsSchemaPath = filepath.Join("..", "..", "docs", "schema", "insights.v1.json")

// failedResult builds a tool_result with status error answering parent.
func failedResult(seq, parent int64, tool, msg string) cassette.Event {
	e := toolResult(seq, parent, tool, `null`)
	e.Result, e.Status, e.Error = nil, "error", &msg
	return e
}

// insightsResponses builds six uncached responses of 5000 input tokens. The
// last one is truncated and holds most of the cost.
func insightsResponses() []cassette.Event {
	zero := int64(0)
	var events []cassette.Event
	for seq := int64(1); seq <= 6; seq++ {
		c := 0.01
		if seq == 6 {
			c = 0.2
		}
		e := response(seq, "claude-sonnet-4-5", 5000, 100, cost(c))
		e.TokensCacheRead, e.TokensCacheWrite = &zero, &zero
		if seq == 6 {
			e.Result = []byte(`{"stop_reason":"max_tokens"}`)
			e.TokensOut = ptrInt(4096)
		}
		events = append(events, e)
	}
	return events
}

func ptrInt(n int64) *int64 { return &n }

// seedInsightsSession writes a session with a finding of every rule.
func seedInsightsSession(t *testing.T, dir, id string, dropped int) {
	t.Helper()
	events := insightsResponses()
	events = append(events,
		toolCall(10, "search", `{"q":1,"r":2}`), toolResult(11, 10, "search", `{"ok":true}`),
		toolCall(12, "search", `{"r":2,"q":1}`), toolResult(13, 12, "search", `{"ok":true}`),
		toolCall(14, "get", `{}`),
		failedResult(15, 14, "get", "404: not found "+strings.Repeat("x", 70)),
		toolCall(16, "get", `{}`),
	)
	seedSession(t, dir,
		cassette.Session{ID: id, Mode: "record", Status: "recording", CreatedAt: lsT0, RetraceVersion: "v0.1.0-dev"},
		&cassette.SessionEnd{Status: "completed", EndedAt: lsT0.Add(time.Minute), DroppedEvents: dropped},
		events...)
}

func seedQuietSession(t *testing.T, dir, id string, dropped int) {
	t.Helper()
	seedSession(t, dir,
		cassette.Session{ID: id, Mode: "record", Status: "recording", CreatedAt: lsT0, RetraceVersion: "v0.1.0-dev"},
		&cassette.SessionEnd{Status: "completed", EndedAt: lsT0.Add(time.Minute), DroppedEvents: dropped},
		response(1, "claude-sonnet-4-5", 100, 5, cost(0.01)))
}

func fileHash(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a cassette of this test
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// AC-58: show --insights prints the findings as text, and exits 0 with or
// without findings, with the cassette unchanged.
func TestShowInsightsText(t *testing.T) {
	dir := t.TempDir()
	seedInsightsSession(t, dir, "s1", 0)
	seedQuietSession(t, dir, "quiet", 0)
	seedInsightsSession(t, dir, "gappy", 3)
	for _, tc := range []struct{ id, golden string }{
		{"s1", "show/insights.txt"},
		{"quiet", "show/insights-none.txt"},
		{"gappy", "show/insights-dropped.txt"},
	} {
		before := fileHash(t, cassette.Path(dir, tc.id))
		r := runShowCmd(dir, tc.id, "--insights")
		if r.code != ExitOK {
			t.Fatalf("%s: exit code %d, stderr:\n%s", tc.id, r.code, r.stderr)
		}
		checkGolden(t, tc.golden, r.stdout.String())
		if fileHash(t, cassette.Path(dir, tc.id)) != before {
			t.Errorf("%s: the cassette changed", tc.id)
		}
	}
}

// AC-59: show --insights --json emits one document that validates against
// the committed schema, with findings [] when there are none.
func TestShowInsightsJSON(t *testing.T) {
	schema := loadSchema(t, insightsSchemaPath)
	dir := t.TempDir()
	seedInsightsSession(t, dir, "s1", 0)
	seedQuietSession(t, dir, "quiet", 0)
	seedInsightsSession(t, dir, "gappy", 3)
	for _, tc := range []struct{ id, golden string }{
		{"s1", "show/insights.json"},
		{"quiet", "show/insights-none.json"},
		{"gappy", "show/insights-dropped.json"},
	} {
		for _, args := range [][]string{{tc.id, "--insights", "--json"}, {"--json", "--insights", tc.id}} {
			r := runShowCmd(dir, args...)
			if r.code != ExitOK {
				t.Fatalf("%s: exit code %d, stderr:\n%s", tc.id, r.code, r.stderr)
			}
			out := r.stdout.String()
			if err := schema.validate(decodeJSON(t, out)); err != nil {
				t.Fatalf("%s: output does not validate against %s: %v\n%s", tc.id, insightsSchemaPath, err, out)
			}
			checkGolden(t, tc.golden, out)
		}
	}
}

// AC-58, AC-59: --insights with --raw is a usage error.
func TestShowInsightsRawIsUsageError(t *testing.T) {
	dir := t.TempDir()
	seedQuietSession(t, dir, "quiet", 0)
	r := runShowCmd(dir, "quiet", "--insights", "--raw", "1")
	if r.code != ExitUsage || !strings.Contains(r.stderr.String(), "--raw and --insights") {
		t.Errorf("exit code %d, stderr %q; want %d", r.code, r.stderr, ExitUsage)
	}
}

// AC-58, AC-59: errors are those of show.
func TestShowInsightsMissingSession(t *testing.T) {
	r := runShowCmd(t.TempDir(), "nope", "--insights")
	if r.code != ExitError || !strings.Contains(r.stderr.String(), "no such session") {
		t.Errorf("exit code %d, stderr %q", r.code, r.stderr)
	}
}

// AC-58, AC-59, spec §10: text from the cassette is escaped in text and
// stored as is in JSON.
func TestShowInsightsUntrusted(t *testing.T) {
	const (
		tool   = "t\x1b[1m\u009b\u202eool"
		server = "srv\x1b[2J\u009b\u202e"
		model  = "m\x1b\u009b\u202e"
		msg    = "bad\x1b[31m\u009b\u202e"
	)
	call := func(seq int64) cassette.Event {
		e := toolCall(seq, tool, `{}`)
		e.Target = "mcp:" + server
		return e
	}
	result := func(seq, parent int64, status string) cassette.Event {
		e := toolResult(seq, parent, tool, `{}`)
		e.Status = status
		if status == "error" {
			m := msg
			e.Result, e.Error = nil, &m
		}
		return e
	}
	trunc := response(7, model, 10, 5, nil)
	trunc.Result = []byte(`{"stop_reason":"max_tokens"}`)
	dir := t.TempDir()
	seedSession(t, dir,
		cassette.Session{ID: "u", Mode: "record", Status: "recording", CreatedAt: lsT0},
		nil,
		call(1), result(2, 1, "error"), call(3), result(4, 3, "ok"), call(5), result(6, 5, "ok"), trunc)

	r := runShowCmd(dir, "u", "--insights")
	if r.code != ExitOK {
		t.Fatalf("exit code %d, stderr:\n%s", r.code, r.stderr)
	}
	out := r.stdout.String()
	if strings.ContainsFunc(out, func(r rune) bool { return r != '\n' && unsafeRune(r) }) {
		t.Errorf("text holds raw control or bidi characters:\n%q", out)
	}
	checkGolden(t, "show/insights-untrusted.txt", out)

	r = runShowCmd(dir, "u", "--insights", "--json")
	if r.code != ExitOK {
		t.Fatalf("exit code %d, stderr:\n%s", r.code, r.stderr)
	}
	for _, want := range []string{tool, server, model, msg} {
		// encoding/json writes C1 and bidi runes raw and ESC as \u001b.
		if !strings.Contains(strings.ReplaceAll(r.stdout.String(), `\u001b`, "\x1b"), want) {
			t.Errorf("JSON lacks %q:\n%s", want, r.stdout)
		}
	}
}

// AC-59: invalid UTF-8 in a string becomes U+FFFD in the JSON document.
func TestShowInsightsInvalidUTF8(t *testing.T) {
	trunc := response(1, "m\xff\xfe", 10, 5, nil)
	trunc.Result = []byte(`{"stop_reason":"max_tokens"}`)
	dir := t.TempDir()
	seedSession(t, dir, cassette.Session{ID: "u", Mode: "record", Status: "recording", CreatedAt: lsT0}, nil, trunc)
	r := runShowCmd(dir, "u", "--insights", "--json")
	if r.code != ExitOK || !strings.Contains(r.stdout.String(), `"model":"m`+"\uFFFD"+`"`) {
		t.Errorf("exit code %d, stdout:\n%s", r.code, r.stdout)
	}
}

func TestSeqList(t *testing.T) {
	for _, tc := range []struct {
		in   []int64
		want string
	}{
		{[]int64{1, 2}, "seq 1, 2"},
		{[]int64{1, 2, 3, 4, 5}, "seq 1, 2, 3, 4, 5"},
		{[]int64{1, 2, 3, 4, 5, 6}, "seq 1, 2, 3, 4, 5, …"},
	} {
		if got := seqList(tc.in); got != tc.want {
			t.Errorf("seqList(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
