package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/pmlucero/retrace/internal/cassette"
	"github.com/pmlucero/retrace/internal/replay/session"
)

// AC-43: checkOne marks a replay's cost as unknown when its execution fails,
// or when the replay or the source cannot be read after the agent ran, so the
// budget counts it at its estimate (spec §9.9.6).
func TestCheckOneMarksCostUnknown(t *testing.T) {
	dir := t.TempDir()
	recordHelperSession(t, dir, "a", fakeAnthropic(t).URL)
	ctx := context.Background()
	src, err := cassette.OpenForRead(ctx, cassette.Path(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := src.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name   string
		insert session.InsertFunc
		after  func(string)
		source func(context.Context, *cassette.Cassette) ([]cassette.Event, error)
	}{
		{"execution fails", failingInsert, nil, nil},
		{"replay unreadable", nil, func(path string) {
			if err := os.WriteFile(path, []byte("not a cassette"), 0o600); err != nil {
				t.Errorf("corrupting the replay: %v", err)
			}
		}, nil},
		{"source unreadable", nil, nil, func(context.Context, *cassette.Cassette) ([]cassette.Event, error) {
			return nil, errors.New("source events unreadable")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := &Env{
				Globals: Globals{Dir: dir}, Stdout: io.Discard, Stderr: io.Discard,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Getenv: fakeEnv(nil),
				insertSession: tt.insert, afterReplay: tt.after,
				sourceEvents: tt.source,
			}
			opts := checkOptions{repeat: 1, run: runOptions{command: []string{"true"}, onMiss: "strict"}}
			out := filepath.Join(t.TempDir(), "out")
			if err := os.MkdirAll(out, 0o750); err != nil {
				t.Fatal(err)
			}
			r := checkOne(ctx, env, opts, s, "a.exact.1", out)
			if r.outcome != outcomeError || !r.costUnknown {
				t.Errorf("outcome %v, costUnknown %v; want an error with unknown cost", r.outcome, r.costUnknown)
			}
		})
	}
}
