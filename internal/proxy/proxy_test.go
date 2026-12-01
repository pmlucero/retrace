package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pmlucero/retrace/internal/cassette"
	"github.com/pmlucero/retrace/internal/redact"
)

// harness runs a Proxy that records into a fresh cassette and forwards
// /llm/anthropic to upstream, or to an address where nothing listens if
// upstream is nil.
type harness struct {
	t      *testing.T
	c      *cassette.Cassette
	w      *cassette.Writer
	server *httptest.Server
}

func newHarness(t *testing.T, upstream http.Handler) *harness {
	t.Helper()
	return newHarnessWith(t, upstream, 0, redact.NewRules(nil, nil))
}

// newHarnessWith is newHarness with a MaxBodyBytes and redaction rules.
func newHarnessWith(t *testing.T, upstream http.Handler, maxBody int64, rules *redact.Rules) *harness {
	t.Helper()
	return newHarnessOpts(t, upstream, harnessOptions{maxBody: maxBody, rules: rules})
}

type harnessOptions struct {
	maxBody   int64
	rules     *redact.Rules
	deriver   cassette.Deriver
	transport http.RoundTripper
	// provenance and rewrite configure the LLM route.
	provenance string
	rewrite    func(method, path string, body []byte) []byte
	// prefix and targetPath, if set, replace the route's prefix and are
	// appended to its target URL (a path, a query or both).
	prefix     string
	targetPath string
	// limits, if set, serves through NewServer: Guard with these limits.
	limits *Limits
	logger *slog.Logger
}

