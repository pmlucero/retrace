package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pmlucero/retrace/internal/cassette"
)

// fakeSource is an in-memory cassette.
type fakeSource struct {
	chunks map[int64][]cassette.Chunk
	blobs  map[string][]byte
	err    error
}

func (s *fakeSource) Chunks(_ context.Context, id int64) ([]cassette.Chunk, error) {
	return s.chunks[id], s.err
}

func (s *fakeSource) Blob(_ context.Context, key string) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	b, ok := s.blobs[key]
	if !ok {
		return nil, cassette.ErrNotFound
	}
	return b, nil
}

func headersJSON(t *testing.T, h http.Header) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// jsonInteraction returns a non-streamed interaction with body, and a source
// holding it.
func jsonInteraction(t *testing.T, status int, h http.Header, body []byte) (cassette.Interaction, *fakeSource) {
	t.Helper()
	key := cassette.BlobKey(body)
	in := cassette.Interaction{
		ID: 1, Channel: "llm", StatusCode: &status, DurationMillis: duration(10),
		ResponseHeaders: headersJSON(t, h), ResponseBlob: &key,
	}
	return in, &fakeSource{blobs: map[string][]byte{key: body}}
}

// sseEvents are recorded chunks with the framings a stream may use,
// including an unknown event type and an unterminated last event.
var sseEvents = []cassette.Chunk{
	{Index: 0, OffsetMillis: 0, Data: []byte("event: message_start\ndata: {\"type\":\"message_start\"}\n\n")},
	{Index: 1, OffsetMillis: 7, Data: []byte("event: ping\r\ndata: {\"type\": \"ping\"}\r\n\r\n")},
	{Index: 2, OffsetMillis: 7, Data: []byte("event: future_event\rdata: {\"x\":\"é\"}\r\r")},
	{Index: 3, OffsetMillis: 120, Data: []byte(": comment\ndata: {\"type\":\"content_block_delta\"}\n\n")},
	{Index: 4, OffsetMillis: 1500, Data: []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}")},
}

func sseInteraction(t *testing.T, chunks []cassette.Chunk) (cassette.Interaction, *fakeSource) {
	t.Helper()
	status := http.StatusOK
	in := cassette.Interaction{
		ID: 7, Channel: "llm", StatusCode: &status, Streamed: true, DurationMillis: duration(1500),
		ResponseHeaders: headersJSON(t, http.Header{
			"Content-Type": {"text/event-stream; charset=utf-8"},
			"Request-Id":   {"req_1"},
		}),
	}
	return in, &fakeSource{chunks: map[int64][]cassette.Chunk{7: chunks}}
}

// duration returns a recorded duration: an interaction without one is an
// incomplete recording (spec §7.3), which Serve refuses.
func duration(ms int64) *int64 { return &ms }

func concat(chunks []cassette.Chunk) []byte {
	var b []byte
	for _, ch := range chunks {
		b = append(b, ch.Data...)
	}
	return b
}

// fakeClock advances only when slept on, and records each sleep.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return ctx.Err()
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// stampWriter records the clock time of each write and flush.
type stampWriter struct {
	*httptest.ResponseRecorder
	clock  Clock
	writes []time.Time
	// onWrite, if set, runs after each write.
	onWrite func()
}

func (w *stampWriter) Write(b []byte) (int, error) {
	w.writes = append(w.writes, w.clock.Now())
	n, err := w.ResponseRecorder.Write(b)
	if w.onWrite != nil {
		w.onWrite()
	}
	return n, err
}

