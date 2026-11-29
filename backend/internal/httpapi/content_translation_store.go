package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/yexca/kikoto/backend/internal/library"
	"github.com/yexca/kikoto/backend/internal/translation"
	"modernc.org/sqlite"
)

// contentTranslationRow is one durable translation of a card field.
//
// The table is corpus, not a cache: a row is identified by the hash of the
// source text and of everything that shaped the model output, so a changed
// source or template produces another row instead of overwriting history.
type contentTranslationRow struct {
	ID              int64
	CacheKey        string
	EntityKind      string
	EntityID        int64
	EntityKey       string
	Field           string
	Language        string
	SourceText      string
	TranslatedText  string
	Origin          string
	ConfigKey       string
	Model           string
	TemplateVersion string
}

const (
	contentTranslationLookupChunk   = 500
	contentTranslationStored        = "stored"
	contentTranslationPausedLowDisk = "paused_low_disk"
)

var errTranslationCachePaused = errors.New("translation cache paused: low disk space")

// translationSourceHashFunction is the deterministic SQLite function used by
// corpus coverage and prefill queries. Persisted failure rows are keyed by the
// same hash, so a changed source text never inherits an old retry budget.
const translationSourceHashFunction = "kikoto_translation_source_hash"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(translationSourceHashFunction, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if len(args) != 1 {
			return "", nil
		}
		text, _ := args[0].(string)
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:]), nil
	})
}

// translationSourceHash is the Go equivalent of the SQL function above.
func translationSourceHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// contentTranslationCacheKey hashes every input that changes the stored text.
// The field order is fixed: changing it would orphan every existing row.
func contentTranslationCacheKey(entityKind string, entityID int64, entityKey, field, language, sourceText, origin, model, baseURL, templateVersion string, disableThinking bool) string {
	payload := strings.Join([]string{
		entityKind,
		strconv.FormatInt(entityID, 10),
		entityKey,
		field,
		language,
		sourceText,
		origin,
		model,
		baseURL,
		templateVersion,
		strconv.FormatBool(disableThinking),
	}, "|")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// lookupContentTranslations reads exact matches in chunks so a batch request
// never builds a statement with thousands of bind parameters.
func (s *Server) lookupContentTranslations(ctx context.Context, keys []string) (map[string]contentTranslationRow, error) {
	found := make(map[string]contentTranslationRow, len(keys))
	if len(keys) == 0 {
		return found, nil
	}
	seen := make(map[string]struct{}, len(keys))
	unique := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, key)
	}
	for start := 0; start < len(unique); start += contentTranslationLookupChunk {
		end := start + contentTranslationLookupChunk
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk))
		for _, key := range chunk {
			args = append(args, key)
		}
		rows, err := s.db.QueryContext(ctx, `
				SELECT id, cache_key, entity_kind, entity_id, entity_key, field, language,
				       source_text, translated_text, origin, config_key, model, template_version
			FROM content_translation
				WHERE cache_key IN (`+placeholders+`) AND NOT `+translation.CommittedCreditModelSQL("content_translation"), args...)
		if err != nil {
			return nil, fmt.Errorf("lookup content translations: %w", err)
		}
		for rows.Next() {
			var row contentTranslationRow
			if err := rows.Scan(&row.ID, &row.CacheKey, &row.EntityKind, &row.EntityID, &row.EntityKey,
				&row.Field, &row.Language, &row.SourceText, &row.TranslatedText,
				&row.Origin, &row.ConfigKey, &row.Model, &row.TemplateVersion); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan content translation: %w", err)
			}
			found[row.CacheKey] = row
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lookup content translations: %w", err)
		}
		rows.Close()
	}
	return found, nil
}