func newHarnessOpts(t *testing.T, upstream http.Handler, o harnessOptions) *harness {
	t.Helper()
	if o.rules == nil {
		o.rules = redact.NewRules(nil, nil)
	}
	ctx := context.Background()
	target, _ := url.Parse("http://127.0.0.1:1")
	if upstream != nil {
		up := httptest.NewServer(upstream)
		t.Cleanup(up.Close)
		target, _ = url.Parse(up.URL + o.targetPath)
	}
	if o.prefix == "" {
		o.prefix = "/llm/anthropic"
	}

	c, err := cassette.Create(ctx, filepath.Join(t.TempDir(), "s.cassette"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	err = c.Write(ctx, func(tx *cassette.Tx) error {
		return tx.InsertSession(ctx, cassette.Session{ID: "s", Mode: "record", Status: "recording",
			CreatedAt: time.Now(), Command: []string{"agent"}, Cwd: "/", OnMiss: "strict", RetraceVersion: "dev"})
	})
	if err != nil {
		t.Fatal(err)
	}
	w, err := cassette.NewWriter(ctx, c, cassette.WriterOptions{Deriver: o.deriver})
	if err != nil {
		t.Fatal(err)
	}
	p := New(Config{
		Routes: []Route{{Prefix: o.prefix, Channel: "llm", Upstream: "anthropic", Target: target,
			Provenance: o.provenance, Rewrite: o.rewrite}},
		Writer:       w,
		Redact:       o.rules,
		Transport:    o.transport,
		MaxBodyBytes: o.maxBody,
		Logger:       o.logger,
	})
	server := httptest.NewUnstartedServer(p)
	if o.limits != nil {
		server.Config = NewServer(p, o.logger, *o.limits, "127.0.0.1")
	}
	server.Start()
	t.Cleanup(server.Close)
	return &harness{t: t, c: c, w: w, server: server}
}

// interactions ends the session and returns what was recorded. Like record,
// it first waits for in-flight handlers: an exchange the agent abandons
// completes when the proxy closes the upstream body.
func (h *harness) interactions() []cassette.Interaction {
	h.t.Helper()
	h.server.Close()
	if err := h.w.Close(context.Background(), cassette.SessionEnd{Status: "completed", EndedAt: time.Now()}); err != nil {
		h.t.Fatalf("closing writer: %v", err)
	}
	all, err := h.c.Interactions(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return all
}

func (h *harness) blob(key *string) string {
	h.t.Helper()
	if key == nil {
		h.t.Fatal("blob reference is nil")
	}
	b, err := h.c.Blob(context.Background(), *key)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

func headerValue(t *testing.T, raw json.RawMessage, name string) string {
	t.Helper()
	var h http.Header
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatalf("headers %s: %v", raw, err)
	}
	return h.Get(name)
}

// AC-02
func TestProxyRecordsAJSONExchange(t *testing.T) {
	var gotPath, gotKey, gotEncoding string
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey, gotEncoding = r.URL.RequestURI(), r.Header.Get("X-Api-Key"), r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_1")
		_, _ = io.WriteString(w, `{"type":"message","content":[]}`)
	}))

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, h.server.URL+"/llm/anthropic/v1/messages?beta=true&api_key=sk-q",
		strings.NewReader(`{"model":"m","messages":[]}`))
	req.Header.Set("X-Api-Key", "sk-ant-secret")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != 200 || string(body) != `{"type":"message","content":[]}` {
		t.Fatalf("agent got %d %q", resp.StatusCode, body)
	}
	if gotPath != "/v1/messages?beta=true&api_key=sk-q" || gotKey != "sk-ant-secret" {
		t.Errorf("upstream got %s with key %q, want the route stripped and the real key", gotPath, gotKey)
	}
	if gotEncoding != "gzip" {
		t.Errorf("upstream Accept-Encoding = %q, want the transport's own gzip (spec §3.3)", gotEncoding)
	}

	all := h.interactions()
	if len(all) != 1 {
		t.Fatalf("got %d interactions, want 1", len(all))
	}
	in := all[0]
	if in.Channel != "llm" || in.Upstream != "anthropic" || in.HTTPMethod != "POST" ||
		!strings.HasPrefix(in.Path, "/v1/messages?beta=true&api_key=[REDACTED:") {
		t.Errorf("request line = %s %s %s %s, want the query credential redacted (spec §3.5)", in.Channel, in.Upstream, in.HTTPMethod, in.Path)
	}
	if got := h.blob(in.RequestBlob); got != `{"model":"m","messages":[]}` {
		t.Errorf("request body = %q", got)
	}
	if got := h.blob(in.ResponseBlob); got != string(body) {
		t.Errorf("response body = %q, want what the agent got", got)
	}
	if in.StatusCode == nil || *in.StatusCode != 200 || in.Streamed || in.Error != nil {
		t.Errorf("completion = status %v, streamed %v, error %v", in.StatusCode, in.Streamed, in.Error)
	}
	if in.TTFBMillis == nil || in.DurationMillis == nil || *in.DurationMillis < *in.TTFBMillis {
		t.Errorf("timing = ttfb %v, duration %v", in.TTFBMillis, in.DurationMillis)
	}
	if got := headerValue(t, in.RequestHeaders, "X-Api-Key"); !strings.HasPrefix(got, "[REDACTED:") {
		t.Errorf("stored X-Api-Key = %q, want it redacted (AC-06)", got)
	}
	if got := headerValue(t, in.ResponseHeaders, "Request-Id"); got != "req_1" {
		t.Errorf("stored Request-Id = %q", got)
	}
}

// AC-14: a route can forward a rewritten body while the cassette stores the
// body the agent sent (spec §4.2).
func TestProxyForwardsARewrittenBody(t *testing.T) {
	var got []byte
	var gotLength int64
	var gotPath string
	h := newHarnessOpts(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		gotLength, gotPath = r.ContentLength, r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}), harnessOptions{provenance: "live", rewrite: func(method, path string, body []byte) []byte {
		if method != http.MethodPost || path != "/v1/messages" {
			return body
		}
		return []byte(`{"model":"a-much-longer-model-name"}`)
	}})

	const sent = `{"model":"m"}`
	for _, path := range []string{"/v1/messages?beta=true", "/v1/models"} {
		resp, err := post(h.server.URL+"/llm/anthropic"+path, sent)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		want := sent
		if path == "/v1/messages?beta=true" {
			want = `{"model":"a-much-longer-model-name"}`
		}
		if string(got) != want || gotLength != int64(len(want)) || gotPath != path {
			t.Errorf("%s: upstream got %s %q (Content-Length %d), want %q", path, gotPath, got, gotLength, want)
		}
	}

	all := h.interactions()
	if len(all) != 2 {
		t.Fatalf("got %d interactions, want 2", len(all))
	}
	for _, in := range all {
		if got := h.blob(in.RequestBlob); got != sent {
			t.Errorf("%s: stored request %q, want the agent's %q", in.Path, got, sent)
		}
		if in.Provenance != "live" {
			t.Errorf("%s: provenance %q, want live", in.Path, in.Provenance)
		}
	}
}

