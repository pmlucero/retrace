package cassette

import (
	"context"
	"testing"
	"time"
)

// Several chunks and duplicate blobs in one Tx go through the statements
// prepared once per Tx: the dedup (ON CONFLICT DO NOTHING) must still work.
func TestTxSeveralChunksAndDuplicateBlobsInOneTx(t *testing.T) {
	ctx := context.Background()
	c, err := Create(ctx, t.TempDir()+"/multi.cassette")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	var key1, key2 string
	err = c.Write(ctx, func(tx *Tx) error {
		if err := tx.InsertSession(ctx, testSession()); err != nil {
			return err
		}
		var err error
		if key1, err = tx.PutBlob(ctx, []byte("same")); err != nil {
			return err
		}
		if key2, err = tx.PutBlob(ctx, []byte("same")); err != nil {
			return err
		}
		if _, err = tx.PutBlob(ctx, []byte("other")); err != nil {
			return err
		}
		if err := tx.BeginInteraction(ctx, Interaction{ID: 1, Channel: "llm", Upstream: "anthropic",
			HTTPMethod: "POST", Path: "/v1/messages", StartedAt: time.Now(), Provenance: "recorded"}); err != nil {
			return err
		}
		for i := range 5 {
			if err := tx.AppendChunk(ctx, Chunk{InteractionID: 1, Index: i, OffsetMillis: int64(i), Data: []byte{byte('a' + i)}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if key1 != key2 {
		t.Fatalf("same content got keys %s and %s", key1, key2)
	}
	var n int
	if err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM blobs`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("blobs = %d, err %v; want 2", n, err)
	}
	chunks, err := c.Chunks(ctx, 1)
	if err != nil || len(chunks) != 5 || string(chunks[4].Data) != "e" {
		t.Fatalf("chunks = %v, err %v", chunks, err)
	}
}