func TestServeJSON(t *testing.T) {
	body := []byte(`{"id":"msg_1","type":"message","content":[{"type":"text","text":"hi"}]}`)
	tests := []struct {
		name   string
		status int
		body   []byte
	}{
		{"ok", http.StatusOK, body},
		{"overloaded", 529, []byte(`{"type":"error","error":{"type":"overloaded_error"}}`)},
		{"empty", http.StatusOK, []byte{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorded := http.Header{
				"Content-Type":      {"application/json"},
				"Request-Id":        {"req_1"},
				"Set-Cookie":        {"a=1", "b=2"},
				"X-Api-Key":         {"[REDACTED]"},
				"Content-Length":    {"9999"}, // the unredacted body's length
				"Connection":        {"keep-alive, X-Hop"},
				"X-Hop":             {"1"},
				"Keep-Alive":        {"timeout=5"},
				"Transfer-Encoding": {"chunked"},
			}
			in, src := jsonInteraction(t, tt.status, recorded, tt.body)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := serveRecorded(r.Context(), w, src, in, Options{}); err != nil {
					t.Errorf("serveRecorded: %v", err)
				}
			}))
			defer srv.Close()

			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tt.status {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.status)
			}
			if !bytes.Equal(got, tt.body) {
				t.Errorf("body = %q, want %q", got, tt.body)
			}
			if resp.ContentLength != int64(len(tt.body)) {
				t.Errorf("Content-Length = %d, want %d", resp.ContentLength, len(tt.body))
			}
			for _, name := range []string{"Content-Type", "Request-Id", "Set-Cookie", "X-Api-Key"} {
				if g, w := resp.Header.Values(name), recorded.Values(name); !equal(g, w) {
					t.Errorf("%s = %q, want %q", name, g, w)
				}
			}
			for _, name := range []string{"X-Hop", "Keep-Alive"} {
				if v := resp.Header.Values(name); len(v) > 0 {
					t.Errorf("hop-by-hop header %s = %q was replayed", name, v)
				}
			}
			if len(resp.TransferEncoding) > 0 {
				t.Errorf("Transfer-Encoding = %q, want none", resp.TransferEncoding)
			}
		})
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// AC-10: the agent receives exactly the recorded chunks, each one as soon as
// it is written: replay does not buffer the stream.
func TestServeStreamIncremental(t *testing.T) {
	// Strictly increasing offsets make Serve sleep before every chunk but the
	// first, so the gated clock holds each one back.
	chunks := slices.Clone(sseEvents)
	for i := range chunks {
		chunks[i].OffsetMillis = int64(i) * 10
	}
	in, src := sseInteraction(t, chunks)
	clock := &gatedClock{now: time.Unix(0, 0), gates: make(chan struct{})}
	served := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served <- serveRecorded(r.Context(), w, src, in, Options{Realtime: true, Clock: clock})
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		resp.Header.Get("Request-Id") != "req_1" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}

	var got []byte
	for i, ch := range chunks {
		// The next chunk is held back until this one has been read, so a
		// buffered stream would stall here until the timeout.
		buf := make([]byte, len(ch.Data))
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			t.Fatalf("reading chunk %d: %v", i, err)
		}
		got = append(got, buf...)
		if i < len(chunks)-1 {
			clock.release(t)
		}
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, rest...)
	if want := concat(chunks); !bytes.Equal(got, want) {
		t.Errorf("stream = %q, want %q", got, want)
	}
	if err := <-served; err != nil {
		t.Errorf("serveRecorded: %v", err)
	}
}

// gatedClock lets each sleep end only when the test releases it. The gate
// is unbuffered: a release ends exactly one sleep that has already begun.
type gatedClock struct {
	mu    sync.Mutex
	now   time.Time
	gates chan struct{}
}

func (c *gatedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *gatedClock) Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-c.gates:
	case <-ctx.Done():
		return ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return nil
}

func (c *gatedClock) release(t *testing.T) {
	t.Helper()
	select {
	case c.gates <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("serveRecorded is not waiting for the next chunk")
	}
}

// AC-10: without --realtime the stream is byte-identical and nothing waits.
func TestServeStreamImmediate(t *testing.T) {
	in, src := sseInteraction(t, sseEvents)
	clock := newFakeClock()
	rec := httptest.NewRecorder()
	if err := serveRecorded(context.Background(), rec, src, in, Options{Clock: clock}); err != nil {
		t.Fatal(err)
	}
	if got, want := rec.Body.Bytes(), concat(sseEvents); !bytes.Equal(got, want) {
		t.Errorf("stream = %q, want %q", got, want)
	}
	if len(clock.sleeps) > 0 {
		t.Errorf("slept %v without --realtime", clock.sleeps)
	}
	if rec.Header().Get("Content-Length") != "" {
		t.Errorf("a stream got Content-Length %q", rec.Header().Get("Content-Length"))
	}
}

// AC-10: with --realtime each chunk is written exactly at its recorded
// offset from the headers.
func TestServeRealtimeSchedule(t *testing.T) {
	tests := []struct {
		name string
		// lag is how long each write takes, on the fake clock.
		lag time.Duration
	}{
		{"instant writes", 0},
		{"slow writes", 3 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, src := sseInteraction(t, sseEvents)
			clock := newFakeClock()
			start := clock.Now()
			w := &stampWriter{ResponseRecorder: httptest.NewRecorder(), clock: clock,
				onWrite: func() { clock.advance(tt.lag) }}
			if err := serveRecorded(context.Background(), w, src, in, Options{Realtime: true, Clock: clock}); err != nil {
				t.Fatal(err)
			}
			if len(w.writes) != len(sseEvents) {
				t.Fatalf("%d writes, want %d", len(w.writes), len(sseEvents))
			}
			for i, ch := range sseEvents {
				want := time.Duration(ch.OffsetMillis) * time.Millisecond
				if i > 0 && sseEvents[i-1].OffsetMillis == ch.OffsetMillis {
					// A chunk recorded at the same offset follows at once.
					want = w.writes[i-1].Add(tt.lag).Sub(start)
				}
				if got := w.writes[i].Sub(start); got != want {
					t.Errorf("chunk %d written at %v, want %v", i, got, want)
				}
			}
			if got, want := w.Body.Bytes(), concat(sseEvents); !bytes.Equal(got, want) {
				t.Errorf("stream = %q, want %q", got, want)
			}
		})
	}
}

