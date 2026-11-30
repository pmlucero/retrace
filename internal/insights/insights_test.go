package insights

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/pmlucero/retrace/internal/cassette"
)

func ptr[T any](v T) *T { return &v }

func resp(seq int64, status string, cost *float64, in, cacheRead, cacheWrite *int64, result string) cassette.Event {
	e := cassette.Event{
		Seq: seq, Kind: "model_response", Status: status, CostUSD: cost,
		TokensIn: in, TokensCacheRead: cacheRead, TokensCacheWrite: cacheWrite,
		Model: ptr("m"), TokensOut: ptr(int64(7)),
	}
	if result != "" {
		e.Result = json.RawMessage(result)
	}
	return e
}

func costResp(seq int64, status string, cost *float64) cassette.Event {
	return resp(seq, status, cost, nil, nil, nil, "")
}

func cacheResp(seq int64, in int64, read, write *int64) cassette.Event {
	return resp(seq, "ok", nil, ptr(in), read, write, "")
}

func call(seq int64, target, tool, args string) cassette.Event {
	e := cassette.Event{Seq: seq, Kind: "tool_call", Target: target, Tool: &tool}
	if args != "" {
		e.Arguments = json.RawMessage(args)
	}
	return e
}

func result(seq, parent int64, status string, errMsg *string) cassette.Event {
	return cassette.Event{Seq: seq, Kind: "tool_result", ParentSeq: &parent, Status: status, Error: errMsg}
}

func f(v float64) *float64 { return &v }

func rules(fs []Finding) []string {
	out := []string{}
	for _, x := range fs {
		out = append(out, x.Rule)
	}
	return out
}

