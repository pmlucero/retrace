package mcpmeta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pmlucero/retrace/internal/cassette"
)

// spec §3.4, §7.2: a blob that cannot be read is an error, but only when no
// later interaction of the same server resolved; errors of several servers
// are all reported.
func TestStoreMCPServerInfoErrors(t *testing.T) {
	type exchange struct {
		upstream, version string
		// lost names the blob removed from the cassette: "request", "response" or "".
		lost string
	}
	const unresolved = `[{"name":"a","url":"http://a"},{"name":"b","url":"http://b"}]`
	const aResolved = `[{"name":"a","url":"http://a","protocol_version":"2025-06-18"},{"name":"b","url":"http://b"}]`
	cases := []struct {
		name      string
		exchanges []exchange
		wantErrs  int // number of joined errors; 0 means success
		wantInfo  string
	}{
		{"newest request lost", []exchange{
			{"mcp:a", "2025-03-26", ""},
			{"mcp:a", "2025-06-18", "request"},
		}, 1, ""},
		{"newest response lost", []exchange{
			{"mcp:a", "2025-03-26", ""},
			{"mcp:a", "2025-06-18", "response"},
		}, 1, ""},
		{"older request lost, later resolves", []exchange{
			{"mcp:a", "2025-03-26", "request"},
			{"mcp:a", "2025-06-18", ""},
		}, 0, aResolved},
		{"older response lost, later resolves", []exchange{
			{"mcp:a", "2025-03-26", "response"},
			{"mcp:a", "2025-06-18", ""},
		}, 0, aResolved},
		{"errors of two servers", []exchange{
			{"mcp:a", "2025-03-26", "request"},
			{"mcp:b", "2025-03-26", "response"},
		}, 2, ""},
		{"error of one server, other resolves", []exchange{
			{"mcp:a", "2025-03-26", "request"},
			{"mcp:b", "2025-03-26", ""},
		}, 1, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "s.cassette")
			c, err := cassette.Create(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })

			var lost []string
			err = c.Write(ctx, func(tx *cassette.Tx) error {
				if err := tx.InsertSession(ctx, cassette.Session{ID: "s", Mode: "record", Status: "recording",
					CreatedAt: time.Now(), OnMiss: "strict", MCPServers: json.RawMessage(unresolved)}); err != nil {
					return err
				}
				for i, ex := range tc.exchanges {
					// The index keeps each blob unique, so removing one loses only it.
					n := strconv.Itoa(i)
					req, err := tx.PutBlob(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"n":`+n+`}}`))
					if err != nil {
						return err
					}
					resp, err := tx.PutBlob(ctx, []byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"`+ex.version+`","n":`+n+`}}`))
					if err != nil {
						return err
					}
					switch ex.lost {
					case "request":
						lost = append(lost, req)
					case "response":
						lost = append(lost, resp)
					}
					id := int64(i + 1)
					if err := tx.BeginInteraction(ctx, cassette.Interaction{ID: id, Channel: "mcp", Upstream: ex.upstream,
						HTTPMethod: "POST", Path: "/", RequestBlob: &req, StartedAt: time.Now(), Provenance: "recorded"}); err != nil {
						return err
					}
					status := 200
					if err := tx.CompleteInteraction(ctx, id, cassette.Completion{StatusCode: &status, ResponseBlob: &resp, DurationMillis: 1}); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			removeBlobs(ctx, t, path, lost)

			err = StoreServerInfo(ctx, c)
			s, sessErr := c.Session(ctx)
			if sessErr != nil {
				t.Fatal(sessErr)
			}
			if tc.wantErrs == 0 {
				if err != nil {
					t.Fatal(err)
				}
				if string(s.MCPServers) != tc.wantInfo {
					t.Errorf("mcp_servers = %s\nwant %s", s.MCPServers, tc.wantInfo)
				}
				return
			}
			if !errors.Is(err, cassette.ErrNotFound) {
				t.Fatalf("StoreServerInfo error = %v; want ErrNotFound", err)
			}
			if got := len(strings.Split(err.Error(), "\n")); got != tc.wantErrs {
				t.Errorf("%d joined errors in %q; want %d", got, err, tc.wantErrs)
			}
			if string(s.MCPServers) != unresolved {
				t.Errorf("mcp_servers changed on error: %s", s.MCPServers)
			}
		})
	}
}

// removeBlobs deletes the blobs with the given keys behind the cassette's
// back. A cassette is untrusted input, so its foreign keys may not hold.
func removeBlobs(ctx context.Context, t *testing.T, path string, keys []string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if _, err := conn.ExecContext(ctx, `DELETE FROM blobs WHERE sha256 = ?`, key); err != nil {
			t.Fatal(err)
		}
	}
}
