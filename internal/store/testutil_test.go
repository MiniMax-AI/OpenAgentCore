package store

import (
	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
	"context"
	"database/sql"
	"testing"
)

func openScratchMySQL(t *testing.T, clock ...func() int64) (*sql.DB, *EventStore) {
	t.Helper()
	ctx := context.Background()
	db, err := OpenMySQL(ctx, testmysql.New(t, "oac_store_"))
	if err != nil {
		t.Fatalf("open scratch mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := ApplySchema(ctx, db); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return db, NewEventStore(db, clock...)
}
