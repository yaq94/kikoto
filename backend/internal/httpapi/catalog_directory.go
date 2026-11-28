package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/yexca/kikoto/backend/internal/openlist"
)

// Refresh is an explicit, single-entry scan with the same budgets as catalog
// discovery. Publish only a complete playable snapshot; failures keep the old one.
func (s *Server) refreshCatalogDirectory(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requirePermission(w, r, "sources:write"); !ok {
		return
	}
	id, err := parseInt64PathValue(r, "id")
	if err != nil {
		writeAPIError(w, 400, "invalid_request", "invalid catalog id", false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), catalogAvailabilityTimeout)
	defer cancel()
	if _, err = s.refreshCatalogEntry(ctx, id); err != nil {
		if errors.Is(err, errCatalogRefreshBusy) {
			writeAPIError(w, http.StatusConflict, "catalog_busy", err.Error(), true)
			return
		}
		if errors.Is(err, errCatalogNoPlayableFiles) {
			writeAPIError(w, 502, "upstream_error", "catalog directory has no playable files", true)
			return
		}
		writeUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"catalogEntryId": id, "status": "available"})
}

// refreshCatalogEntry publishes a complete playable snapshot. A failed refresh
// keeps the previous snapshot and records the failure on the card itself.
func (s *Server) refreshCatalogEntry(ctx context.Context, id int64) (string, error) {
	return s.refreshCatalogEntryIfNeeded(ctx, id, false)
}

func (s *Server) refreshCatalogEntryIfNeeded(ctx context.Context, id int64, onlyStale bool) (string, error) {
	entry, source, err := s.loadSourceCatalogEntry(ctx, id)
	if err != nil {
		return "", err
	}
	release, err := s.acquireCatalogRefresh(ctx, source.ID)
	if err != nil {
		return "", err
	}
	defer release()
	// A queued request must observe configuration and relocation changes that
	// happened while another refresh owned the source.
	lockedSourceID := source.ID
	entry, source, err = s.loadSourceCatalogEntry(ctx, id)
	if err != nil {
		return "", err
	}
	if source.ID != lockedSourceID {
		return "", errRemoteSourceNotUsable
	}
	if onlyStale {
		// A queued reader can hold an older snapshot than a completed refresh.
		// Recheck the published observation after acquiring source ownership.
		var status, checkedAt string
		if err = s.catalogRead(ctx).QueryRowContext(ctx, `SELECT availability_status,
			COALESCE(strftime('%Y-%m-%dT%H:%M:%SZ',status_checked_at),'')
			FROM source_catalog_entry WHERE id=?`, entry.ID).Scan(&status, &checkedAt); err != nil {
			return "", err
		}
		if !catalogDirectoryNeedsCheck(status, checkedAt, time.Now()) {
			return status, nil
		}
	}
	sourceRoot := entry.SourceRoot
	if sourceRoot == "" {
		sourceRoot = entry.RootPath
	}
	ctx, err = s.catalogFiniteContext(ctx, source.ID)
	if err != nil {
		return "", err
	}
	listingID, err := s.stageCatalogFiniteListing(ctx, source, sourceRoot)
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		status := catalogFailureStatus(err)
		if errors.Is(err, openlist.ErrNotFound) {
			status = "missing"
		}
		if statusErr := s.setCatalogEntryStatus(ctx, entry.ID, status); statusErr != nil {
			return status, statusErr
		}
		return status, err
	}
	writeCtx, operation, err := s.beginCatalogPublication(ctx, source.ID, "manual:"+entry.RootPath)
	if err != nil {
		return "", err
	}
	if entry.SourceRoot != "" {
		writeCtx = context.WithValue(writeCtx, catalogFiniteSelectedEntryKey{}, entry)
	}
	err = s.applyCatalogFiniteListing(writeCtx, source, sourceRoot, listingID, operation)
	if errors.Is(err, errCatalogNoPlayableFiles) {
		if err = s.setCatalogEntryStatus(writeCtx, entry.ID, "unconfirmed_empty"); err != nil {
			return "unconfirmed_empty", err
		}
		if _, err = s.execCatalogWrite(writeCtx, `UPDATE source_catalog_listing SET state='applied' WHERE id=?`, listingID); err != nil {
			return "unconfirmed_empty", err
		}
		if err = s.cleanupCatalogFiniteTargets(writeCtx, listingID); err != nil {
			return "unconfirmed_empty", err
		}
		if err = s.commitCatalogPublication(writeCtx, operation); err != nil {
			return "unconfirmed_empty", err
		}
		return "unconfirmed_empty", errCatalogNoPlayableFiles
	}
	if err != nil {
		return "", err
	}
	if err = s.commitCatalogPublication(writeCtx, operation); err != nil {
		return "", err
	}
	return "available", nil
}

