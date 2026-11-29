package translation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yexca/kikoto/backend/internal/catalogadmission"
	"github.com/yexca/kikoto/backend/internal/dlsite"
)

type CreditQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Sidecar metadata is shared with the release reader. Protection reads only the
// explicit credit fields; revision, digest, title and timestamps are not names.
type CreditSidecar struct {
	RelativePath string   `json:"relativePath"`
	Size         int64    `json:"size"`
	ModifiedAt   string   `json:"modifiedAt,omitempty"`
	Digest       string   `json:"digest,omitempty"`
	VoiceActors  []string `json:"voiceActors"`
	Circles      []string `json:"circles"`
	Title        string   `json:"title,omitempty"`
	FetchedAt    string   `json:"fetchedAt"`
}

type CreditSidecars struct {
	Sidecars []CreditSidecar `json:"sidecars"`
}

type ManualCircleCredit struct {
	Name       string `json:"name"`
	ExternalID string `json:"externalId"`
}

type ManualPersonCredit struct {
	Name     string `json:"name"`
	PersonID int64  `json:"personId"`
}

// LoadCreditNames reads the published protection set, never a remote service.
// Every reader and write guard uses this resolver, including explicit prose
// credits, manual precedence and DLsite's public Creators decoder.
func LoadCreditNames(ctx context.Context, db CreditQuerier, kind string, id int64) ([]string, error) {
	return loadCreditNames(ctx, db, kind, id, true)
}

func loadCreditNames(ctx context.Context, db CreditQuerier, kind string, id int64, published bool) ([]string, error) {
	switch kind {
	case "work":
		return loadWorkCreditNames(ctx, db, id)
	case "entry":
		names, _, err := loadEntryCreditNames(ctx, db, id, published)
		return names, err
	case "series":
		return loadSeriesCreditNames(ctx, db, id, published)
	default:
		return nil, fmt.Errorf("unknown credit entity kind %q", kind)
	}
}

// An unlinked entry's entire name evidence is in this one published row.
// Keeping its exact input lets language tasks revalidate without repeatedly
// transferring and decoding the same sidecar. A linked entry also depends on
// live work metadata and therefore uses the complete resolver on every guard.
type entryCreditEvidence struct {
	title, sidecar string
}

func loadEntryCreditNames(ctx context.Context, db CreditQuerier, id int64, published bool) ([]string, *entryCreditEvidence, error) {
	table := "source_catalog_entry"
	if published {
		table = "published_" + table
	}
	var title, sidecar string
	var workID sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT title,work_id,sidecar_json FROM `+table+` WHERE id=?`, id).Scan(&title, &workID, &sidecar); err != nil {
		return nil, nil, err
	}
	names := ProtectedNames(nil, title)
	if workID.Valid {
		workNames, err := loadWorkCreditNames(ctx, db, workID.Int64)
		if err != nil {
			return nil, nil, err
		}
		return ProtectedNames(append(names, workNames...)), nil, nil
	}
	var cache CreditSidecars
	if sidecar != "" {
		if err := json.Unmarshal([]byte(sidecar), &cache); err != nil {
			return nil, nil, fmt.Errorf("decode catalog credit evidence: %w", err)
		}
	}
	for _, item := range cache.Sidecars {
		names = append(names, item.Circles...)
		names = append(names, item.VoiceActors...)
	}
	return ProtectedNames(names), &entryCreditEvidence{title: title, sidecar: sidecar}, nil
}

func loadWorkCreditNames(ctx context.Context, db CreditQuerier, id int64) ([]string, error) {
	var title, description, circle, snapshot string
	err := db.QueryRowContext(ctx, `SELECT w.title,w.description,
		COALESCE((SELECT display_name FROM work_primary_circle WHERE work_id=w.id),''),
		COALESCE((SELECT m.snapshot_json FROM metadata_snapshot m JOIN metadata_provider p ON p.id=m.provider_id
		 WHERE m.work_id=w.id AND p.code='dlsite' ORDER BY m.fetched_at DESC,m.id DESC LIMIT 1),'')
		FROM work w WHERE w.id=?`, id).Scan(&title, &description, &circle, &snapshot)
	if err != nil {
		return nil, err
	}
	evidence, err := decodeWorkCreditEvidence(title, description, circle, snapshot)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT field_name,value_json FROM work_manual_override
		WHERE work_id=? AND field_name IN ('circle','voice_actors','title','description')`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var field, raw string
		if err = rows.Scan(&field, &raw); err != nil {
			break
		}
		if err = evidence.applyManual(field, raw); err != nil {
			break
		}
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("decode manual credit evidence: %w", err)
	}
	if len(evidence.manualActors) == 0 {
		rows, err = db.QueryContext(ctx, `SELECT p.display_name FROM work_credit c JOIN person p ON p.id=c.person_id
			WHERE c.work_id=? AND c.role='voice_actor'`, id)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if err = rows.Scan(&name); err != nil {
				break
			}
			evidence.actors = append(evidence.actors, name)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return evidence.names(), nil
}

