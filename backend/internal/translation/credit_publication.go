package translation

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// CommittedCreditModelSQL identifies exact model rows retired by a published
// protection change. Every reader excludes them until bounded cleanup finishes;
// refreshing source availability does not make their old names current again.
func CommittedCreditModelSQL(alias string) string {
	return `EXISTS(SELECT 1 FROM source_catalog_publication_entity credit
		JOIN source_catalog_publication operation ON operation.id=credit.operation_id
		WHERE credit.entity_kind='credit_model' AND credit.entity_id=` + alias + `.id AND operation.state='committed')`
}

// PublicationCreditsChangedTx compares the public card with the projection of
// this operation. Other preparing operations stay hidden in both reads.
func PublicationCreditsChangedTx(ctx context.Context, tx *sql.Tx, operation int64, kind string, id int64) (changed bool, err error) {
	if kind != "entry" && kind != "series" {
		return false, nil
	}
	var previous int64
	if err = tx.QueryRowContext(ctx, `SELECT operation_id FROM source_catalog_publication_writer WHERE id=1`).Scan(&previous); err != nil {
		return false, err
	}
	defer func() {
		_, restoreErr := tx.ExecContext(ctx, `UPDATE source_catalog_publication_writer SET operation_id=? WHERE id=1`, previous)
		err = errors.Join(err, restoreErr)
	}()
	if _, err = tx.ExecContext(ctx, `UPDATE source_catalog_publication_writer SET operation_id=0 WHERE id=1`); err != nil {
		return false, err
	}
	before, err := creditNamesOrAbsent(ctx, tx, creditEntity{kind, id})
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE source_catalog_publication_writer SET operation_id=? WHERE id=1`, operation); err != nil {
		return false, err
	}
	after, err := creditNamesOrAbsent(ctx, tx, creditEntity{kind, id})
	return !slices.Equal(before, after), err
}

// Publication notifications are separate from bounded row retirement. The
// prepared scopes and row-id markers make stale models unusable at the marker;
// cleanup deletes only those exact rows in bounded writer transactions.
func NotifyPublicationCreditsTx(ctx context.Context, tx *sql.Tx, operation int64) error {
	var changed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM source_catalog_publication_entity
		WHERE operation_id=? AND entity_kind IN ('credit_entry','credit_series'))`, operation).Scan(&changed); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	// Retry budgets belong to the names visible when the attempt ran. Retire
	// the affected budgets atomically with the publication marker, not while
	// the candidate's names remain hidden or after a new attempt can start.
	if _, err := tx.ExecContext(ctx, `DELETE FROM translation_prefill_failure
		WHERE (entity_kind,entity_id) IN (SELECT CASE entity_kind WHEN 'credit_entry' THEN 'entry' ELSE 'series' END,entity_id
			FROM source_catalog_publication_entity WHERE operation_id=? AND entity_kind IN ('credit_entry','credit_series'))`, operation); err != nil {
		return err
	}
	return notifyCreditChangeTx(ctx, tx)
}
