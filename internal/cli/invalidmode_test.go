package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/pmlucero/retrace/internal/cassette"
)

// invalidModeDir returns a dir with a readable cassette "ok" and a cassette
// "bad" whose session.mode is not one of the four modes, and the bytes of bad.
func invalidModeDir(t *testing.T) (dir, badPath string, before []byte) {
	t.Helper()
	dir = t.TempDir()
	seedSession(t, dir, cassette.Session{ID: "ok", Mode: "record", Status: "recording", CreatedAt: lsT0}, nil)
	seedSession(t, dir, cassette.Session{ID: "bad", Mode: "record", Status: "recording", CreatedAt: lsT0, Command: []string{"true"}}, nil)
	badPath = cassette.Path(dir, "bad")
	db, err := sql.Open("sqlite", badPath)
	if err != nil {
		t.Fatal(err)
	}
	// The schema's CHECK would refuse the update, as it refuses retrace's own writes.
	for _, s := range []string{"PRAGMA ignore_check_constraints = ON", "UPDATE session SET mode = 'rewind'"} {
		if _, err := db.ExecContext(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err = os.ReadFile(badPath) //nolint:gosec // G304: a file of this test
	if err != nil {
		t.Fatal(err)
	}
	return dir, badPath, before
}

func assertUnmodified(t *testing.T, path string, before []byte) {
	t.Helper()
	after, err := os.ReadFile(path) //nolint:gosec // G304: a file of this test
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("a command modified the rejected cassette")
	}
}

// AC-54: ls skips a cassette with an unknown mode with a warning and exits 0.
func TestLsSkipsUnknownMode(t *testing.T) {
	dir, path, before := invalidModeDir(t)
	r := runLsCmd(dir, "--json")
	if r.code != ExitOK {
		t.Fatalf("ls: exit code %d, stderr:\n%s", r.code, r.stderr)
	}
	var listed []lsEntry
	if err := json.Unmarshal([]byte(r.stdout.String()), &listed); err != nil || len(listed) != 1 || listed[0].ID != "ok" {
		t.Errorf("ls listed %+v (%v), want only ok", listed, err)
	}
	if !strings.Contains(r.stderr.String(), "bad.cassette") {
		t.Errorf("ls does not warn about bad.cassette:\n%s", r.stderr)
	}
	assertUnmodified(t, path, before)
}

// AC-54: show exits 1 for a cassette with an unknown mode.
func TestShowRejectsUnknownMode(t *testing.T) {
	dir, path, before := invalidModeDir(t)
	r := runShowCmd(dir, "bad")
	if r.code != ExitError || !strings.Contains(r.stderr.String(), "unknown mode") {
		t.Errorf("show: exit code %d, want %d and an unknown mode error; stderr:\n%s", r.code, ExitError, r.stderr)
	}
	assertUnmodified(t, path, before)
}

// AC-54: run exits 1 for a cassette with an unknown mode, starts no replay and
// sends no request to the upstream.
func TestRunRejectsUnknownMode(t *testing.T) {
	dir, path, before := invalidModeDir(t)
	up := newSwapUpstream(t)
	r := runRunCmd(t, dir, "bad", "--model", "m", "--anthropic-upstream", up.URL, "--listen", "127.0.0.1:0")
	if r.code != ExitError || !strings.Contains(r.stderr.String(), "unknown mode") {
		t.Errorf("run: exit code %d, want %d and an unknown mode error; stderr:\n%s", r.code, ExitError, r.stderr)
	}
	if got := up.requested(); len(got) != 0 {
		t.Errorf("upstream was asked for %v, want no request", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Errorf("dir has %d files (%v), want 2: no replay cassette", len(entries), err)
	}
	assertUnmodified(t, path, before)
}