// A catalog directory identifies a source entry, not a second work. Exact work
// references retain their edition; unregistered numbered entries use existing
// aliases. Kikoeru directories are listed by the same work identity so a work
// with two sources can switch between them, and so a shared association does
// not leave one side invisible.
func (s *Server) getWorkCatalogDirectories(w http.ResponseWriter, r *http.Request) {
	id, err := s.workReadID(r)
	if err != nil {
		writeWorkReadError(w, err)
		return
	}
	if !s.requireDemoWork(w, r, id) {
		return
	}
	readCtx, done, err := s.beginCatalogRead(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	defer done()
	r = r.WithContext(readCtx)
	var code string
	if err = s.catalogRead(r.Context()).QueryRowContext(r.Context(), "SELECT primary_code FROM work WHERE id=?", id).Scan(&code); err != nil {
		writeWorkReadError(w, err)
		return
	}
	// A directory tab is an entry point to the same card as browse and playback.
	// Judge each source-backed card by its current published file set; a retained
	// missing record stays visible for its personal state. The Kikoeru presence
	// arm below has no catalog file rows and is not part of this gate.
	pendingDirectory := catalogEntryPendingSQL("entry")
	admittedDirectory := catalogEntryAdmittedSQL("entry")
	rows, err := s.catalogRead(r.Context()).QueryContext(r.Context(), `WITH family AS (
		SELECT peer.work_id FROM shared_work_identity AS own
		JOIN shared_work_identity AS peer ON peer.identity_work_id=own.identity_work_id
		WHERE own.work_id=?
		UNION SELECT ?
	)
	SELECT entry.id,COALESCE(entry.file_source_id,0),COALESCE(source.display_name,''),entry.title,entry.primary_code,COALESCE(source.enabled,0),entry.work_id,
	 CASE WHEN entry.file_source_id IS NULL THEN 'missing' ELSE entry.availability_status END,
	 -- Only a real probe or a complete republication records when the source
	 -- was checked. updated_at also moves on unrelated edits, so using it here
	 -- would show a check time that never happened.
	 COALESCE(strftime('%Y-%m-%dT%H:%M:%SZ',entry.status_checked_at),'')
	FROM source_catalog_entry AS entry LEFT JOIN file_source AS source ON source.id=entry.file_source_id
	WHERE entry.relocated_to_id IS NULL AND (source.source_type='openlist' OR entry.file_source_id IS NULL)
		AND (entry.work_id IN (SELECT work_id FROM family) OR (entry.work_id IS NULL AND entry.primary_code<>'' AND
		(entry.primary_code=? OR entry.primary_code IN (SELECT alias.primary_code FROM work_code_alias AS alias JOIN logical_work AS logical ON logical.id=alias.logical_work_id WHERE logical.canonical_work_id=?))))
		AND `+pendingDirectory+`
		AND (entry.file_source_id IS NULL OR entry.availability_status='missing' OR `+admittedDirectory+`)
	UNION ALL
	SELECT 0,presence.file_source_id,COALESCE(source.display_name,''),COALESCE(json_extract(presence.raw_json,'$.title'),''),
		COALESCE(presence.remote_code,''),COALESCE(source.enabled,0),presence.work_id,presence.availability,
		COALESCE(strftime('%Y-%m-%dT%H:%M:%SZ',presence.last_checked_at),'')
	FROM work_source_presence AS presence
	JOIN file_source AS source ON source.id=presence.file_source_id
	WHERE presence.work_id IN (SELECT work_id FROM family)
		AND presence.presence_type='source'
		AND source.source_type IN ('kikoeru_compatible','kikoeru_compatible_number178')
	ORDER BY 2,1`, id, id, code, id)
	if err != nil {
		writeError(w, err)
		return
	}
	defer func() { _ = rows.Close() }()
	// Only a viewer who may track remote sources starts an outbound check.
	// A read-only or anonymous viewer keeps the recorded result, so a GET
	// never becomes upstream work without that capability.
	viewer, viewerKnown := userFromContext(r.Context())
	canCheckTabs := viewerKnown && userHasPermission(viewer, "remote:track")
	directories := []map[string]any{}
	for rows.Next() {
		var entryID, sourceID int64
		var sourceName, title, primaryCode, checkedAt, status string
		var enabled bool
		var exactWorkID sql.NullInt64
		if err = rows.Scan(&entryID, &sourceID, &sourceName, &title, &primaryCode, &enabled, &exactWorkID, &status, &checkedAt); err != nil {
			writeError(w, err)
			return
		}
		if !enabled && sourceID != 0 {
			status = "disabled"
		}
		directoryWorkID := id
		if exactWorkID.Valid {
			directoryWorkID = exactWorkID.Int64
		}
		directoryType := "catalog"
		if entryID == 0 {
			directoryType = "remote"
		}
		if entryID > 0 && enabled && canCheckTabs && catalogDirectoryNeedsCheck(status, checkedAt, time.Now()) {
			s.enqueueCatalogDirectoryCheck(entryID)
		}
		directories = append(directories, map[string]any{"catalogEntryId": entryID, "sourceId": sourceID, "sourceName": sourceName, "title": title, "primaryCode": primaryCode, "workId": directoryWorkID, "directoryType": directoryType, "status": status, "checkedAt": checkedAt})
	}
	if err = rows.Err(); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"directories": directories})
}
