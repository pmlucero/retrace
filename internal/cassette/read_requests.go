package cassette

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// InteractionFilter selects interactions by what the cassette stores in the
// interactions table. A zero field does not filter.
type InteractionFilter struct {
	Channel   string   // llm or mcp
	Method    string   // HTTP method
	Upstreams []string // any of these upstreams
}

// filterClause selects the interactions that match an InteractionFilter,
// with the arguments of filterArgs. It is constant, so that no SQL is built
// from values.
const filterClause = ` WHERE (? = '' OR i.channel = ?) AND (? = '' OR i.http_method = ?)
	AND (? = 0 OR i.upstream IN (SELECT value FROM json_each(?)))`

func (f InteractionFilter) args() ([]any, error) {
	upstreams, err := json.Marshal(f.Upstreams)
	if err != nil {
		return nil, fmt.Errorf("encoding upstreams: %w", err)
	}
	return []any{f.Channel, f.Channel, f.Method, f.Method, len(f.Upstreams), string(upstreams)}, nil
}

// InteractionsFiltered returns the interactions that match f, in arrival
// order.
func (c *Cassette) InteractionsFiltered(ctx context.Context, f InteractionFilter) ([]Interaction, error) {
	reqs, err := c.queryInteractions(ctx, f, false, 0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]Interaction, len(reqs))
	for i, r := range reqs {
		out[i] = r.Interaction
	}
	return out, nil
}

// InteractionWithRequest is an interaction together with its request body.
type InteractionWithRequest struct {
	Interaction
	// Request is the body stored under RequestBlob. It is nil when the
	// interaction has no request blob.
	Request []byte
	// RequestErr is the error that Blob returns for RequestBlob, when its row
	// is missing. It is per interaction, not for the whole read, because a
	// cassette is untrusted input and the caller may never need that body.
	RequestErr error
}

// requestPageSize is how many interactions, with their request bodies, one
// query of EachInteractionWithRequest reads. A variable so that tests can
// lower it.
var requestPageSize = 256

// EachInteractionWithRequest calls fn for each interaction that matches f, in
// arrival order, with its request body. It reads the bodies with a JOIN, one
// page of requestPageSize interactions per query, instead of one Blob call per
// interaction, so at most one page of bodies is held in memory at once, and fn
// must not keep Request beyond its call if it wants that bound to hold.
//
// The bound is a number of bodies, not of bytes: a page of large LLM
// requests can still be large. Pages are separate queries, so the cassette
// must not be written during the read.
//
// A page is read completely and its rows are closed before fn runs, so fn may
// call other methods of the cassette. The iteration stops at the first error
// of fn, which is returned as is.
func (c *Cassette) EachInteractionWithRequest(ctx context.Context, f InteractionFilter, fn func(InteractionWithRequest) error) error {
	var after int64
	for {
		page, err := c.requestPage(ctx, f, after)
		if err != nil {
			return err
		}
		for _, r := range page {
			if err := fn(r); err != nil {
				return err
			}
		}
		if len(page) < requestPageSize {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// requestPage reads the interactions that match f with an id above after, in
// id order, at most requestPageSize.
func (c *Cassette) requestPage(ctx context.Context, f InteractionFilter, after int64) ([]InteractionWithRequest, error) {
	return c.queryInteractions(ctx, f, true, after, requestPageSize)
}

// queryInteractions reads the interactions that match f with an id above
// after, in id order, at most limit of them (all when limit is 0).
func (c *Cassette) queryInteractions(ctx context.Context, f InteractionFilter, withRequests bool, after int64, limit int) ([]InteractionWithRequest, error) {
	query := `SELECT ` + interactionColumns + ` FROM interactions i` + filterClause
	if withRequests {
		query = `SELECT ` + interactionColumns + `, b.sha256, b.data FROM interactions i
			LEFT JOIN blobs b ON b.sha256 = i.request_blob` + filterClause
	}
	query += ` AND i.id > ? ORDER BY i.id LIMIT ?`
	args, err := f.args()
	if err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = -1 // SQLite: no limit
	}
	rows, err := c.db.QueryContext(ctx, query, append(args, after, limit)...)
	if err != nil {
		return nil, fmt.Errorf("reading interactions of %s: %w", c.path, err)
	}
	defer rows.Close()

	var out []InteractionWithRequest
	for rows.Next() {
		var (
			key  sql.NullString
			data []byte
		)
		// The blob columns follow interactionColumns, so scanInteraction is
		// reused with two more destinations.
		scan := rows.Scan
		if withRequests {
			scan = func(dest ...any) error { return rows.Scan(append(dest, &key, &data)...) }
		}
		in, err := scanInteraction(scanFunc(scan))
		if err != nil && in.ID != 0 {
			return nil, fmt.Errorf("reading interaction %d of %s: %w", in.ID, c.path, err)
		}
		if err != nil {
			return nil, fmt.Errorf("reading interactions of %s: %w", c.path, err)
		}
		r := InteractionWithRequest{Interaction: in}
		if in.RequestBlob != nil {
			if key.Valid {
				r.Request = data
			} else {
				r.RequestErr = fmt.Errorf("reading blob %s: %w", *in.RequestBlob, ErrNotFound)
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading interactions of %s: %w", c.path, err)
	}
	return out, nil
}

// scanFunc adapts a function to the Scan method that scanInteraction needs.
type scanFunc func(dest ...any) error

func (f scanFunc) Scan(dest ...any) error { return f(dest...) }
