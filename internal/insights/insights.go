// Package insights computes the findings of "show --insights" (spec §9.6.1,
// ADR 0018). It is pure: it reads a session's semantic events and nothing
// else, so it does no I/O and takes no context.
package insights

import (
	"crypto/sha256"
	"encoding/json"
	"math"
	"slices"
	"strings"

	"github.com/pmlucero/retrace/internal/cassette"
	"github.com/pmlucero/retrace/internal/jsonvalue"
)

// The ids of the rules (spec §9.6.1).
const (
	RuleTruncatedResponse = "truncated-response"
	RuleCostHotspot       = "cost-hotspot"
	RuleDuplicateToolCall = "duplicate-tool-call"
	RuleToolErrorRetry    = "tool-error-retry"
	RuleNoPromptCache     = "no-prompt-cache"
)

const (
	stopReasonMaxTokens = "max_tokens"
	mcpTargetPrefix     = "mcp:"
	kindModelResponse   = "model_response"
	kindToolCall        = "tool_call"
	kindToolResult      = "tool_result"
	statusOK            = "ok"
	statusError         = "error"
)

// The fixed thresholds of the rules (spec §9.6.1, "Why these thresholds").
const (
	// minHotspotResponses is the fewest responses with a known cost for
	// cost-hotspot (spec §9.6.1).
	minHotspotResponses = 3
	// hotspotShare is the share of the session cost that one response must
	// exceed, strictly, for cost-hotspot (spec §9.6.1).
	hotspotShare = 0.5
	// minCacheableTokens is the largest minimum cacheable prompt length that
	// Anthropic documents, for no-prompt-cache (spec §9.6.1).
	minCacheableTokens = 4096
	// minUncachedResponses is the fewest uncached large responses for
	// no-prompt-cache (spec §9.6.1).
	minUncachedResponses = 2
)

// Finding is one fact about a session. Evidence is one of the *Evidence
// types below, according to Rule.
type Finding struct {
	Rule     string `json:"rule"`
	Seq      int64  `json:"seq"`
	Evidence any    `json:"evidence"`
}

// TruncatedResponseEvidence is the evidence of RuleTruncatedResponse.
type TruncatedResponseEvidence struct {
	Model     *string `json:"model"`
	TokensOut *int64  `json:"tokens_out"`
}

// CostHotspotEvidence is the evidence of RuleCostHotspot. Costs are
// estimated (spec §7.5).
type CostHotspotEvidence struct {
	CostUSD        float64 `json:"cost_usd"`
	SessionCostUSD float64 `json:"session_cost_usd"`
	Share          float64 `json:"share"`
	Responses      int     `json:"responses"`
}

// DuplicateToolCallEvidence is the evidence of RuleDuplicateToolCall.
type DuplicateToolCallEvidence struct {
	Server string  `json:"server"`
	Tool   string  `json:"tool"`
	Seqs   []int64 `json:"seqs"`
	Count  int     `json:"count"`
}

// ToolErrorRetryEvidence is the evidence of RuleToolErrorRetry.
type ToolErrorRetryEvidence struct {
	Server    string  `json:"server"`
	Tool      string  `json:"tool"`
	FailedSeq int64   `json:"failed_seq"`
	Error     *string `json:"error"`
}

// NoPromptCacheEvidence is the evidence of RuleNoPromptCache.
type NoPromptCacheEvidence struct {
	Seqs      []int64 `json:"seqs"`
	TokensIn  int64   `json:"tokens_in"`
	Responses int     `json:"responses"`
}

// Analyze applies every rule to the events of one session and returns the
// findings ordered by seq and then by rule id. It returns an empty, non-nil
// slice when there are none.
func Analyze(events []cassette.Event) []Finding {
	sorted := slices.Clone(events)
	slices.SortStableFunc(sorted, func(a, b cassette.Event) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		}
		return 0
	})

	findings := []Finding{}
	findings = append(findings, truncatedResponses(sorted)...)
	findings = append(findings, costHotspot(sorted)...)
	calls := toolCalls(sorted)
	findings = append(findings, duplicateToolCalls(calls)...)
	findings = append(findings, toolErrorRetries(calls)...)
	findings = append(findings, noPromptCache(sorted)...)

	slices.SortStableFunc(findings, func(a, b Finding) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		}
		return strings.Compare(a.Rule, b.Rule)
	})
	return findings
}

func truncatedResponses(events []cassette.Event) []Finding {
	var out []Finding
	for _, e := range events {
		if e.Kind != kindModelResponse {
			continue
		}
		var r struct {
			StopReason string `json:"stop_reason"`
		}
		// A Result that is not an object, or has no string stop_reason,
		// yields no finding.
		if json.Unmarshal(e.Result, &r) != nil || r.StopReason != stopReasonMaxTokens {
			continue
		}
		out = append(out, Finding{
			Rule: RuleTruncatedResponse,
			Seq:  e.Seq,
			Evidence: TruncatedResponseEvidence{
				Model:     e.Model,
				TokensOut: e.TokensOut,
			},
		})
	}
	return out
}

// knownCost reports whether the cost is known: not null, finite and not
// negative (spec §9.6.1).
func knownCost(c *float64) bool {
	return c != nil && !math.IsNaN(*c) && !math.IsInf(*c, 0) && *c >= 0
}

