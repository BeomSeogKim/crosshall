package domain

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/BeomSeogKim/crosshall/internal/store"
)

// countingTx counts the statements a transaction runs.
type countingTx struct {
	store.Tx
	statements int
}

func (c *countingTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.statements++
	return c.Tx.ExecContext(ctx, query, args...)
}

func (c *countingTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.statements++
	return c.Tx.QueryContext(ctx, query, args...)
}

func (c *countingTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.statements++
	return c.Tx.QueryRowContext(ctx, query, args...)
}

// The dispatcher sweeps four times a second, and members whose session is
// long gone stay live: those the hall cannot reach, and has settled as such,
// must not each cost the sweep statements of their own.
func TestReachSweepDoesNotReadEachMemberItCannotReach(t *testing.T) {
	p := newPublishFixture(t)
	const members = 20
	for i := range members {
		s := p.newSession("claude")
		alias := fmt.Sprintf("gone-%d", i)
		wantOK(t, p.join(s, Join{Channel: "checkout", Alias: alias}, alias+"-join"))
		enrollAndRoute(t, p.fixture, s, fmt.Sprintf("pid-%d-start", 100+i), "startup",
			fmt.Sprintf("/tmp/cc-socks/%d.sock", 100+i), "default", p.now.UnixMilli(), 1)
	}
	p.sweep()
	if unsettled := p.count(`SELECT COUNT(*) FROM binding b JOIN publish_route r ON r.binding_id = b.id
		WHERE b.state = 'live' AND b.reach_seen IS NOT 0`); unsettled != 0 {
		t.Fatalf("%d members not settled as unreachable by the first sweep", unsettled)
	}

	var statements int
	p.update(func(ctx context.Context, tx store.Tx) error {
		counted := &countingTx{Tx: tx}
		_, err := MarkReachChanges(ctx, counted, p.now)
		statements = counted.statements
		return err
	})
	if statements != 1 {
		t.Fatalf("a sweep over %d settled members ran %d statements, want 1", members+1, statements)
	}

	// One of them becoming reachable is still noticed.
	p.clearStamps()
	p.proveRoute()
	p.wantStampMove("proven", true)
}
