package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/pmlucero/retrace/internal/cassette"
	"github.com/pmlucero/retrace/internal/insights"
	"github.com/pmlucero/retrace/internal/summary"
)

// insightsSeqListMax is how many seq values a text line lists before "…"
// (spec §9.6.1).
const insightsSeqListMax = 5

// writeShowInsights implements the output of `retrace show --insights`
// (spec §9.6.1, ADR 0018): text, or one JSON document with asJSON.
func writeShowInsights(w io.Writer, s cassette.Session, events []cassette.Event, asJSON bool) error {
	findings := insights.Analyze(events)
	if asJSON {
		return writeInsightsJSON(w, s, findings)
	}
	return writeInsightsText(w, s, findings)
}

func writeInsightsText(w io.Writer, s cassette.Session, findings []insights.Finding) error {
	var buf bytes.Buffer
	if len(findings) == 0 {
		fmt.Fprintf(&buf, "%s  no findings\n", printable(s.ID))
	} else {
		fmt.Fprintf(&buf, "%s  %s\n", printable(s.ID), plural(int64(len(findings)), "finding"))
	}
	if s.DroppedEvents > 0 {
		// A missing event can hide or create a finding (spec §9.6.1).
		fmt.Fprintf(&buf, "warning: the event log is incomplete: %d events were not written, so findings may be missing or wrong\n", s.DroppedEvents)
	}
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	for _, f := range findings {
		fmt.Fprintf(tw, "seq %d\t%s\t%s\n", f.Seq, printable(f.Rule), insightSentence(f))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	return writeTrimmed(w, buf.String())
}

// insightSentence renders the evidence of a finding. Every string from the
// cassette goes through printable.
func insightSentence(f insights.Finding) string {
	switch ev := f.Evidence.(type) {
	case insights.NoPromptCacheEvidence:
		return fmt.Sprintf("%d of %d responses sent 4096+ input tokens with no prompt cache: %d tokens (%s)",
			len(ev.Seqs), ev.Responses, ev.TokensIn, seqList(ev.Seqs))
	case insights.DuplicateToolCallEvidence:
		return fmt.Sprintf("%s %s called %d times with identical arguments (%s)",
			printable(ev.Server), printable(ev.Tool), ev.Count, seqList(ev.Seqs))
	case insights.ToolErrorRetryEvidence:
		out := fmt.Sprintf("%s %s called again with identical arguments after it failed at seq %d",
			printable(ev.Server), printable(ev.Tool), ev.FailedSeq)
		if ev.Error != nil {
			out += ": " + cutPrintable(*ev.Error)
		}
		return out
	case insights.TruncatedResponseEvidence:
		out := "stop_reason max_tokens"
		if ev.TokensOut != nil {
			out += fmt.Sprintf(" after %d output tokens", *ev.TokensOut)
		}
		if ev.Model != nil {
			out += " (" + printable(*ev.Model) + ")"
		}
		return out
	case insights.CostHotspotEvidence:
		return fmt.Sprintf("%.1f%% of the session's estimated cost (%s of %s est., %d responses)",
			ev.Share*100, insightCost(ev.CostUSD), insightCost(ev.SessionCostUSD), ev.Responses)
	}
	return ""
}

// insightCost formats a known cost as the summary does.
func insightCost(usd float64) string {
	return summary.FormatCost(summary.Totals{CostUSD: usd, Priced: 1})
}

// seqList lists at most insightsSeqListMax seq values, then "…".
func seqList(seqs []int64) string {
	var parts []string
	for i, q := range seqs {
		if i == insightsSeqListMax {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, strconv.FormatInt(q, 10))
	}
	return "seq " + strings.Join(parts, ", ")
}

// insightsDocument is the document of `show --insights --json`
// (docs/schema/insights.v1.json).
type insightsDocument struct {
	FormatVersion int                `json:"format_version"`
	Session       string             `json:"session"`
	DroppedEvents int                `json:"dropped_events"`
	Findings      []insights.Finding `json:"findings"`
}

func writeInsightsJSON(w io.Writer, s cassette.Session, findings []insights.Finding) error {
	doc := insightsDocument{
		FormatVersion: 1, Session: validUTF8(s.ID), DroppedEvents: s.DroppedEvents,
		Findings: make([]insights.Finding, len(findings)),
	}
	for i, f := range findings {
		f.Evidence = validEvidence(f.Evidence)
		doc.Findings[i] = f
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(doc)
}

// validEvidence replaces invalid UTF-8 in the strings of evidence (spec
// §9.6), without changing the finding it was computed from.
func validEvidence(evidence any) any {
	switch ev := evidence.(type) {
	case insights.TruncatedResponseEvidence:
		ev.Model = validUTF8Ptr(ev.Model)
		return ev
	case insights.DuplicateToolCallEvidence:
		ev.Server, ev.Tool = validUTF8(ev.Server), validUTF8(ev.Tool)
		return ev
	case insights.ToolErrorRetryEvidence:
		ev.Server, ev.Tool, ev.Error = validUTF8(ev.Server), validUTF8(ev.Tool), validUTF8Ptr(ev.Error)
		return ev
	}
	return evidence
}