// AC-03
func TestProxyStreamsSSEWithoutBuffering(t *testing.T) {
	events := []string{
		"event: message_start\ndata: {\"type\":\"message_start\"}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	firstSeen := make(chan struct{})
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, events[0])
		w.(http.Flusher).Flush()
		// The upstream holds the rest until the agent has the first event:
		// if the proxy buffered, this would never happen.
		select {
		case <-firstSeen:
		case <-time.After(5 * time.Second):
			return
		}
		time.Sleep(20 * time.Millisecond)
		for _, e := range events[1:] {
			_, _ = io.WriteString(w, e)
			w.(http.Flusher).Flush()
		}
	}))

	resp, err := post(h.server.URL+"/llm/anthropic/v1/messages", `{"stream":true}`)
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(resp.Body)
	first, err := r.ReadString('\n')
	if err != nil || first != "event: message_start\n" {
		t.Fatalf("first line = %q, %v", first, err)
	}
	close(firstSeen)
	rest, _ := io.ReadAll(r)
	_ = resp.Body.Close()
	if got := first + string(rest); got != strings.Join(events, "") {
		t.Errorf("agent got %q", got)
	}

	all := h.interactions()
	if len(all) != 1 || !all[0].Streamed || all[0].ResponseBlob != nil || all[0].Error != nil {
		t.Fatalf("interactions = %+v, want one streamed interaction without a response blob", all)
	}
	chunks, err := h.c.Chunks(context.Background(), all[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != len(events) {
		t.Fatalf("got %d chunks, want %d", len(chunks), len(events))
	}
	for i, ch := range chunks {
		if string(ch.Data) != events[i] {
			t.Errorf("chunk %d = %q, want %q", i, ch.Data, events[i])
		}
	}
	if chunks[0].OffsetMillis > chunks[1].OffsetMillis || chunks[1].OffsetMillis < 20 {
		t.Errorf("offsets %d, %d: want them from the response start, the second after the upstream's pause",
			chunks[0].OffsetMillis, chunks[1].OffsetMillis)
	}
}

func TestProxyRecordsAnUnreachableUpstream(t *testing.T) {
	h := newHarness(t, nil)

	resp, err := post(h.server.URL+"/llm/anthropic/v1/messages", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("agent got %d, want 502", resp.StatusCode)
	}
	all := h.interactions()
	if len(all) != 1 || all[0].Error == nil || all[0].StatusCode != nil || all[0].DurationMillis == nil {
		t.Errorf("interactions = %+v, want one completed with an error and no status", all)
	}
}

// failingTransport fails every request with err.
type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// spec §3.5, #204: the stored error is redacted, the agent's 502 is not.
func TestProxyRedactsURLsInStoredErrorsOnly(t *testing.T) {
	const raw = "https://u:p@h/x?access_token=abc" //nolint:gosec // G101: a fake credential
	h := newHarnessOpts(t, nil, harnessOptions{
		transport: failingTransport{fmt.Errorf("x: %w", &url.Error{Op: "Get", URL: raw, Err: io.EOF})},
	})
	resp, err := post(h.server.URL+"/llm/anthropic/v1/messages", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), raw) {
		t.Errorf("agent got %d %q, want 502 with the original URL", resp.StatusCode, body)
	}
	all := h.interactions()
	if len(all) != 1 || all[0].Error == nil {
		t.Fatalf("interactions = %+v, want one with an error", all)
	}
	got := *all[0].Error
	if strings.Contains(got, "u:p") || strings.Contains(got, "abc") || !strings.Contains(got, "REDACTED") {
		t.Errorf("stored error = %q, want the URL redacted", got)
	}
}

