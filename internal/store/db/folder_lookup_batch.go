package db

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// BatchSender sends a batch: the pool, a connection or a transaction.
type BatchSender interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// LocationsInFolderAlone is LocationsInFolder outside a transaction of the
// caller: SwitchFolderLookup and the lookup in one batch, so in one round
// trip. PostgreSQL runs a batch as one transaction, which ends with it, so
// the settings hold for the lookup and are the connection's own again
// afterwards, also after an error.
//
// Written by hand: sqlc keeps the statements' text private to this package.
func LocationsInFolderAlone(ctx context.Context, c BatchSender, arg LocationsInFolderParams) ([]string, error) {
	b := &pgx.Batch{}
	b.Queue(switchFolderLookup)
	b.Queue(locationsInFolder, arg.FolderID, arg.Shas)
	res := c.SendBatch(ctx, b)
	defer func() { _ = res.Close() }()
	// Exec reads the values from before, which nobody needs here, to their
	// end: in every mode of pgx the next result is then the lookup's.
	if _, err := res.Exec(); err != nil {
		return nil, err
	}
	rows, err := res.Query()
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return out, err
}
