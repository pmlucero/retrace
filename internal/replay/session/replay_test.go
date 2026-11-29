package session

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pmlucero/retrace/internal/cassette"
	"github.com/pmlucero/retrace/internal/mcpmeta"
	"github.com/pmlucero/retrace/internal/replay"
)

// sourceCassette returns an empty source cassette whose session row is sess.
func sourceCassette(t *testing.T, sess cassette.Session) *cassette.Cassette {
	t.Helper()
	ctx := context.Background()
	c, err := cassette.Create(ctx, cassette.Path(t.TempDir(), "src"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	sess.ID, sess.Mode, sess.Status, sess.CreatedAt = "src", cassette.ModeRecord, "recording", time.Now()
	sess.Command, sess.Cwd, sess.OnMiss, sess.RetraceVersion = []string{"agent"}, "/", "strict", "dev"
	if err := c.Write(ctx, func(tx *cassette.Tx) error { return tx.InsertSession(ctx, sess) }); err != nil {
		t.Fatal(err)
	}
	return c
}

func prepareParams(mode cassette.Mode) Params {
	return Params{
		Source: "src", Mode: mode, OnMiss: "strict", Command: []string{"agent"}, Cwd: "/",
		ParseURL: parseHTTPURL, Printable: printableText,
	}
}

// Spec §9.3: Prepare separates usage errors from runtime errors.
func TestPrepareErrors(t *testing.T) {
	okRules := []byte(`{}`)
	tests := []struct {
		name    string
		sess    cassette.Session
		mutate  func(*Params)
		usage   bool
		wantMsg string
	}{
		{name: "ok", sess: cassette.Session{Redaction: okRules}},
		{name: "unknown on-miss", sess: cassette.Session{Redaction: okRules},
			mutate: func(p *Params) { p.OnMiss = "bogus" }, usage: true, wantMsg: "--on-miss: bogus"},
		{name: "reserved on-miss", sess: cassette.Session{Redaction: okRules},
			mutate: func(p *Params) { p.OnMiss = "fuzzy" }, usage: true, wantMsg: "--on-miss: fuzzy"},
		{name: "unreadable redaction", sess: cassette.Session{Redaction: []byte(`not json`)},
			wantMsg: "cannot read the session's redaction rules"},
		{name: "unreadable mcp servers", sess: cassette.Session{Redaction: okRules, MCPServers: []byte(`not json`)},
			wantMsg: "cannot read the session's MCP servers"},
		{name: "mcp override of an unknown server",
			sess: cassette.Session{Redaction: okRules, MCPServers: []byte(`[{"name":"a","url":"http://127.0.0.1:1/mcp"}]`)},
			mutate: func(p *Params) {
				p.Mode = cassette.ModeLiveTools
				p.MCP = []mcpmeta.Server{{Name: "zzz", URL: "http://127.0.0.1:2/mcp"}}
			}, usage: true, wantMsg: `no MCP server named "zzz"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := prepareParams(cassette.ModeExact)
			if tc.mutate != nil {
				tc.mutate(&p)
			}
			plan, perr := Prepare(context.Background(), sourceCassette(t, tc.sess), tc.sess, p)
			if tc.wantMsg == "" {
				if perr != nil || plan == nil {
					t.Fatalf("Prepare = %v, %v; want a plan", plan, perr)
				}
				return
			}
			if perr == nil || plan != nil {
				t.Fatalf("Prepare = %v, %v; want an error", plan, perr)
			}
			if perr.Usage != tc.usage || !strings.Contains(perr.Msg, tc.wantMsg) {
				t.Errorf("error = {Usage: %t, Msg: %q}; want usage %t containing %q", perr.Usage, perr.Msg, tc.usage, tc.wantMsg)
			}
			if !tc.usage && len(perr.Attrs) == 0 {
				t.Error("a runtime error carries the attributes to log")
			}
		})
	}
}

// An unknown --on-miss value reports what replay.StrategyByName says.
func TestPrepareUnknownOnMiss(t *testing.T) {
	sess := cassette.Session{Redaction: []byte(`{}`)}
	p := prepareParams(cassette.ModeExact)
	p.OnMiss = "bogus"
	_, perr := Prepare(context.Background(), sourceCassette(t, sess), sess, p)
	if perr == nil || !perr.Usage {
		t.Fatalf("Prepare error = %v; want a usage error", perr)
	}
	_, want := replay.StrategyByName("bogus")
	if want == nil || !strings.Contains(perr.Msg, want.Error()) {
		t.Errorf("Msg = %q; want it to carry %v", perr.Msg, want)
	}
}

func executeFixture(t *testing.T) (*Plan, Env) {
	t.Helper()
	sess := cassette.Session{Redaction: []byte(`{}`)}
	plan, perr := Prepare(context.Background(), sourceCassette(t, sess), sess, prepareParams(cassette.ModeExact))
	if perr != nil {
		t.Fatal(perr)
	}
	return plan, Env{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Stdout: io.Discard, Stderr: io.Discard, Version: "dev"}
}

// A busy port fails Execute before it creates the replay's cassette.
func TestExecuteBusyPort(t *testing.T) {
	plan, env := executeFixture(t)
	busy, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	dir := t.TempDir()
	_, err = Execute(context.Background(), env, plan, Target{Dir: dir, ID: "r1", Listen: busy.Addr().String()})
	if err == nil || !strings.Contains(err.Error(), "listening on") {
		t.Fatalf("err = %v; want a listening error", err)
	}
	assertDirHolds(t, dir)
}

// A failing session insert fails Execute and leaves no cassette behind (#56).
func TestExecuteInsertFails(t *testing.T) {
	plan, env := executeFixture(t)
	dir := t.TempDir()
	_, err := Execute(context.Background(), env, plan, Target{Dir: dir, ID: "r1", Listen: "127.0.0.1:0", Insert: failingInsert})
	if !errors.Is(err, errInsertFailed) || !strings.Contains(err.Error(), "creating the cassette") {
		t.Fatalf("err = %v; want creating the cassette: %v", err, errInsertFailed)
	}
	assertDirHolds(t, dir)
}