func TestProxyRecordsAStreamTheAgentAbandons(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // the proxy cancels when the agent leaves
	}))

	resp, err := post(h.server.URL+"/llm/anthropic/v1/messages", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	// The interaction completes asynchronously after the agent leaves:
	// begin, one chunk and the completion.
	waitFor(t, func() bool { return h.w.Stats().Written >= 3 })
	all := h.interactions()
	if len(all) != 1 {
		t.Fatalf("got %d interactions", len(all))
	}
	in := all[0]
	if in.Error == nil || *in.Error != "the agent closed the connection before the response ended" || in.DurationMillis == nil {
		t.Errorf("interaction error = %v, want it completed saying the agent left", in.Error)
	}
}

// spec §3.3: the agent and the cassette both get the decoded bytes.
func TestProxyDecodesACompressedResponse(t *testing.T) {
	const body = `{"type":"message","content":[{"type":"text","text":"compressed"}]}`
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			http.Error(w, "expected gzip to be accepted", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = io.WriteString(gz, body)
		_ = gz.Close()
	}))

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, h.server.URL+"/llm/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Accept-Encoding", "gzip") // as an agent might; Go's client then does not decode it
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(got) != body || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("agent got %q with Content-Encoding %q, want the plain body", got, resp.Header.Get("Content-Encoding"))
	}

	in := h.interactions()[0]
	if stored := h.blob(in.ResponseBlob); stored != body {
		t.Errorf("stored body = %q, want what the agent got", stored)
	}
	if enc := headerValue(t, in.ResponseHeaders, "Content-Encoding"); enc != "" {
		t.Errorf("stored Content-Encoding = %q, want none", enc)
	}
}

func TestProxyForwardsButDoesNotRecordOversizedBodies(t *testing.T) {
	big := strings.Repeat("x", 4096)
	h := newHarnessWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: small\n\n")
			_, _ = io.WriteString(w, "data: "+big+"\n\n") // one event over the limit
			return
		}
		_, _ = io.WriteString(w, big)
	}), 1024, redact.NewRules(nil, nil))

	for _, path := range []string{"/plain", "/stream"} {
		resp, err := post(h.server.URL+"/llm/anthropic"+path, `{}`)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(got), big) {
			t.Errorf("%s: the agent did not get the whole body", path)
		}
	}

	all := h.interactions()
	if len(all) != 2 {
		t.Fatalf("got %d interactions", len(all))
	}
	plain, stream := all[0], all[1]
	if plain.ResponseBlob != nil || plain.Error == nil || !strings.Contains(*plain.Error, "exceeded 1024 bytes") {
		t.Errorf("plain: blob %v, error %v; want no blob and an error", plain.ResponseBlob, plain.Error)
	}
	if stream.Error == nil || !strings.Contains(*stream.Error, "SSE event exceeded") {
		t.Errorf("stream: error %v, want the oversized event reported", stream.Error)
	}
	if chunks, _ := h.c.Chunks(context.Background(), stream.ID); len(chunks) != 1 {
		t.Errorf("stream: got %d chunks, want the one before the oversized event", len(chunks))
	}
	for _, in := range all {
		if !incomplete(in) {
			t.Errorf("%s: error %v, want it marked as incomplete", in.Path, in.Error)
		}
	}
}

// incomplete reports whether in carries the marker of an incomplete recording
// (spec §7.2).
func incomplete(in cassette.Interaction) bool {
	return cassette.MarksIncomplete(in.Error)
}