// saveContentTranslations upserts rows by cache key. Re-saving the same key
// keeps one row and refreshes the text and the model metadata. The returned
// status distinguishes a durable write from a low-disk skip so callers do not
// report an uncached result as stored.
func (s *Server) saveContentTranslations(ctx context.Context, rows []contentTranslationRow) (string, error) {
	if len(rows) == 0 {
		return contentTranslationStored, nil
	}
	cfg, cfgErr := translation.NewStore(s.db).Load(ctx)
	// A low-disk pause stops new cache rows. The caller still returns the
	// translation it already has; only the durable copy waits for space.
	if cfgErr == nil && s.translationDiskPause(cfg) != "" {
		return contentTranslationPausedLowDisk, nil
	}
	tx, release, err := beginTxWithDatabaseBusyRetry(ctx, s.db)
	if err != nil {
		return "", fmt.Errorf("save content translations: %w", err)
	}
	defer release()
	if err := translation.CheckCreditSnapshot(ctx, tx); err != nil {
		return "", err
	}
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.CacheKey == "" {
			return "", errors.New("save content translations: empty cache key")
		}
		keys = append(keys, row.CacheKey)
	}
	// New rows get their scope from the insert trigger. Only keys already in
	// this locked snapshot need the explicit upsert refresh; compiling it for
	// every new translation repeats the same expensive publication-aware work.
	existingRows, err := tx.QueryContext(ctx, `SELECT cache_key,`+translation.CommittedCreditModelSQL("content_translation")+` FROM content_translation
		WHERE cache_key IN (`+sqlPlaceholders(len(keys))+`)`, stringArgs(keys)...)
	if err != nil {
		return "", fmt.Errorf("read existing translation keys: %w", err)
	}
	var existingKeys []string
	var retiredKeys []string
	for existingRows.Next() {
		var key string
		var retired bool
		if err := existingRows.Scan(&key, &retired); err != nil {
			_ = existingRows.Close()
			return "", err
		}
		if retired {
			retiredKeys = append(retiredKeys, key)
		} else {
			existingKeys = append(existingKeys, key)
		}
	}
	if err := existingRows.Err(); err != nil {
		_ = existingRows.Close()
		return "", err
	}
	if err := existingRows.Close(); err != nil {
		return "", err
	}
	// A committed publication can still be retiring exact old rows. Only
	// replace keys present in this locked snapshot; new translations do not
	// compile or execute a deletion. Cleanup retains the replacement's new id.
	if len(retiredKeys) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM content_translation WHERE cache_key IN (`+sqlPlaceholders(len(retiredKeys))+`)`, stringArgs(retiredKeys)...); err != nil {
			return "", err
		}
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO content_translation(
		  cache_key, entity_kind, entity_id, entity_key, field, language,
			  source_text, translated_text, origin, config_key, model, template_version)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(cache_key) DO UPDATE SET
		  translated_text = excluded.translated_text,
			  config_key = excluded.config_key,
		  model = excluded.model,
		  template_version = excluded.template_version,
		  updated_at = CURRENT_TIMESTAMP`)
	if err != nil {
		return "", fmt.Errorf("save content translations: %w", err)
	}
	defer stmt.Close()
	for _, row := range rows {
		if row.Origin == "model" && row.ConfigKey == "" {
			if cfgErr != nil {
				return "", fmt.Errorf("save content translations: load configuration: %w", cfgErr)
			}
			row.ConfigKey = translation.ConfigKey(cfg)
		}
		if _, err := stmt.ExecContext(ctx, row.CacheKey, row.EntityKind, row.EntityID, row.EntityKey,
			row.Field, row.Language, row.SourceText, row.TranslatedText,
			row.Origin, row.ConfigKey, row.Model, row.TemplateVersion); err != nil {
			return "", fmt.Errorf("save content translation %q: %w", row.Field, err)
		}
	}
	// The scope columns answer "is this row still searchable", and they depend
	// on the row that was just written. The insert trigger covers new keys; an
	// upsert of an existing key does not fire it, so the batch recomputes its
	// own rows from the same view the triggers read.
	if err := refreshContentTranslationScopeTx(ctx, tx.Tx, existingKeys); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("save content translations: %w", err)
	}
	if cfgErr == nil {
		hasModel := false
		for _, row := range rows {
			if row.Origin == "model" {
				hasModel = true
				break
			}
		}
		if hasModel {
			s.pruneTranslationCacheAfterWrite(ctx, cfg, len(rows))
		}
	}
	return contentTranslationStored, nil
}

// translatedEntityIDs returns entities whose translated text contains the
// query. Three or more characters go through the trigram index; shorter
// queries use the shared keyset generator over the complete effective
// language/field set. It is the debug/diagnostic path; library and catalog
// searches share the same generator.
func (s *Server) translatedEntityIDs(ctx context.Context, language, entityKind, query string, limit int) ([]int64, error) {
	query = strings.TrimSpace(query)
	if query == "" || limit <= 0 {
		return nil, nil
	}
	cfg, err := translation.NewStore(s.db).Load(ctx)
	if err != nil {
		return nil, err
	}
	configKey := translation.ConfigKey(cfg)
	var (
		rows *sql.Rows
		args []any
	)
	if utf8.RuneCountInString(query) >= 3 {
		// A quoted phrase keeps punctuation and operators in the user's text
		// from being parsed as FTS5 syntax.
		phrase := `"` + strings.ReplaceAll(query, `"`, `""`) + `"`
		current := translationCurrentRowSQL("t", language)
		args = []any{phrase, language, entityKind}
		if language != translation.SourceHant {
			args = append(args, configKey)
		}
		args = append(args, limit)
		rows, err = s.db.QueryContext(ctx, `
			SELECT t.entity_id
			FROM content_translation_search
			JOIN content_translation AS t ON t.id = content_translation_search.rowid
			WHERE content_translation_search MATCH ?
			  AND t.language = ?
			  AND t.entity_kind = ?
			  AND t.browsable=1
			  AND `+current+`
			-- No ORDER BY: FTS5 yields rowids in index order, so LIMIT stops
			-- early. The caller sorts cards; sorting here would read every match.
			LIMIT ?`, args...)
	} else {
		return s.shortTranslationEntityIDs(ctx, language, entityKind, query, configKey, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("search translated content: %w", err)
	}
	defer rows.Close()
	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("search translated content: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search translated content: %w", err)
	}
	return ids, nil
}