func TestAnalyzeRules(t *testing.T) {
	zero := ptr(int64(0))
	one := ptr(int64(1))
	tests := []struct {
		name   string
		events []cassette.Event
		want   []Finding
	}{
		// AC-57
		{"truncated-response fires on max_tokens", []cassette.Event{
			resp(3, "ok", nil, nil, nil, nil, `{"stop_reason":"max_tokens"}`),
		}, []Finding{{RuleTruncatedResponse, 3, TruncatedResponseEvidence{Model: ptr("m"), TokensOut: ptr(int64(7))}}}},
		// AC-57
		{"truncated-response silent on end_turn", []cassette.Event{
			resp(3, "ok", nil, nil, nil, nil, `{"stop_reason":"end_turn"}`),
		}, []Finding{}},
		{"truncated-response silent on non-object or missing result", []cassette.Event{
			resp(1, "ok", nil, nil, nil, nil, `"max_tokens"`),
			resp(2, "ok", nil, nil, nil, nil, `{}`),
			resp(3, "ok", nil, nil, nil, nil, ""),
			resp(4, "ok", nil, nil, nil, nil, `{"stop_reason":null}`),
		}, []Finding{}},
		// AC-57
		{"cost-hotspot fires on one of 3 over half", []cassette.Event{
			costResp(1, "ok", f(1)), costResp(2, "ok", f(1)), costResp(3, "ok", f(3)),
		}, []Finding{{RuleCostHotspot, 3, CostHotspotEvidence{CostUSD: 3, SessionCostUSD: 5, Share: 0.6, Responses: 3}}}},
		// AC-57
		{"cost-hotspot fires with a failed response of known cost", []cassette.Event{
			costResp(1, "ok", f(1)), costResp(2, "error", f(1)), costResp(3, "ok", f(3)),
		}, []Finding{{RuleCostHotspot, 3, CostHotspotEvidence{CostUSD: 3, SessionCostUSD: 5, Share: 0.6, Responses: 3}}}},
		// AC-57
		{"cost-hotspot silent at exactly half", []cassette.Event{
			costResp(1, "ok", f(1)), costResp(2, "ok", f(1)), costResp(3, "ok", f(2)),
		}, []Finding{}},
		// AC-57
		{"cost-hotspot silent with 2 responses", []cassette.Event{
			costResp(1, "ok", f(1)), costResp(2, "ok", f(9)),
		}, []Finding{}},
		// AC-57
		{"cost-hotspot silent when an ok response has null cost", []cassette.Event{
			costResp(1, "ok", f(1)), costResp(2, "ok", f(1)), costResp(3, "ok", f(9)), costResp(4, "ok", nil),
		}, []Finding{}},
		{"cost-hotspot ignores a failed response with null cost", []cassette.Event{
			costResp(1, "ok", f(1)), costResp(2, "ok", f(1)), costResp(3, "ok", f(9)), costResp(4, "error", nil),
		}, []Finding{{RuleCostHotspot, 3, CostHotspotEvidence{CostUSD: 9, SessionCostUSD: 11, Share: 9.0 / 11.0, Responses: 3}}}},
		{"cost-hotspot silent on negative or NaN cost of an ok response", []cassette.Event{
			costResp(1, "ok", f(1)), costResp(2, "ok", f(1)), costResp(3, "ok", f(9)), costResp(4, "ok", f(-1)),
			costResp(5, "ok", f(math.NaN())),
		}, []Finding{}},
		{"cost-hotspot silent when sum is zero", []cassette.Event{
			costResp(1, "ok", f(0)), costResp(2, "ok", f(0)), costResp(3, "ok", f(0)),
		}, []Finding{}},
		// AC-57
		{"duplicate-tool-call once at second call, key order ignored", []cassette.Event{
			call(1, "mcp:gh", "search", `{"a":1,"b":2}`), result(2, 1, "ok", nil),
			call(3, "mcp:gh", "search", `{"b":2,"a":1}`), result(4, 3, "ok", nil),
		}, []Finding{{RuleDuplicateToolCall, 3, DuplicateToolCallEvidence{Server: "gh", Tool: "search", Seqs: []int64{1, 3}, Count: 2}}}},
		{"duplicate-tool-call absent arguments equal {}", []cassette.Event{
			call(1, "mcp:gh", "list", ""), result(2, 1, "ok", nil),
			call(3, "mcp:gh", "list", "{}"), result(4, 3, "ok", nil),
		}, []Finding{{RuleDuplicateToolCall, 3, DuplicateToolCallEvidence{Server: "gh", Tool: "list", Seqs: []int64{1, 3}, Count: 2}}}},
		{"duplicate-tool-call three calls", []cassette.Event{
			call(1, "mcp:gh", "s", `{}`), result(2, 1, "ok", nil),
			call(3, "mcp:gh", "s", `{}`), result(4, 3, "ok", nil),
			call(5, "mcp:gh", "s", `{}`), result(6, 5, "ok", nil),
		}, []Finding{{RuleDuplicateToolCall, 3, DuplicateToolCallEvidence{Server: "gh", Tool: "s", Seqs: []int64{1, 3, 5}, Count: 3}}}},
		// AC-57
		{"duplicate-tool-call silent on another server", []cassette.Event{
			call(1, "mcp:gh", "s", `{}`), result(2, 1, "ok", nil),
			call(3, "mcp:gl", "s", `{}`), result(4, 3, "ok", nil),
		}, []Finding{}},
		// AC-57
		{"duplicate-tool-call silent when one result is an error", []cassette.Event{
			call(1, "mcp:gh", "s", `{}`), result(2, 1, "ok", nil),
			call(3, "mcp:gh", "s", `{}`), result(4, 3, "error", nil),
		}, []Finding{}},
		{"duplicate-tool-call silent without result, no key, or no mcp prefix", []cassette.Event{
			call(1, "mcp:gh", "s", `{}`), result(2, 1, "ok", nil),
			call(3, "mcp:gh", "s", `{}`),
			call(5, "gh", "t", `{}`), result(6, 5, "ok", nil),
			call(7, "gh", "t", `{}`), result(8, 7, "ok", nil),
			call(9, "mcp:gh", "u", `{bad`), result(10, 9, "ok", nil),
			call(11, "mcp:gh", "u", `{bad`), result(12, 11, "ok", nil),
		}, []Finding{}},
		// AC-57
		{"tool-error-retry fires at the retry", []cassette.Event{
			call(1, "mcp:gh", "get", `{"id":1}`), result(2, 1, "error", ptr("404")),
			call(3, "mcp:gh", "other", `{}`), result(4, 3, "ok", nil),
			call(5, "mcp:gh", "get", `{"id":1}`),
			call(7, "mcp:gh", "get", `{"id":1}`),
		}, []Finding{{RuleToolErrorRetry, 5, ToolErrorRetryEvidence{Server: "gh", Tool: "get", FailedSeq: 1, Error: ptr("404")}}}},
		{"tool-error-retry null error", []cassette.Event{
			call(1, "mcp:gh", "get", ``), result(2, 1, "error", nil),
			call(3, "mcp:gh", "get", `{}`),
		}, []Finding{{RuleToolErrorRetry, 3, ToolErrorRetryEvidence{Server: "gh", Tool: "get", FailedSeq: 1}}}},
		// AC-57
		{"tool-error-retry silent when later arguments differ", []cassette.Event{
			call(1, "mcp:gh", "get", `{"id":1}`), result(2, 1, "error", nil),
			call(3, "mcp:gh", "get", `{"id":2}`),
		}, []Finding{}},
		{"tool-error-retry silent when the failure is the last call", []cassette.Event{
			call(1, "mcp:gh", "get", `{}`), call(3, "mcp:gh", "get", `{}`), result(4, 3, "error", nil),
		}, []Finding{}},
		// AC-57
		{"no-prompt-cache fires with two uncached 4096 responses", []cassette.Event{
			cacheResp(2, 4096, zero, zero), cacheResp(4, 5000, zero, zero), cacheResp(6, 10, zero, zero),
		}, []Finding{{RuleNoPromptCache, 2, NoPromptCacheEvidence{Seqs: []int64{2, 4}, TokensIn: 9096, Responses: 3}}}},
		// AC-57
		{"no-prompt-cache silent at 4095", []cassette.Event{
			cacheResp(2, 4096, zero, zero), cacheResp(4, 4095, zero, zero),
		}, []Finding{}},
		// AC-57
		{"no-prompt-cache silent with one response", []cassette.Event{
			cacheResp(2, 9000, zero, zero),
		}, []Finding{}},
		// AC-57
		{"no-prompt-cache silent with a non-zero cache count", []cassette.Event{
			cacheResp(2, 4096, zero, zero), cacheResp(4, 4096, one, zero), cacheResp(6, 4096, zero, one),
		}, []Finding{}},
		// AC-57
		{"no-prompt-cache silent with a null cache count", []cassette.Event{
			cacheResp(2, 4096, zero, zero), cacheResp(4, 4096, nil, zero), cacheResp(6, 4096, zero, nil),
		}, []Finding{}},
		{"no-prompt-cache ignores failed responses", []cassette.Event{
			cacheResp(2, 4096, zero, zero),
			func() cassette.Event { e := cacheResp(4, 4096, zero, zero); e.Status = "error"; return e }(),
		}, []Finding{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Analyze(tt.events)
			if got == nil {
				t.Fatal("Analyze returned nil")
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestAnalyzeEmpty(t *testing.T) {
	for _, in := range [][]cassette.Event{nil, {}} {
		got := Analyze(in)
		if got == nil || len(got) != 0 {
			t.Errorf("Analyze(%v) = %#v, want empty non-nil", in, got)
		}
	}
}

// AC-57: findings are ordered by seq and then by rule id.
func TestAnalyzeOrdering(t *testing.T) {
	zero := ptr(int64(0))
	// The response at seq 4 is both truncated and an uncached large one, and
	// the retry at seq 9 is also the second duplicate of seq 7.
	r4 := cacheResp(4, 4096, zero, zero)
	r4.Result = json.RawMessage(`{"stop_reason":"max_tokens"}`)
	events := []cassette.Event{
		call(10, "mcp:gh", "d", `{}`), result(11, 10, "ok", nil),
		r4,
		cacheResp(2, 4096, zero, zero),
		call(7, "mcp:gh", "d", `{}`), result(8, 7, "ok", nil),
		call(9, "mcp:gh", "e", `{}`), result(12, 9, "error", nil),
		call(13, "mcp:gh", "e", `{}`),
	}
	got := Analyze(events)
	type pair struct {
		seq  int64
		rule string
	}
	var gotPairs []pair
	for _, x := range got {
		gotPairs = append(gotPairs, pair{x.Seq, x.Rule})
	}
	want := []pair{
		{2, RuleNoPromptCache},
		{4, RuleTruncatedResponse},
		{10, RuleDuplicateToolCall},
		{13, RuleToolErrorRetry},
	}
	// no-prompt-cache sits at seq 2 and truncated-response at seq 4 here;
	// add a same-seq pair below.
	if !slices.Equal(gotPairs, want) {
		t.Fatalf("got %v, want %v", gotPairs, want)
	}

	// Two findings on one seq are ordered by rule id.
	r2 := cacheResp(2, 4096, zero, zero)
	r2.Result = json.RawMessage(`{"stop_reason":"max_tokens"}`)
	got = Analyze([]cassette.Event{cacheResp(5, 4096, zero, zero), r2})
	if !slices.Equal(rules(got), []string{RuleNoPromptCache, RuleTruncatedResponse}) || got[0].Seq != 2 || got[1].Seq != 2 {
		t.Errorf("same-seq findings = %+v", got)
	}
}

// requiredKeys are the members the schema (docs/schema/insights.v1.json)
// requires, by rule.
var requiredKeys = map[string][]string{
	RuleTruncatedResponse: {"model", "tokens_out"},
	RuleCostHotspot:       {"cost_usd", "session_cost_usd", "share", "responses"},
	RuleDuplicateToolCall: {"server", "tool", "seqs", "count"},
	RuleToolErrorRetry:    {"server", "tool", "failed_seq", "error"},
	RuleNoPromptCache:     {"seqs", "tokens_in", "responses"},
}

func TestFindingJSONMatchesSchema(t *testing.T) {
	zero := ptr(int64(0))
	trunc := resp(1, "ok", nil, nil, nil, nil, `{"stop_reason":"max_tokens"}`)
	trunc.Model, trunc.TokensOut, trunc.CostUSD = nil, nil, f(1) // nullable members stay present
	events := []cassette.Event{
		trunc,
		costResp(2, "ok", f(1)), costResp(3, "ok", f(1)), costResp(4, "ok", f(5)),
		call(5, "mcp:gh", "s", `{}`), result(6, 5, "ok", nil),
		call(7, "mcp:gh", "s", `{}`), result(8, 7, "ok", nil),
		call(9, "mcp:gh", "e", `{}`), result(10, 9, "error", nil),
		call(11, "mcp:gh", "e", `{}`),
		cacheResp(12, 4096, zero, zero), cacheResp(13, 4096, zero, zero),
	}
	for i := range events { // ok responses need a known cost for cost-hotspot
		if events[i].Kind == "model_response" && events[i].CostUSD == nil {
			events[i].CostUSD = f(0)
		}
	}
	findings := Analyze(events)
	seen := map[string]bool{}
	for _, fd := range findings {
		seen[fd.Rule] = true
		b, err := json.Marshal(fd)
		if err != nil {
			t.Fatal(err)
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(b, &top); err != nil {
			t.Fatal(err)
		}
		if len(top) != 3 {
			t.Errorf("%s: members %v, want rule, seq, evidence", fd.Rule, top)
		}
		var ev map[string]json.RawMessage
		if err := json.Unmarshal(top["evidence"], &ev); err != nil {
			t.Fatalf("%s: evidence: %v", fd.Rule, err)
		}
		want := requiredKeys[fd.Rule]
		if len(ev) != len(want) {
			t.Errorf("%s: evidence members %v, want %v", fd.Rule, ev, want)
		}
		for _, k := range want {
			if _, ok := ev[k]; !ok {
				t.Errorf("%s: evidence lacks %q", fd.Rule, k)
			}
		}
	}
	for rule := range requiredKeys {
		if !seen[rule] {
			t.Errorf("no finding for rule %s", rule)
		}
	}
}
