package httpapi

import (
	"context"
	"database/sql"

	"github.com/yexca/kikoto/backend/internal/catalogadmission"
)

// catalogSeriesMembersSQL is the detail projection and admission boundary for
// published, relocated and retained missing members of a shared series.
func catalogSeriesMembersSQL() string {
	return catalogadmission.SeriesMembersSQL(false)
}

// requireCatalogSeriesReadable protects review and translation with the same
// visible membership as the detail route. Personal imports restore episodes
// through their parent work without creating source membership or media.
func requireCatalogSeriesReadable(ctx context.Context, q catalogEntryQueryer, id int64) error {
	q = publishedCatalogRows{q}
	var readable bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(`+catalogadmission.SeriesMemberExistsSQL(false)+`) OR EXISTS(
  SELECT 1 FROM catalog_series s JOIN work child ON child.parent_work_id=s.work_id WHERE s.id=?)`, id, id).Scan(&readable)
	if err != nil {
		return err
	}
	if !readable {
		return sql.ErrNoRows
	}
	return nil
}
