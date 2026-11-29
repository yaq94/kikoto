package httpapi

import (
	"context"
	"database/sql"
	"errors"

	"github.com/yexca/kikoto/backend/internal/translation"
)

func prepareCatalogCreditKey(ctx context.Context, tx *sql.Tx, operation int64, kind string, id int64) (bool, error) {
	changed, err := translation.PublicationCreditsChangedTx(ctx, tx, operation, kind, id)
	if err != nil {
		return false, err
	}
	if changed {
		_, err = tx.ExecContext(ctx, `INSERT INTO source_catalog_publication_entity(operation_id,entity_kind,entity_id,translation_prepared,media_prepared)
			VALUES(?,?,?,1,1) ON CONFLICT DO UPDATE SET translation_prepared=1,media_prepared=1`, operation, "credit_"+kind, id)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM source_catalog_publication_entity WHERE operation_id=? AND entity_kind=? AND entity_id=?`, operation, "credit_"+kind, id)
	}
	return changed, err
}

func prepareEmptyCatalogCreditKeys(ctx context.Context, tx *sql.Tx, operation int64) error {
	rows, err := tx.QueryContext(ctx, `WITH next AS MATERIALIZED (
		SELECT entity_kind,entity_id,after_translation_id FROM source_catalog_publication_entity
		INDEXED BY source_catalog_publication_entity_translation_pending
		WHERE operation_id=? AND translation_prepared=0 ORDER BY entity_kind,entity_id LIMIT 64)
		SELECT entity_kind,entity_id FROM next n WHERE NOT EXISTS(SELECT 1 FROM content_translation
		WHERE entity_kind=n.entity_kind AND entity_id=n.entity_id AND id>n.after_translation_id)`, operation)
	if err != nil {
		return err
	}
	type key struct {
		kind string
		id   int64
	}
	var keys []key
	for rows.Next() {
		var k key
		if err = rows.Scan(&k.kind, &k.id); err != nil {
			break
		}
		keys = append(keys, k)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, k := range keys {
		if _, err = prepareCatalogCreditKey(ctx, tx, operation, k.kind, k.id); err != nil {
			return err
		}
	}
	return nil
}

// Series media cursors walk shared credit peers before translation preparation.
// Media locations use only entry keys. Source and late-row inserts reset both
// cursors and preparation flags, so a changed member revisits its peers.
func prepareCatalogPublicationCreditPeersTx(ctx context.Context, tx *sql.Tx, operation int64) (bool, error) {
	result, err := tx.ExecContext(ctx, `WITH next AS MATERIALIZED (
		SELECT entity_id FROM source_catalog_publication_entity
		INDEXED BY source_catalog_publication_entity_media_pending
		WHERE operation_id=?1 AND entity_kind='series' AND media_prepared=0 ORDER BY entity_id LIMIT 64)
		UPDATE source_catalog_publication_entity SET media_prepared=1
		WHERE operation_id=?1 AND entity_kind='series' AND entity_id IN (
			SELECT n.entity_id FROM next n LEFT JOIN catalog_series selected ON selected.id=n.entity_id
			LEFT JOIN shared_identity_member own ON own.work_id=selected.work_id
			WHERE selected.work_id IS NULL OR (COALESCE(own.identity_work_id,selected.work_id)=selected.work_id
				AND NOT EXISTS(SELECT 1 FROM shared_identity_member peer INDEXED BY shared_identity_group
					WHERE peer.identity_work_id=selected.work_id AND peer.work_id<>selected.work_id)))`, operation)
	if err != nil {
		return false, err
	}
	if count, err := result.RowsAffected(); err != nil || count > 0 {
		return count > 0, err
	}
	var seriesID, after int64
	err = tx.QueryRowContext(ctx, `SELECT entity_id,after_location_id FROM source_catalog_publication_entity
		INDEXED BY source_catalog_publication_entity_media_pending
		WHERE operation_id=? AND entity_kind='series' AND media_prepared=0 ORDER BY entity_id LIMIT 1`, operation).Scan(&seriesID, &after)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var workID, identityID int64
	if err = tx.QueryRowContext(ctx, `SELECT selected.work_id,identity.identity_work_id FROM catalog_series selected
		JOIN shared_work_identity identity ON identity.work_id=selected.work_id WHERE selected.id=?`, seriesID).Scan(&workID, &identityID); err != nil {
		return false, err
	}
	complete := false
	// At most 63 peer keys plus this root cursor are written. Each next-work
	// lookup seeks the group index; catalog_series.work_id is a unique lookup.
	for steps := 0; steps < 63; steps++ {
		peer, err := nextCatalogPublicationCreditPeerWork(ctx, tx, identityID, after)
		if err != nil {
			return false, err
		}
		if peer == 0 {
			complete = true
			break
		}
		after = peer
		if peer == workID {
			continue
		}
		var peerSeries int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM catalog_series WHERE work_id=?`, peer).Scan(&peerSeries)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO source_catalog_publication_entity(operation_id,entity_kind,entity_id,media_prepared)
			VALUES(?,'series',?,1) ON CONFLICT DO UPDATE SET translation_prepared=0,media_prepared=1`, operation, peerSeries); err != nil {
			return false, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE source_catalog_publication_entity SET after_location_id=?,media_prepared=?
		WHERE operation_id=? AND entity_kind='series' AND entity_id=?`, after, complete, operation, seriesID)
	return true, err
}

func nextCatalogPublicationCreditPeerWork(ctx context.Context, tx *sql.Tx, identityID, after int64) (int64, error) {
	var next sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT min(work_id) FROM (
		SELECT ? AS work_id WHERE ?>?
		UNION ALL SELECT work_id FROM (SELECT work_id FROM shared_identity_member INDEXED BY shared_identity_group
			WHERE identity_work_id=? AND work_id>? ORDER BY work_id LIMIT 1))`, identityID, identityID, after, identityID, after).Scan(&next)
	return next.Int64, err
}

func (s *Server) cleanupPublishedCreditModels(ctx context.Context) error {
	for {
		tx, release, err := beginTxWithDatabaseBusyRetry(ctx, s.db)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT credit.operation_id,credit.entity_id FROM source_catalog_publication operation
			CROSS JOIN source_catalog_publication_entity credit
			WHERE operation.state='committed' AND credit.operation_id=operation.id AND credit.entity_kind='credit_model' LIMIT 64`)
		if err != nil {
			release()
			return err
		}
		type row struct{ operation, id int64 }
		var pending []row
		for rows.Next() {
			var r row
			if err = rows.Scan(&r.operation, &r.id); err != nil {
				break
			}
			pending = append(pending, r)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		for _, r := range pending {
			if err != nil {
				break
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM content_translation WHERE id=? AND origin='model'`, r.id)
			if err == nil {
				_, err = tx.ExecContext(ctx, `DELETE FROM source_catalog_publication_entity WHERE operation_id=? AND entity_kind='credit_model' AND entity_id=?`, r.operation, r.id)
			}
		}
		if err == nil {
			err = tx.Commit()
		}
		release()
		if err != nil {
			return err
		}
		if len(pending) < 64 {
			return nil
		}
		if err = pauseCatalogWriter(ctx); err != nil {
			return err
		}
	}
}
