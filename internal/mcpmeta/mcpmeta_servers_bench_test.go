package mcpmeta

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/pmlucero/retrace/internal/cassette"
)

// BenchmarkStoreServerInfoServers measures StoreServerInfo when every server
// answered initialize at the start of the session, followed by 2000 MCP calls
// spread over the servers and 1000 LLM calls. The newest-first scan has to
// walk back through nearly every MCP interaction before it finds the last
// server's initialize.
func BenchmarkStoreServerInfoServers(b *testing.B) {
	for _, n := range []int{1, 10, 50} {
		b.Run(fmt.Sprintf("servers=%d", n), func(b *testing.B) {
			ctx := context.Background()
			c, err := cassette.Create(ctx, filepath.Join(b.TempDir(), "multi.cassette"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = c.Close() })
			list := make([]Server, n)
			for i := range list {
				list[i] = Server{Name: fmt.Sprintf("s%d", i), URL: fmt.Sprintf("http://s%d", i)}
			}
			servers, _ := json.Marshal(list)
			err = c.Write(ctx, func(tx *cassette.Tx) error {
				if err := tx.InsertSession(ctx, cassette.Session{ID: "multi", Mode: "record", Status: "completed",
					CreatedAt: time.Now(), OnMiss: "strict", MCPServers: servers}); err != nil {
					return err
				}
				id := int64(0)
				add := func(channel, upstream, body, resp string) error {
					id++
					req, err := tx.PutBlob(ctx, []byte(body))
					if err != nil {
						return err
					}
					res, err := tx.PutBlob(ctx, []byte(resp))
					if err != nil {
						return err
					}
					if err := tx.BeginInteraction(ctx, cassette.Interaction{ID: id, Channel: channel, Upstream: upstream,
						HTTPMethod: "POST", Path: "/", RequestBlob: &req, StartedAt: time.Now(), Provenance: "recorded"}); err != nil {
						return err
					}
					status := 200
					return tx.CompleteInteraction(ctx, id, cassette.Completion{StatusCode: &status, ResponseBlob: &res, DurationMillis: 1})
				}
				for i := range n {
					name := list[i].Name
					if err := add("mcp", "mcp:"+name,
						`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
						fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":%q}}}`, name)); err != nil {
						return err
					}
				}
				for i := range 3000 {
					if i%3 == 0 {
						err = add("llm", "anthropic",
							fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"turn %d"}]}`, i), `{"type":"message"}`)
					} else {
						err = add("mcp", fmt.Sprintf("mcp:s%d", i%n),
							fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"t"}}`, i+2),
							fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, i+2))
					}
					if err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := StoreServerInfo(ctx, c); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