// AC-25
func TestProxyRedactsBodiesOnlyInTheCassette(t *testing.T) {
	const (
		reqBody  = `{"messages":[{"role":"user","content":"hi"}],"metadata":{"email":"req@example.com"}}`
		respBody = `{"content":[{"type":"text","text":"hello"}],"email":"resp@example.com"}`
		sseEvent = "event: message_start\ndata: {\"message\":{\"email\":\"sse@example.com\"}}\n\n"
	)
	var gotReq string
	email, _ := redact.ParsePath("$..email")
	h := newHarnessWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotReq = string(b)
		if r.URL.Path == "/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseEvent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, respBody)
	}), 0, redact.NewRules(nil, []redact.Path{email}))

	// In this order: interaction 1 is plain, 2 is streamed.
	for _, c := range []struct{ path, want string }{{"/plain", respBody}, {"/stream", sseEvent}} {
		path, want := c.path, c.want
		resp, err := post(h.server.URL+"/llm/anthropic"+path, reqBody)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(got) != want {
			t.Errorf("%s: agent got %q, want the original", path, got)
		}
		if gotReq != reqBody {
			t.Errorf("%s: upstream got %q, want the original", path, gotReq)
		}
	}

	all := h.interactions()
	if len(all) != 2 {
		t.Fatalf("got %d interactions", len(all))
	}
	stored := h.blob(all[0].RequestBlob) + h.blob(all[0].ResponseBlob) + h.blob(all[1].RequestBlob)
	chunks, _ := h.c.Chunks(context.Background(), all[1].ID)
	for _, ch := range chunks {
		stored += string(ch.Data)
	}
	if strings.Count(stored, "[REDACTED:") != 4 {
		t.Errorf("stored bodies = %s, want the four emails redacted", stored)
	}
	path := h.c.Path()
	if err := h.c.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the cassette this test created
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("@example.com")) {
		t.Error("an email appears in the cassette file")
	}
}

// spec §3.5: a body that cannot be redacted is forwarded but never stored.
func TestProxyDoesNotStoreBodiesItCannotRedact(t *testing.T) {
	deep := `{"email":"x@example.com","n":` + strings.Repeat("[", 2000) + strings.Repeat("]", 2000) + `}`
	email, _ := redact.ParsePath("$..email")
	var gotReq string
	h := newHarnessWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotReq = string(b)
		_, _ = io.WriteString(w, deep)
	}), 0, redact.NewRules(nil, []redact.Path{email}))

	resp, err := post(h.server.URL+"/llm/anthropic/v1/messages", deep)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(got) != deep || gotReq != deep {
		t.Fatal("the agent or the upstream did not get the original body")
	}

	in := h.interactions()[0]
	if in.RequestBlob != nil || in.ResponseBlob != nil {
		t.Errorf("blobs %v, %v; want neither body stored", in.RequestBlob, in.ResponseBlob)
	}
	if in.Error == nil || strings.Count(*in.Error, "forwarded but not recorded") != 2 {
		t.Errorf("error = %v, want both bodies explained", in.Error)
	}
	if !incomplete(in) || strings.Count(*in.Error, cassette.RecordingIncomplete) != 1 {
		t.Errorf("error = %v, want it marked as incomplete once", in.Error)
	}
}

// An SSE event that cannot be redacted stops the recording of the stream, and
// the interaction is marked as incomplete (spec §3.5, §7.2).
func TestProxyStopsRecordingAStreamItCannotRedact(t *testing.T) {
	deep := `{"email":"x@example.com","n":` + strings.Repeat("[", 2000) + strings.Repeat("]", 2000) + `}`
	email, _ := redact.ParsePath("$..email")
	stream := "data: {\"ok\":true}\n\n" + "data: " + deep + "\n\n" + "data: {\"ok\":true}\n\n"
	// The whole stream arrives in one read, so the events after the
	// unredactable one reach the proxy together with it.
	h := newHarnessOpts(t, nil, harnessOptions{
		rules:     redact.NewRules(nil, []redact.Path{email}),
		transport: oneReadTransport{contentType: "text/event-stream", body: stream},
	})

	resp, err := post(h.server.URL+"/llm/anthropic/v1/messages", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(got), deep) || strings.Count(string(got), `{"ok":true}`) != 2 {
		t.Fatal("the agent did not get the whole stream")
	}

	in := h.interactions()[0]
	if !incomplete(in) || !strings.Contains(*in.Error, "could not be redacted") {
		t.Errorf("error = %v, want it marked as incomplete and explained", in.Error)
	}
	if chunks, _ := h.c.Chunks(context.Background(), in.ID); len(chunks) != 1 {
		t.Errorf("got %d chunks, want only the one before the event", len(chunks))
	}
}

// oneReadTransport answers every request with body, which the response hands
// over in a single Read.
type oneReadTransport struct {
	contentType string
	body        string
}

func (o oneReadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {o.contentType}},
		Body:   &oneRead{data: []byte(o.body)}, ContentLength: -1, Request: r,
	}, nil
}