// shortTranslationEntityIDs runs the shared 1-2 character generator. The
// generator orders rows by (language, entity_kind, field, id) and caps the
// returned ids, so the oldest and newest rows are equally reachable.
func (s *Server) shortTranslationEntityIDs(ctx context.Context, language, entityKind, query, configKey string, limit int) ([]int64, error) {
	fields := []string{"title"}
	if entityKind != "entry" && entityKind != "series" {
		fields = []string{"title", "description"}
	}
	sqlText, args := library.ShortTranslationSearchSQL(
		[]library.DisplaySearchTarget{{Language: language, Query: query}},
		[]library.ShortSearchArm{{EntityKind: entityKind, Fields: fields, ConfigKey: configKey}},
		limit,
	)
	if sqlText == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT entity_id FROM (`+sqlText+`) ORDER BY entity_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("search translated content: %w", err)
	}
	defer rows.Close()
	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("search translated content: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search translated content: %w", err)
	}
	return ids, nil
}

// countContentTranslations reports how many rows exist for a language; the
// prefill progress endpoint uses it without touching the FTS index.
func (s *Server) countContentTranslations(ctx context.Context, language string) (int64, error) {
	var count int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM content_translation WHERE language = ?`, language).Scan(&count); err != nil {
		return 0, fmt.Errorf("count content translations: %w", err)
	}
	return count, nil
}

// tagVocabulary is the tag translations of one display language and one model
// configuration. A tag name means the same thing on every card, so translating
// it once per card multiplies model calls without changing any text.
//
// The whole vocabulary is read with one grouped query the first time a page
// needs it, and every later tag is a map read. Warming it once is cheaper than
// asking the database per tag: the effective-row index serves the range, and a
// catalogue has a few thousand distinct tags at most.
type tagVocabulary struct {
	mu     sync.Mutex
	byLens map[string]map[string]string
}

func (v *tagVocabulary) lookup(scope, text string) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	values, ok := v.byLens[scope]
	if !ok {
		return "", false
	}
	value, ok := values[text]
	return value, ok
}

func (v *tagVocabulary) remember(scope, text, value string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.byLens == nil {
		v.byLens = map[string]map[string]string{}
	}
	values := v.byLens[scope]
	if values == nil {
		values = map[string]string{}
		v.byLens[scope] = values
	}
	values[text] = value
}

func (v *tagVocabulary) store(scope string, values map[string]string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.byLens == nil {
		v.byLens = map[string]map[string]string{}
	}
	v.byLens[scope] = values
}

// tagVocabularyScope names the answers a vocabulary covers: one model
// configuration produces one set of tag texts for one language.
func tagVocabularyScope(ctx context.Context, language, configKey string) string {
	return translation.CreditQueueKey(ctx, language+"|"+configKey)
}

// sharedTagTranslation answers a tag from the vocabulary already written for
// this language and configuration, translating it once on a cold start.
func (s *Server) sharedTagTranslation(ctx context.Context, field, language, sourceText, configKey string) (string, bool, error) {
	if field != "tag" || sourceText == "" || configKey == "" {
		return "", false, nil
	}
	scope := tagVocabularyScope(ctx, language, configKey)
	if value, ok := s.tagTranslations.lookup(scope, sourceText); ok {
		return value, value != "", nil
	}
	creditKey := translation.CreditQueueKey(ctx, "")
	rows, err := s.db.QueryContext(ctx, `
		SELECT source_text, MIN(translated_text) FROM content_translation
		WHERE language = ? AND entity_kind = 'work' AND field = 'tag'
		  AND config_key = ? AND origin = 'model'
		  AND (? = '' OR substr(cache_key, -length(?)) = ?)
		GROUP BY source_text`, language, configKey, creditKey, creditKey, creditKey)
	if err != nil {
		return "", false, fmt.Errorf("load shared tag translations: %w", err)
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var source, translated string
		if err := rows.Scan(&source, &translated); err != nil {
			return "", false, fmt.Errorf("read shared tag translation: %w", err)
		}
		values[source] = translated
	}
	if err := rows.Err(); err != nil {
		return "", false, fmt.Errorf("load shared tag translations: %w", err)
	}
	s.tagTranslations.store(scope, values)
	value, ok := values[sourceText]
	return value, ok && value != "", nil
}

// rememberTagTranslation keeps a just-produced tag answer for the rest of the
// process, so the next card showing the same badge does not ask the model.
func (s *Server) rememberTagTranslation(ctx context.Context, field, language, sourceText, configKey, translated string) {
	if field != "tag" || sourceText == "" || translated == "" || configKey == "" {
		return
	}
	s.tagTranslations.remember(tagVocabularyScope(ctx, language, configKey), sourceText, translated)
}
