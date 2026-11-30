package cassette

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// AC-54
func TestModeValid(t *testing.T) {
	for m, want := range map[Mode]bool{
		ModeRecord: true, ModeExact: true, ModeSwapModel: true, ModeLiveTools: true,
		"": false, "rewind": false, "Record": false,
	} {
		if got := m.Valid(); got != want {
			t.Errorf("Mode(%q).Valid() = %v, want %v", m, got, want)
		}
	}
}

// AC-54
func TestSessionRejectsUnknownMode(t *testing.T) {
	ctx := context.Background()
	c, path := newCassette(t)
	write(t, c, func(tx *Tx) error { return tx.InsertSession(ctx, testSession()) })
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The schema's CHECK would refuse the update, as it refuses retrace's own writes.
	for _, s := range []string{"PRAGMA ignore_check_constraints = ON", "UPDATE session SET mode = 'rewind'"} {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()
	if _, err := r.Session(ctx); !errors.Is(err, ErrInvalidMode) {
		t.Errorf("Session: err = %v, want ErrInvalidMode", err)
	}
}