// AC-10: the one wall-clock check, loose on purpose. A chunk is never written
// before its recorded offset; being late is the scheduler's doing, so a late
// attempt is retried a few times before the ±20 ms bound fails the test.
func TestServeRealtimeWallClock(t *testing.T) {
	chunks := []cassette.Chunk{
		{Index: 0, OffsetMillis: 0, Data: []byte("data: 0\n\n")},
		{Index: 1, OffsetMillis: 60, Data: []byte("data: 1\n\n")},
		{Index: 2, OffsetMillis: 120, Data: []byte("data: 2\n\n")},
	}
	in, src := sseInteraction(t, chunks)
	var late string
	for range 3 {
		w := &stampWriter{ResponseRecorder: httptest.NewRecorder(), clock: systemClock{}}
		start := time.Now()
		if err := serveRecorded(context.Background(), w, src, in, Options{Realtime: true}); err != nil {
			t.Fatal(err)
		}
		late = ""
		for i, ch := range chunks {
			want := time.Duration(ch.OffsetMillis) * time.Millisecond
			got := w.writes[i].Sub(start)
			if got < want {
				t.Fatalf("chunk %d written at %v, before its offset %v", i, got, want)
			}
			if got > want+20*time.Millisecond {
				late = fmt.Sprintf("chunk %d written at %v, want %v (±20ms)", i, got, want)
			}
		}
		if late == "" {
			return
		}
	}
	t.Error(late)
}

// An agent that disconnects mid-stream ends the replay at once, even while
// it waits for the next chunk.
func TestServeCancelMidStream(t *testing.T) {
	chunks := []cassette.Chunk{
		{Index: 0, OffsetMillis: 0, Data: []byte("data: first\n\n")},
		{Index: 1, OffsetMillis: time.Hour.Milliseconds(), Data: []byte("data: never\n\n")},
	}
	in, src := sseInteraction(t, chunks)
	served := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served <- serveRecorded(r.Context(), w, src, in, Options{Realtime: true})
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, len(chunks[0].Data))
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	cancel()

	select {
	case err := <-served:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("serveRecorded = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveRecorded did not return after the agent disconnected")
	}
}

// A context already done writes the headers but no chunk.
func TestServeCanceledBeforeChunks(t *testing.T) {
	in, src := sseInteraction(t, sseEvents)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	if err := serveRecorded(ctx, rec, src, in, Options{}); !errors.Is(err, context.Canceled) {
		t.Errorf("serveRecorded = %v, want context.Canceled", err)
	}
	if rec.Body.Len() > 0 {
		t.Errorf("wrote %q after cancellation", rec.Body.Bytes())
	}
}

// Serve reports what it cannot replay before writing anything, so the
// caller can still answer the request.
func TestServeErrorsWriteNothing(t *testing.T) {
	status := http.StatusOK
	code := func(n int) *int { return &n }
	hdr := json.RawMessage(`{"Content-Type":["application/json"]}`)
	key := cassette.BlobKey([]byte("x"))
	src := &fakeSource{blobs: map[string][]byte{key: []byte("x")}}
	incomplete := "an SSE event was dropped; " + cassette.RecordingIncomplete
	d := duration(10)
	boom := errors.New("disk on fire")
	tests := []struct {
		name string
		in   cassette.Interaction
		src  *fakeSource
		want error // nil accepts any error
	}{
		{"no status", cassette.Interaction{DurationMillis: d, ResponseHeaders: hdr}, &fakeSource{}, ErrUnservable},
		{"status below 100", cassette.Interaction{DurationMillis: d, StatusCode: code(99), ResponseHeaders: hdr, ResponseBlob: &key}, src, ErrUnservable},
		{"informational status", cassette.Interaction{DurationMillis: d, StatusCode: code(103), ResponseHeaders: hdr, ResponseBlob: &key}, src, ErrUnservable},
		{"status above 999", cassette.Interaction{DurationMillis: d, StatusCode: code(1000), ResponseHeaders: hdr, ResponseBlob: &key}, src, ErrUnservable},
		{"malformed headers", cassette.Interaction{DurationMillis: d, StatusCode: &status, ResponseHeaders: json.RawMessage("not json"),
			ResponseBlob: &key}, src, nil},
		{"recording incomplete", cassette.Interaction{DurationMillis: d, StatusCode: &status, ResponseHeaders: hdr, Streamed: true,
			Error: &incomplete}, &fakeSource{}, ErrUnservable},
		{"no duration", cassette.Interaction{StatusCode: &status, ResponseHeaders: hdr, ResponseBlob: &key}, src, ErrUnservable},
		{"no headers", cassette.Interaction{DurationMillis: d, StatusCode: &status}, &fakeSource{}, ErrUnservable},
		{"body not recorded", cassette.Interaction{DurationMillis: d, StatusCode: &status, ResponseHeaders: hdr}, &fakeSource{}, ErrUnservable},
		{"blob missing", cassette.Interaction{DurationMillis: d, StatusCode: &status, ResponseHeaders: hdr, ResponseBlob: &key},
			&fakeSource{}, cassette.ErrNotFound},
		{"chunks unreadable", cassette.Interaction{DurationMillis: d, StatusCode: &status, ResponseHeaders: hdr, Streamed: true},
			&fakeSource{err: boom}, boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			err := serveRecorded(context.Background(), rec, tt.src, tt.in, Options{})
			if err == nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("serveRecorded = %v, want %v", err, tt.want)
			}
			if len(rec.Header()) > 0 || rec.Body.Len() > 0 || rec.Flushed {
				t.Errorf("wrote headers %v, body %q", rec.Header(), rec.Body.Bytes())
			}
		})
	}
}

