package replay

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/pmlucero/retrace/internal/cassette"
	"github.com/pmlucero/retrace/internal/derive"
	"github.com/pmlucero/retrace/internal/divergence"
)

// Divergence signals the first cassette miss of a replay, on any channel or
// upstream: the replay then ends as diverged (spec §6.2). It also keeps what
// the divergence report needs (spec §6.4). The handlers of one replay share
// it. It is safe for concurrent use.
type Divergence struct {
	once sync.Once
	ch   chan struct{}

	mu     sync.Mutex
	first  *MissReport
	misses int
}

// NewDivergence returns a Divergence that has not been signaled.
func NewDivergence() *Divergence { return &Divergence{ch: make(chan struct{})} }

// Done is closed at the first cassette miss.
func (d *Divergence) Done() <-chan struct{} { return d.ch }

// Report returns the first miss of the replay and how many misses it had,
// or false when it had none.
func (d *Divergence) Report() (first MissReport, misses int, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.first == nil {
		return MissReport{}, 0, false
	}
	return *d.first, d.misses, true
}

func (d *Divergence) record(m MissReport) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.first == nil {
		d.first = &m
	}
	d.misses++
}

func (d *Divergence) signal() { d.once.Do(func() { close(d.ch) }) }

// MissReport is what the divergence report shows of a miss (spec §6.4),
// taken from the data of its divergence event, so it holds no unredacted
// value.
type MissReport struct {
	// Upstream is the miss's upstream: anthropic, or mcp:<server>.
	Upstream string
	// Request names the request: the HTTP method and path for the LLM; the
	// JSON-RPC method, with the tool name for tools/call, or batch, for
	// MCP. It is empty when the request could not be read.
	Request       string
	Diff          []divergence.Entry
	DiffTruncated bool
	// MorePaths reports that more paths differ than Diff holds.
	MorePaths bool
	// NoDiff says why Diff is empty, when it is.
	NoDiff string
}

// Why a miss has no diff (spec §6.4).
const (
	NoDiffIncomplete   = "the matching recording is incomplete; record the session again"
	NoDiffUnredactable = "the request could not be redacted"
	NoDiffNoReference  = "no recorded request was left to compare against"
	NoDiffEqual        = "the request is the same as the recorded one"
)

// missResult is the result of a divergence event (spec §7.4).
type missResult struct {
	Channel               string             `json:"channel"`
	Upstream              string             `json:"upstream"`
	ReceivedFingerprint   *string            `json:"received_fingerprint"`
	Diff                  []divergence.Entry `json:"diff"`
	DiffTruncated         bool               `json:"diff_truncated,omitempty"`
	IncompleteInteraction *int64             `json:"incomplete_interaction,omitempty"`

	// diff is set when the miss has a structural diff (spec §5 step 4):
	// the request matched no recorded one. stored is then its redacted
	// body.
	diff   bool
	stored []byte
	// request names the request in the divergence report (spec §6.4).
	request string
}

// miss handles a cassette miss (spec §6.2): it appends a divergence event,
// with the structural diff of the request when res has one, and asks the
// strategy how to answer. It returns the event's error, which says why the
// request missed, for the handler to answer the agent with.
//
// No strategy of this version responds to a miss: the reserved ones are
// rejected before a replay starts (spec §6.3). Until one does, a Respond
// resolution is logged and aborted like an error, so the agent never gets a
// response that is not stored with its provenance.
func (rc *recorder) miss(ctx context.Context, start time.Time, res missResult, reason string) string {
	msg := "retrace: cassette miss: " + reason
	res.Channel, res.Upstream = rc.channel, rc.upstream
	res.Diff = []divergence.Entry{}
	// The event is recorded even when the agent is already gone. The
	// strategy keeps the request's context: what it does is for the agent.
	recordCtx := context.WithoutCancel(ctx)
	report := MissReport{Upstream: rc.upstream, Request: res.request}
	switch {
	case res.diff:
		var d divergence.Diff
		d, report.NoDiff = rc.diff(recordCtx, res.stored)
		res.Diff, res.DiffTruncated, report.MorePaths = d.Entries, d.Truncated, d.MorePaths
		if report.NoDiff == "" && len(d.Entries) == 0 {
			// Unreachable in practice: a request that missed has another
			// fingerprint, so another canonical form, than the reference.
			report.NoDiff = NoDiffEqual
		}
	case res.IncompleteInteraction != nil:
		report.NoDiff = NoDiffIncomplete
	case res.ReceivedFingerprint == nil:
		report.NoDiff = NoDiffUnredactable
	default:
		// It matched a recorded request that has no response to replay.
		report.NoDiff = NoDiffEqual
	}
	report.Diff, report.DiffTruncated = res.Diff, res.DiffTruncated
	result, err := json.Marshal(res)
	if err != nil {
		result = nil // a struct of strings and numbers always marshals; unreachable
	}
	rc.writer.AppendEvent(cassette.Event{
		Kind: "divergence", Source: "retrace", Target: "agent", StartedAt: start,
		Result: result, Status: "divergence", Error: &msg,
		Provenance: "replayed", DeriverVersion: derive.Version,
	})
	rc.divergence.record(report)
	rc.log.Warn("cassette miss", "channel", rc.channel, "upstream", rc.upstream, "reason", reason)

	resolution, err := rc.strategy.OnMiss(ctx, Miss{Channel: rc.channel, Upstream: rc.upstream, Reason: reason})
	switch {
	case err != nil:
		rc.log.Error("divergence strategy failed; aborting the miss", "strategy", rc.strategy.Name(), "error", err)
	case resolution.Respond != nil:
		rc.log.Error("divergence strategy responded, which this version does not support; aborting the miss",
			"strategy", rc.strategy.Name(), "provenance", resolution.Respond.Provenance)
	}
	rc.divergence.signal()
	return msg
}

// diff compares a request that missed with the next unconsumed recorded
// request on the same channel and server (spec §5 step 4). Both are stored,
// redacted bodies. The recorded one is canonicalized again, as the queues
// were built from it: a recorded request with no stored body was queued as
// an empty body, so it is compared as one. With no reference, or one that
// cannot be read, the diff is empty and the reason says why: a reference
// that cannot be read is reported as none, after a warning (spec §6.4).
func (rc *recorder) diff(ctx context.Context, stored []byte) (divergence.Diff, string) {
	empty := divergence.Diff{Entries: []divergence.Entry{}}
	if rc.queues == nil || rc.diffForm == nil {
		return empty, NoDiffNoReference
	}
	ref, ok := rc.queues.NextUnconsumed()
	if !ok {
		rc.log.Debug("no recorded request left to diff the miss against")
		return empty, NoDiffNoReference
	}
	var recorded []byte
	if ref.RequestBlob != nil {
		var err error
		if recorded, err = rc.source.Blob(ctx, *ref.RequestBlob); err != nil {
			rc.log.Warn("cannot read the recorded request for the miss diff", "interaction", ref.ID, "error", err)
			return empty, NoDiffNoReference
		}
	}
	return divergence.Compare(rc.diffForm(recorded), rc.diffForm(stored)), ""
}
