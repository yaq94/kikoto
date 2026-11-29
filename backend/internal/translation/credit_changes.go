package translation

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

type creditEntity struct {
	kind string
	id   int64
}

// WatchWorkCreditsTx captures only the named families and their dependent
// cards. Finish compares the same published names that field readers protect.
func WatchWorkCreditsTx(ctx context.Context, tx *sql.Tx, workIDs ...int64) (func() error, error) {
	ids := slices.Clone(workIDs)
	for _, id := range workIDs {
		siblings, err := creditIDs(ctx, tx, `SELECT work_id FROM work_edition WHERE logical_work_id IN
		 (SELECT logical_work_id FROM work_edition WHERE work_id=? UNION SELECT id FROM logical_work WHERE canonical_work_id=?)`, id, id)
		if err != nil {
			return nil, err
		}
		ids = append(ids, siblings...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var entities []creditEntity
	for _, id := range ids {
		entities = append(entities, creditEntity{"work", id})
		parentSeries, err := creditIDs(ctx, tx, `SELECT id FROM catalog_series WHERE work_id=? OR work_id=(SELECT parent_work_id FROM work WHERE id=?)`, id, id)
		if err != nil {
			return nil, err
		}
		for _, seriesID := range parentSeries {
			entities = append(entities, creditEntity{"series", seriesID})
		}
		entries, err := creditIDs(ctx, tx, `SELECT id FROM source_catalog_entry WHERE work_id=?`, id)
		if err != nil {
			return nil, err
		}
		for _, entryID := range entries {
			entities = append(entities, creditEntity{"entry", entryID})
			series, err := creditIDs(ctx, tx, `SELECT series_id FROM catalog_series_member WHERE catalog_entry_id=?`, entryID)
			if err != nil {
				return nil, err
			}
			for _, seriesID := range series {
				entities = append(entities, creditEntity{"series", seriesID})
			}
		}
	}
	return watchCreditEntitiesTx(ctx, tx, entities)
}

func WatchEntryCreditsTx(ctx context.Context, tx *sql.Tx, entryIDs ...int64) (func() error, error) {
	var entities []creditEntity
	for _, id := range entryIDs {
		entities = append(entities, creditEntity{"entry", id})
		series, err := creditIDs(ctx, tx, `SELECT series_id FROM catalog_series_member WHERE catalog_entry_id=?`, id)
		if err != nil {
			return nil, err
		}
		for _, seriesID := range series {
			entities = append(entities, creditEntity{"series", seriesID})
		}
	}
	return watchCreditEntitiesTx(ctx, tx, entities)
}

func WatchSeriesCreditsTx(ctx context.Context, tx *sql.Tx, seriesIDs ...int64) (func() error, error) {
	entities := make([]creditEntity, 0, len(seriesIDs))
	for _, id := range seriesIDs {
		entities = append(entities, creditEntity{"series", id})
	}
	return watchCreditEntitiesTx(ctx, tx, entities)
}

func watchCreditEntitiesTx(ctx context.Context, tx *sql.Tx, entities []creditEntity) (func() error, error) {
	for _, entity := range slices.Clone(entities) {
		if entity.kind == "series" {
			peers, err := creditIDs(ctx, tx, `SELECT related.id FROM catalog_series selected JOIN catalog_series related
				ON related.work_id IN (SELECT peer.work_id FROM shared_work_identity own JOIN shared_work_identity peer
				ON peer.identity_work_id=own.identity_work_id WHERE own.work_id=selected.work_id) WHERE selected.id=?`, entity.id)
			if err != nil {
				return nil, err
			}
			for _, id := range peers {
				entities = append(entities, creditEntity{"series", id})
			}
		}
	}
	before := map[creditEntity][]string{}
	for _, entity := range entities {
		if _, exists := before[entity]; exists {
			continue
		}
		names, err := publishedCreditNamesTx(ctx, tx, entity)
		if err != nil {
			return nil, err
		}
		before[entity] = names
	}
	return func() error {
		changed := false
		for entity, previous := range before {
			names, err := publishedCreditNamesTx(ctx, tx, entity)
			if err != nil {
				return err
			}
			if slices.Equal(previous, names) {
				continue
			}
			if err := deleteCreditModelRowsTx(ctx, tx, entity.kind, entity.id); err != nil {
				return err
			}
			changed = true
		}
		if changed {
			return notifyCreditChangeTx(ctx, tx)
		}
		return nil
	}, nil
}

func publishedCreditNamesTx(ctx context.Context, tx *sql.Tx, entity creditEntity) (names []string, err error) {
	var writer int64
	if err = tx.QueryRowContext(ctx, `SELECT operation_id FROM source_catalog_publication_writer WHERE id=1`).Scan(&writer); err != nil {
		return nil, err
	}
	if writer == 0 {
		return creditNamesOrAbsent(ctx, tx, entity)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE source_catalog_publication_writer SET operation_id=0 WHERE id=1`); err != nil {
		return nil, err
	}
	defer func() {
		_, restoreErr := tx.ExecContext(ctx, `UPDATE source_catalog_publication_writer SET operation_id=? WHERE id=1`, writer)
		err = errors.Join(err, restoreErr)
	}()
	return creditNamesOrAbsent(ctx, tx, entity)
}

// Absence is meaningful only to a mutation watch: creation and retirement can
// change a protection set. A public field read never turns absence into success.
func creditNamesOrAbsent(ctx context.Context, db CreditQuerier, entity creditEntity) ([]string, error) {
	names, err := LoadCreditNames(ctx, db, entity.kind, entity.id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return names, err
}

func creditIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	return ids, err
}

func watchRelatedCreditsTx(ctx context.Context, tx *sql.Tx, query string, id int64) (func() error, error) {
	ids, err := creditIDs(ctx, tx, query, id)
	if err != nil {
		return nil, err
	}
	return WatchWorkCreditsTx(ctx, tx, ids...)
}

func WatchPersonCreditsTx(ctx context.Context, tx *sql.Tx, id int64) (func() error, error) {
	return watchRelatedCreditsTx(ctx, tx, `SELECT DISTINCT work_id FROM work_credit WHERE person_id=? AND role='voice_actor'`, id)
}

func WatchPartyCreditsTx(ctx context.Context, tx *sql.Tx, id int64) (func() error, error) {
	return watchRelatedCreditsTx(ctx, tx, `SELECT DISTINCT work_id FROM work_party WHERE party_id=?`, id)
}

// Name changes are not upstream failures and must not spend a model retry.
func CreditsChanged(err error) bool {
	var public *Error
	return errors.As(err, &public) && public.Code == "translation_content_changed"
}