func costHotspot(events []cassette.Event) []Finding {
	var sum float64
	known := 0
	for _, e := range events {
		if e.Kind != kindModelResponse {
			continue
		}
		if knownCost(e.CostUSD) {
			sum += *e.CostUSD
			known++
		} else if e.Status == statusOK {
			// A successful response with an unknown cost makes the sum
			// unknown, so no share is computed.
			return nil
		}
	}
	if known < minHotspotResponses || !(sum > 0) || math.IsInf(sum, 0) {
		return nil
	}
	for _, e := range events {
		if e.Kind != kindModelResponse || !knownCost(e.CostUSD) {
			continue
		}
		// At most one response can exceed half of the sum.
		if *e.CostUSD > sum*hotspotShare {
			return []Finding{{
				Rule: RuleCostHotspot,
				Seq:  e.Seq,
				Evidence: CostHotspotEvidence{
					CostUSD:        *e.CostUSD,
					SessionCostUSD: sum,
					Share:          *e.CostUSD / sum,
					Responses:      known,
				},
			}}
		}
	}
	return nil
}

// callKey identifies a tool call by server, tool and canonical arguments.
type callKey struct {
	server string
	tool   string
	args   [sha256.Size]byte
}

type toolCall struct {
	seq    int64
	key    callKey
	result *cassette.Event // first tool_result whose parent_seq is seq, or nil
}

// toolCalls returns the calls that have a key, in seq order, each with its
// result.
func toolCalls(events []cassette.Event) []toolCall {
	results := map[int64]*cassette.Event{}
	for i, e := range events {
		if e.Kind == kindToolResult && e.ParentSeq != nil {
			if _, seen := results[*e.ParentSeq]; !seen {
				results[*e.ParentSeq] = &events[i]
			}
		}
	}
	var calls []toolCall
	for _, e := range events {
		if e.Kind != kindToolCall || e.Tool == nil {
			continue
		}
		// A target without the mcp: prefix has no server to name, so the
		// call has no key and takes part in no rule.
		server, ok := strings.CutPrefix(e.Target, mcpTargetPrefix)
		if !ok {
			continue
		}
		args, ok := canonicalArgs(e.Arguments)
		if !ok {
			continue
		}
		calls = append(calls, toolCall{
			seq:    e.Seq,
			key:    callKey{server: server, tool: *e.Tool, args: args},
			result: results[e.Seq],
		})
	}
	return calls
}

// canonicalArgs hashes the canonical form of tool arguments, as the linking
// of a tool_call to a tool_use does (spec §7.4): absent arguments are {}. It
// reports false for arguments that cannot be decoded.
func canonicalArgs(raw json.RawMessage) ([sha256.Size]byte, bool) {
	if raw == nil {
		raw = json.RawMessage(`{}`)
	}
	v, err := jsonvalue.Decode(raw)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(jsonvalue.EncodeCanonical(v)), true
}

func duplicateToolCalls(calls []toolCall) []Finding {
	groups := map[callKey][]int64{}
	var order []callKey
	for _, c := range calls {
		if c.result == nil || c.result.Status != statusOK {
			continue
		}
		if _, ok := groups[c.key]; !ok {
			order = append(order, c.key)
		}
		groups[c.key] = append(groups[c.key], c.seq)
	}
	var out []Finding
	for _, k := range order {
		seqs := groups[k]
		if len(seqs) < 2 {
			continue
		}
		out = append(out, Finding{
			Rule: RuleDuplicateToolCall,
			Seq:  seqs[1],
			Evidence: DuplicateToolCallEvidence{
				Server: k.server,
				Tool:   k.tool,
				Seqs:   seqs,
				Count:  len(seqs),
			},
		})
	}
	return out
}

func toolErrorRetries(calls []toolCall) []Finding {
	var out []Finding
	for i, c := range calls {
		if c.result == nil || c.result.Status != statusError {
			continue
		}
		for _, later := range calls[i+1:] {
			if later.key != c.key {
				continue
			}
			out = append(out, Finding{
				Rule: RuleToolErrorRetry,
				Seq:  later.seq,
				Evidence: ToolErrorRetryEvidence{
					Server:    c.key.server,
					Tool:      c.key.tool,
					FailedSeq: c.seq,
					Error:     c.result.Error,
				},
			})
			break
		}
	}
	return out
}

func noPromptCache(events []cassette.Event) []Finding {
	var seqs []int64
	var tokens int64
	ok := 0
	for _, e := range events {
		if e.Kind != kindModelResponse || e.Status != statusOK {
			continue
		}
		ok++
		if e.TokensIn != nil && *e.TokensIn >= minCacheableTokens &&
			e.TokensCacheRead != nil && *e.TokensCacheRead == 0 &&
			e.TokensCacheWrite != nil && *e.TokensCacheWrite == 0 {
			seqs = append(seqs, e.Seq)
			tokens += *e.TokensIn
		}
	}
	if len(seqs) < minUncachedResponses {
		return nil
	}
	return []Finding{{
		Rule: RuleNoPromptCache,
		Seq:  seqs[0],
		Evidence: NoPromptCacheEvidence{
			Seqs:      seqs,
			TokensIn:  tokens,
			Responses: ok,
		},
	}}
}