type workCreditEvidence struct {
	circle       string
	actors       []string
	manualActors []ManualPersonCredit
	texts        []string
}

func decodeWorkCreditEvidence(title, description, circle, snapshot string) (*workCreditEvidence, error) {
	evidence := &workCreditEvidence{circle: circle, texts: []string{title, description}}
	if snapshot == "" {
		return evidence, nil
	}
	var envelope struct {
		Product json.RawMessage `json:"product"`
	}
	if err := json.Unmarshal([]byte(snapshot), &envelope); err != nil {
		return nil, fmt.Errorf("decode work credit snapshot: %w", err)
	}
	raw := []byte(snapshot)
	if len(envelope.Product) > 0 {
		raw = envelope.Product
	}
	var product dlsite.Product
	// The public decoder validates the complete product itself. Calling it
	// directly avoids an additional full JSON validation before its unmarshal.
	if err := product.UnmarshalJSON(raw); err != nil {
		return nil, fmt.Errorf("decode work credit product: %w", err)
	}
	if evidence.circle == "" {
		evidence.circle = product.MakerName
	}
	for _, actor := range product.Creators["voice_by"] {
		evidence.actors = append(evidence.actors, actor.Name)
	}
	return evidence, nil
}

func (e *workCreditEvidence) applyManual(field, raw string) error {
	switch field {
	case "circle":
		var value ManualCircleCredit
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return err
		}
		if strings.TrimSpace(value.Name) != "" {
			e.circle = value.Name
		}
	case "voice_actors":
		return json.Unmarshal([]byte(raw), &e.manualActors)
	case "title", "description":
		var value string
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return err
		}
		e.texts = append(e.texts, value)
	}
	return nil
}

func (e *workCreditEvidence) names() []string {
	actors := e.actors
	if len(e.manualActors) > 0 {
		actors = make([]string, 0, len(e.manualActors))
		for _, actor := range e.manualActors {
			actors = append(actors, actor.Name)
		}
	}
	return ProtectedNames(append([]string{e.circle}, actors...), e.texts...)
}

