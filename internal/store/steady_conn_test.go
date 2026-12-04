package store

import (
	"context"
	"testing"
)

// A request abandoned while its query runs must not break the
// connection for everyone after it.
func TestAbandonedQueryLeavesTheConnectionUsable(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()

	for i := 0; i < 20000; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for j := 0; j < i%400; j++ { //nolint:revive
			}
			cancel()
		}()
		if rows, err := s.DB.QueryContext(ctx, "SELECT 1 UNION ALL SELECT 2"); err == nil {
			for rows.Next() { //nolint:revive
			}
			_ = rows.Close()
		}
		if tx, err := s.DB.BeginTx(ctx, nil); err == nil {
			_, _ = tx.ExecContext(ctx, "SELECT 1")
			_ = tx.Rollback()
		}
		cancel()

		var n int
		if err := s.DB.QueryRow("SELECT 1").Scan(&n); err != nil {
			t.Fatalf("after %d abandoned queries: %v", i+1, err)
		}
	}
}