// failingWriter is an agent connection that is gone: every write fails.
type failingWriter struct {
	header http.Header
	flush  bool // false: flushing is not supported
}

func (w *failingWriter) Header() http.Header       { return w.header }
func (w *failingWriter) WriteHeader(int)           {}
func (w *failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func (w *failingWriter) FlushError() error {
	if !w.flush {
		return http.ErrNotSupported
	}
	return nil
}

// Serve reports a failed write or flush, naming what it was writing.
func TestServeWriteErrors(t *testing.T) {
	stream, streamSrc := sseInteraction(t, sseEvents)
	body, bodySrc := jsonInteraction(t, http.StatusOK, http.Header{}, []byte(`{}`))
	tests := []struct {
		name  string
		in    cassette.Interaction
		src   Source
		flush bool
		want  string
	}{
		{"body", body, bodySrc, true, "writing body"},
		{"chunk", stream, streamSrc, true, "writing chunk 0"},
		{"no flusher", stream, streamSrc, false, "flushing headers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &failingWriter{header: http.Header{}, flush: tt.flush}
			err := serveRecorded(context.Background(), w, tt.src, tt.in, Options{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("serveRecorded = %v, want an error about %q", err, tt.want)
			}
		})
	}
}

// Serve replays from a real cassette too.
func TestServeFromCassette(t *testing.T) {
	ctx := context.Background()
	c, err := cassette.Create(ctx, t.TempDir()+"/s.cassette")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	status := http.StatusOK
	err = c.Write(ctx, func(tx *cassette.Tx) error {
		if err := tx.InsertSession(ctx, cassette.Session{ID: "s", Mode: "record", Status: "recording",
			CreatedAt: time.Now(), Command: []string{"agent"}, Cwd: "/", OnMiss: "strict", RetraceVersion: "dev"}); err != nil {
			return err
		}
		const id = 1
		if err := tx.BeginInteraction(ctx, cassette.Interaction{ID: id, Channel: "llm", Upstream: "anthropic",
			HTTPMethod: "POST", Path: "/v1/messages", RequestHeaders: json.RawMessage(`{}`),
			StartedAt: time.Now(), Provenance: "recorded"}); err != nil {
			return err
		}
		for _, ch := range sseEvents {
			ch.InteractionID = id
			if err := tx.AppendChunk(ctx, ch); err != nil {
				return err
			}
		}
		return tx.CompleteInteraction(ctx, id, cassette.Completion{StatusCode: &status, Streamed: true,
			ResponseHeaders: json.RawMessage(`{"Content-Type":["text/event-stream"]}`), DurationMillis: 1})
	})
	if err != nil {
		t.Fatal(err)
	}
	ins, err := c.Interactions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := serveRecorded(ctx, rec, c, ins[0], Options{}); err != nil {
		t.Fatal(err)
	}
	if got, want := rec.Body.Bytes(), concat(sseEvents); !bytes.Equal(got, want) {
		t.Errorf("stream = %q, want %q", got, want)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("Content-Type = %q", got)
	}
}

type noObserver struct{}

func (noObserver) headers(bool)       {}
func (noObserver) write([]byte, bool) {}

// serveRecorded is serve with no observer and the response as recorded.
func serveRecorded(ctx context.Context, w http.ResponseWriter, src Source, in cassette.Interaction, opts Options) error {
	return serve(ctx, w, src, in, opts, noObserver{}, nil)
}
