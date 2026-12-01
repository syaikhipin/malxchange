// Package inbox implements the idempotent-consumer dedupe (ADR-0002, per
// research/kafka-outbox.md): the inbox row and the domain write happen in
// the SAME Postgres transaction, so an at-least-once redelivery either
// applies exactly once or not at all — never partially.
package inbox

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Ensure records (messageKey, messageID) as consumed inside tx. It returns
// true when the pair was new — i.e. this delivery should apply the domain
// write — and false when the pair was already consumed (a duplicate
// delivery; skip the write and commit nothing).
func Ensure(ctx context.Context, tx pgx.Tx, messageKey, messageID string) (bool, error) {
	tag, err := tx.Exec(ctx,
		`INSERT INTO inbox (message_key, message_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		messageKey, messageID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Pair is one dedupe key: the (messageKey, messageID) an Ensure records.
type Pair struct {
	Key string
	ID  string
}

// EnsureBatch records many pairs in ONE multi-row insert and reports, per
// input position, which pairs were new. A pair repeated inside the batch
// itself is fresh only at its first position (the intra-batch insert
// conflicts with the row its twin just wrote, exactly like a redelivery
// conflicts with the original). Issue #77: the exchange consumer dedupes
// a whole polled batch per transaction, and one insert per command cost
// a round-trip per order.
func EnsureBatch(ctx context.Context, tx pgx.Tx, pairs []Pair) ([]bool, error) {
	fresh := make([]bool, len(pairs))
	if len(pairs) == 0 {
		return fresh, nil
	}
	keys := make([]string, len(pairs))
	ids := make([]string, len(pairs))
	for i, p := range pairs {
		keys[i], ids[i] = p.Key, p.ID
	}
	rows, err := tx.Query(ctx, `
		INSERT INTO inbox (message_key, message_id)
		SELECT k, i FROM unnest($1::text[], $2::text[]) AS t(k, i)
		ON CONFLICT DO NOTHING
		RETURNING message_key, message_id`, keys, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inserted := map[Pair]bool{}
	for rows.Next() {
		var p Pair
		if err := rows.Scan(&p.Key, &p.ID); err != nil {
			return nil, err
		}
		inserted[p] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	claimed := map[Pair]bool{}
	for i, p := range pairs {
		if inserted[p] && !claimed[p] {
			fresh[i] = true
			claimed[p] = true
		}
	}
	return fresh, nil
}

// Apply runs fn inside tx only if (messageKey, messageID) has not been
// consumed; on duplicate it is a no-op. Either way the transaction commits
// (the dedupe insert itself must persist even when fn does nothing).
func Apply(ctx context.Context, tx pgx.Tx, messageKey, messageID string, fn func(pgx.Tx) error) error {
	fresh, err := Ensure(ctx, tx, messageKey, messageID)
	if err != nil {
		return err
	}
	if !fresh {
		return nil
	}
	return fn(tx)
}
