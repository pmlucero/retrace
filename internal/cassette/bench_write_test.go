package cassette

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func benchCassette(b *testing.B) *Cassette {
	b.Helper()
	ctx := context.Background()
	c, err := Create(ctx, b.TempDir()+"/bench.cassette")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = c.Close() })
	if err := c.Write(ctx, func(tx *Tx) error { return tx.InsertSession(ctx, testSession()) }); err != nil {
		b.Fatal(err)
	}
	return c
}

// BenchmarkTxBatchChunks writes one batch like the writer does: 1000 chunks
// of one interaction plus its request blob, in one transaction.
func BenchmarkTxBatchChunks(b *testing.B) {
	ctx := context.Background()
	c := benchCassette(b)
	data := []byte("event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a few tokens of text"}}` + "\n\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		err := c.Write(ctx, func(tx *Tx) error {
			body := []byte(fmt.Sprint("request ", i))
			if _, err := tx.PutBlob(ctx, body); err != nil {
				return err
			}
			id := int64(i + 1)
			if err := tx.BeginInteraction(ctx, Interaction{ID: id, Channel: "llm", Upstream: "anthropic",
				HTTPMethod: "POST", Path: "/v1/messages", RequestBlob: ptr(BlobKey(body)),
				StartedAt: time.Now(), Provenance: "recorded"}); err != nil {
				return err
			}
			for j := range 1000 {
				if err := tx.AppendChunk(ctx, Chunk{InteractionID: id, Index: j, OffsetMillis: int64(j), Data: data}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}