func loadSeriesCreditNames(ctx context.Context, db CreditQuerier, id int64, published bool) ([]string, error) {
	if pool, ok := db.(*sql.DB); ok {
		tx, err := pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		return loadSeriesCreditNames(ctx, tx, id, published)
	}
	// A caller-held transaction also covers write guards. With no preparing
	// publication, its snapshot proves that the published and live rows agree.
	// This decision is never retained across resolver calls or writer locks.
	// StmtContext is the database/sql transaction capability, including wrappers
	// embedding *sql.Tx; a pool or connection does not provide it.
	if _, held := db.(interface {
		StmtContext(context.Context, *sql.Stmt) *sql.Stmt
	}); held && published {
		var preparing bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM source_catalog_publication WHERE state='preparing')`).Scan(&preparing); err != nil {
			return nil, err
		}
		published = preparing
	}
	series := "catalog_series"
	entries := "source_catalog_entry"
	if published {
		series = "published_" + series
		entries = "published_" + entries
	}
	var title string
	var workID sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT title,work_id FROM `+series+` WHERE id=?`, id).Scan(&title, &workID); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, catalogadmission.SeriesMemberIDsSQL(published), id)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var entryID int64
		if err = rows.Scan(&entryID); err != nil {
			break
		}
		ids = append(ids, entryID)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	names := ProtectedNames(nil, title)
	workSet := map[int64]struct{}{}
	for start := 0; start < len(ids); start += creditNamesBatchSize {
		batch := ids[start:min(start+creditNamesBatchSize, len(ids))]
		in, args := creditBatchParameters(batch)
		found := 0
		err := forCreditRows(ctx, db, `SELECT title,work_id,CASE WHEN work_id IS NULL THEN sidecar_json ELSE '' END FROM `+entries+` WHERE id IN (`+in+`)`, args, func(rows *sql.Rows) error {
			var title, sidecar string
			var memberWorkID sql.NullInt64
			if err := rows.Scan(&title, &memberWorkID, &sidecar); err != nil {
				return err
			}
			found++
			names = append(names, ProtectedNames(nil, title)...)
			if memberWorkID.Valid {
				workSet[memberWorkID.Int64] = struct{}{}
				return nil
			}
			var cache CreditSidecars
			if sidecar != "" {
				if err := json.Unmarshal([]byte(sidecar), &cache); err != nil {
					return fmt.Errorf("decode catalog credit evidence: %w", err)
				}
			}
			for _, item := range cache.Sidecars {
				names = append(names, item.Circles...)
				names = append(names, item.VoiceActors...)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if found != len(batch) {
			return nil, sql.ErrNoRows
		}
	}
	if workID.Valid {
		workSet[workID.Int64] = struct{}{}
		err := forCreditRows(ctx, db, `SELECT id FROM work WHERE parent_work_id=?`, []any{workID.Int64}, func(rows *sql.Rows) error {
			var childID int64
			if err := rows.Scan(&childID); err != nil {
				return err
			}
			workSet[childID] = struct{}{}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	workIDs := make([]int64, 0, len(workSet))
	for id := range workSet {
		workIDs = append(workIDs, id)
	}
	slices.Sort(workIDs)
	for start := 0; start < len(workIDs); start += creditNamesBatchSize {
		batch := workIDs[start:min(start+creditNamesBatchSize, len(workIDs))]
		workNames, err := loadWorkCreditBatch(ctx, db, batch)
		if err != nil {
			return nil, err
		}
		names = append(names, workNames...)
	}
	return ProtectedNames(names), nil
}

// Each query and its decoded evidence cover at most this many unique ids.
const creditNamesBatchSize = 200

func creditBatchParameters(ids []int64) (string, []any) {
	args := make([]any, len(ids))
	for index, id := range ids {
		args[index] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}

func forCreditRows(ctx context.Context, db CreditQuerier, query string, args []any, visit func(*sql.Rows) error) (err error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func loadWorkCreditBatch(ctx context.Context, db CreditQuerier, ids []int64) ([]string, error) {
	in, args := creditBatchParameters(ids)
	// Filter the windowed circle projection before correlating it with works.
	// A correlated work_id alone materializes the entire library for each batch.
	circles := make(map[int64]string, len(ids))
	err := forCreditRows(ctx, db, `SELECT work_id,display_name FROM work_primary_circle WHERE work_id IN (`+in+`)`, args, func(rows *sql.Rows) error {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		circles[id] = name
		return nil
	})
	if err != nil {
		return nil, err
	}
	works := make(map[int64]*workCreditEvidence, len(ids))
	// Editions can retain identical provider payloads. Reuse only an exactly
	// equal, fully decoded snapshot within this bounded batch. Work projections
	// and overrides remain independent, and every guard reads current rows.
	snapshots := make(map[string]*workCreditEvidence, len(ids))
	err = forCreditRows(ctx, db, `SELECT w.id,w.title,w.description,
		COALESCE((SELECT m.snapshot_json FROM metadata_snapshot m JOIN metadata_provider p ON p.id=m.provider_id
		 WHERE m.work_id=w.id AND p.code='dlsite' ORDER BY m.fetched_at DESC,m.id DESC LIMIT 1),'')
		FROM work w WHERE w.id IN (`+in+`)`, args, func(rows *sql.Rows) error {
		var id int64
		var title, description, snapshot string
		if err := rows.Scan(&id, &title, &description, &snapshot); err != nil {
			return err
		}
		provider, ok := snapshots[snapshot]
		if !ok {
			var err error
			provider, err = decodeWorkCreditEvidence("", "", "", snapshot)
			if err != nil {
				return err
			}
			snapshots[snapshot] = provider
		}
		circle := circles[id]
		if circle == "" {
			circle = provider.circle
		}
		works[id] = &workCreditEvidence{circle: circle, actors: slices.Clone(provider.actors), texts: []string{title, description}}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(works) != len(ids) {
		return nil, sql.ErrNoRows
	}
	err = forCreditRows(ctx, db, `SELECT work_id,field_name,value_json FROM work_manual_override
		WHERE work_id IN (`+in+`) AND field_name IN ('circle','voice_actors','title','description')`, args, func(rows *sql.Rows) error {
		var id int64
		var field, raw string
		if err := rows.Scan(&id, &field, &raw); err != nil {
			return fmt.Errorf("decode manual credit evidence: %w", err)
		}
		if err := works[id].applyManual(field, raw); err != nil {
			return fmt.Errorf("decode manual credit evidence: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var actorIDs []int64
	for _, id := range ids {
		if len(works[id].manualActors) == 0 {
			actorIDs = append(actorIDs, id)
		}
	}
	if len(actorIDs) > 0 {
		in, args := creditBatchParameters(actorIDs)
		err = forCreditRows(ctx, db, `SELECT c.work_id,p.display_name FROM work_credit c JOIN person p ON p.id=c.person_id
			WHERE c.work_id IN (`+in+`) AND c.role='voice_actor'`, args, func(rows *sql.Rows) error {
			var id int64
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				return err
			}
			works[id].actors = append(works[id].actors, name)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var names []string
	for _, id := range ids {
		names = append(names, works[id].names()...)
	}
	return names, nil
}
