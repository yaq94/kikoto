package catalogadmission

import (
	"fmt"
	"strings"
)

func PendingSQL(alias string) string {
	return fmt.Sprintf(`NOT EXISTS(
		SELECT 1 FROM source_catalog_episode_pending pending
		WHERE pending.catalog_entry_id=%[1]s.id AND NOT EXISTS(
			SELECT 1 FROM source_catalog_episode_publication publication
			WHERE publication.source_id=pending.source_id AND publication.parent_root=pending.parent_root
			AND publication.state='published'))`, alias)
}

func AdmittedSQL(alias string) string {
	return fmt.Sprintf(`(
		%[2]s AND COALESCE(
			(SELECT admission.audio>0 AND admission.files<=%[3]d
				AND NOT (admission.non_audio>%[4]d AND admission.audio<%[5]d)
			 FROM source_catalog_entry_admission admission
			 WHERE admission.catalog_entry_id=%[1]s.id AND admission.generation=%[1]s.last_seen_generation),
			(SELECT live.audio>0 AND live.files<=%[3]d
				AND NOT (live.non_audio>%[4]d AND live.audio<%[5]d)
			 FROM (SELECT
				(SELECT count(*) FROM (SELECT 1 FROM source_catalog_file af
					WHERE af.catalog_entry_id=%[1]s.id AND af.kind<>'folder'
					AND af.observed_generation=%[1]s.last_seen_generation LIMIT %[6]d)) AS files,
				(SELECT count(*) FROM (SELECT 1 FROM source_catalog_file aaf
					WHERE aaf.catalog_entry_id=%[1]s.id AND aaf.kind='audio'
					AND aaf.observed_generation=%[1]s.last_seen_generation LIMIT %[5]d)) AS audio,
				(SELECT count(*) FROM (SELECT 1 FROM source_catalog_file anf
					WHERE anf.catalog_entry_id=%[1]s.id AND anf.kind<>'audio' AND anf.kind<>'folder'
					AND anf.observed_generation=%[1]s.last_seen_generation LIMIT %[7]d)) AS non_audio) AS live)))`,
		alias, PendingSQL(alias), ProbeFiles, ProbeNonAudio, ProbeAudio, ProbeFiles+1, ProbeNonAudio+1)
}

// SeriesMembersSQL is the shared detail, admission and translation projection.
// Only admitted, relocated or retained missing members of a shared series enter
// it. The publication parameter selects the same rows for read and write guards.
func SeriesMembersSQL(published bool) string {
	return seriesMembersSQL(published, false, false)
}

// SeriesMemberIDsSQL applies the same admission and identity ranking without
// sorting or carrying display fields through the window for name resolution.
func SeriesMemberIDsSQL(published bool) string {
	return seriesMembersSQL(published, true, false)
}

// SeriesMemberExistsSQL tests admission before identity deduplication, which
// cannot change whether at least one member exists.
func SeriesMemberExistsSQL(published bool) string {
	return seriesMembersSQL(published, true, true)
}

func seriesMembersSQL(published, idsOnly, existenceOnly bool) string {
	display := `COALESCE(NULLIF(successor.title,''),e.title) AS title,
			COALESCE(NULLIF(successor.file_source_id,0),NULLIF(e.file_source_id,0),0) AS source_id,
			COALESCE(successor_fs.display_name,fs.display_name,'') AS display_name,
			COALESCE(successor.primary_code,e.primary_code) AS primary_code,
			COALESCE(successor.work_id,e.work_id) AS work_id,
			COALESCE(successor.availability_status,e.availability_status) AS status,m.position,`
	displayJoins := `LEFT JOIN file_source fs ON fs.id=e.file_source_id
			LEFT JOIN file_source successor_fs ON successor_fs.id=successor.file_source_id`
	result := `id,title,source_id,display_name,primary_code,work_id,status,position FROM grouped WHERE identity_rank=1 ORDER BY position,id`
	if idsOnly {
		display, displayJoins = "", ""
		result = `id FROM grouped WHERE identity_rank=1`
	}
	identityJoin := `LEFT JOIN shared_identity_member identity ON identity.work_id=COALESCE(successor.work_id,e.work_id)`
	if existenceOnly {
		identityJoin = ""
	}
	from := `FROM catalog_series_member m JOIN source_catalog_entry e ON e.id=m.catalog_entry_id
		LEFT JOIN source_catalog_entry successor ON successor.id=e.relocated_to_id
			` + displayJoins + `
		` + identityJoin + `
		WHERE ((e.relocated_to_id IS NULL AND e.file_source_id IS NOT NULL)
			OR (e.relocated_to_id IS NOT NULL AND successor.file_source_id IS NOT NULL))
		AND ` + PendingSQL("e") + ` AND (
			(e.relocated_to_id IS NULL AND (e.availability_status='missing' OR ` + AdmittedSQL("e") + `))
			OR (e.relocated_to_id IS NOT NULL AND (COALESCE(successor.availability_status,'')='missing'
				OR (` + PendingSQL("successor") + ` AND ` + AdmittedSQL("successor") + `))))
		AND m.series_id IN (SELECT related.id FROM catalog_series selected JOIN catalog_series related
			ON related.id=selected.id OR related.work_id IN (SELECT peer.work_id FROM shared_work_identity own
			JOIN shared_work_identity peer ON peer.identity_work_id=own.identity_work_id WHERE own.work_id=selected.work_id)
			WHERE selected.id=?)`
	query := `WITH grouped AS (
		SELECT COALESCE(successor.id,e.id) AS id,
			` + display + `
			ROW_NUMBER() OVER(PARTITION BY COALESCE(identity.identity_work_id,successor.work_id,e.work_id,-e.id)
				ORDER BY CASE WHEN COALESCE(successor.availability_status,e.availability_status)='available' THEN 0 ELSE 1 END,m.position,e.id) AS identity_rank
		` + from + `) SELECT ` + result
	if existenceOnly {
		query = `SELECT 1 ` + from
	}
	if published {
		query = strings.NewReplacer(
			"source_catalog_episode_publication", "published_source_catalog_episode_publication",
			"source_catalog_episode_pending", "published_source_catalog_episode_pending",
			"source_catalog_entry_admission", "published_source_catalog_entry_admission",
			"source_catalog_entry", "published_source_catalog_entry",
			"source_catalog_file", "published_source_catalog_file",
			"catalog_series_member", "published_catalog_series_member",
			"catalog_series", "published_catalog_series").Replace(query)
	}
	return query
}