// oneRead returns all of data in its first Read, whatever the buffer size, so
// the test does not depend on how a reader would split it.
type oneRead struct {
	data []byte
	done bool
}

func (o *oneRead) Read(p []byte) (int, error) {
	if o.done {
		return 0, io.EOF
	}
	if len(p) < len(o.data) {
		return 0, fmt.Errorf("read buffer of %d bytes, want at least %d", len(p), len(o.data))
	}
	o.done = true
	return copy(p, o.data), nil
}

func (o *oneRead) Close() error { return nil }

// A response with no body, such as a 204, is recorded as complete with an
// empty response blob.
func TestProxyRecordsAnEmptyResponse(t *testing.T) {
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	resp, err := post(h.server.URL+"/llm/anthropic/v1/messages", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	in := h.interactions()[0]
	if in.Error != nil || in.StatusCode == nil || *in.StatusCode != http.StatusNoContent || in.ResponseBlob == nil {
		t.Fatalf("interaction = status %v, blob %v, error %v; want a complete 204 with a blob", in.StatusCode, in.ResponseBlob, in.Error)
	}
	if body, err := h.c.Blob(context.Background(), *in.ResponseBlob); err != nil || len(body) != 0 {
		t.Errorf("response blob = %q, %v; want empty", body, err)
	}
}

// A request for the bare route goes to exactly the registered URL, with no
// trailing slash. One below it, even just "/", goes to the URL's path and
// the rest joined with a single slash. The query goes after any query in
// the URL. Both /mcp/orders and /mcp/orders/ are stored with path "/"
// (spec §3.4, §7.2, #121). The upstream answers any other path with a
// redirect, like a Starlette MCP server does for /mcp/.
func TestProxyForwardsToTheRegisteredPath(t *testing.T) {
	tests := []struct {
		name, target, path, wantUpstream, wantQuery, wantRecorded string
	}{
		{"bare route", "/mcp", "/mcp/orders", "/mcp", "", "/"},
		{"bare route with a trailing slash", "/mcp", "/mcp/orders/", "/mcp/", "", "/"},
		{"subpath", "/mcp", "/mcp/orders/x", "/mcp/x", "", "/x"},
		{"bare route, target with a trailing slash", "/mcp/", "/mcp/orders", "/mcp/", "", "/"},
		{"subpath, target with a trailing slash", "/mcp/", "/mcp/orders/x", "/mcp/x", "", "/x"},
		{"bare route, target without a path", "", "/mcp/orders", "/", "", "/"},
		{"subpath, target without a path", "", "/mcp/orders/x", "/x", "", "/x"},
		{"bare route, query", "/mcp", "/mcp/orders?a=1", "/mcp", "a=1", "/?a=1"},
		{"bare route, query in the target", "/mcp?k=v", "/mcp/orders?a=1", "/mcp", "k=v&a=1", "/?a=1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got, gotQuery string
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, gotQuery = r.URL.Path, r.URL.RawQuery
				if r.URL.Path != tt.wantUpstream {
					http.Redirect(w, r, tt.wantUpstream, http.StatusTemporaryRedirect)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			})
			h := newHarnessOpts(t, upstream, harnessOptions{prefix: "/mcp/orders", targetPath: tt.target})
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, h.server.URL+tt.path, strings.NewReader(`{}`))
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if got != tt.wantUpstream || gotQuery != tt.wantQuery || resp.StatusCode != http.StatusOK {
				t.Errorf("upstream got %q?%s, agent got %d; want %q?%s and 200", got, gotQuery, resp.StatusCode, tt.wantUpstream, tt.wantQuery)
			}
			if in := h.interactions(); len(in) != 1 || in[0].Path != tt.wantRecorded {
				t.Errorf("recorded %+v; want one interaction with path %q", in, tt.wantRecorded)
			}
		})
	}
}

func TestProxyRejectsUnknownRoutes(t *testing.T) {
	h := newHarness(t, http.NotFoundHandler())
	for _, path := range []string{"/", "/llm/anthropicx/v1", "/mcp/orders"} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, h.server.URL+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
	if all := h.interactions(); len(all) != 0 {
		t.Errorf("recorded %d interactions for unknown routes", len(all))
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func post(url, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}
