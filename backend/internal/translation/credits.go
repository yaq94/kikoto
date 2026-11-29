package translation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
)

const creditEpochSetting = "translation_credit_epoch"

type creditReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// CreditEpoch changes only when published protection names change. It is kept
// separately from corpus/cache writes so prefill does not invalidate browsers.
func CreditEpoch(ctx context.Context, db creditReader) (int64, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT value_json FROM app_setting WHERE key=?`, creditEpochSetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(value, 10, 64)
}

// InvalidateCreditsTx removes only model rows whose local names changed. The
// caller compares the published name sets before calling it in its write tx.
// Existing row-delete revision triggers wake coverage and bounded prefill.
func InvalidateCreditsTx(ctx context.Context, tx *sql.Tx, kind string, id int64) error {
	if err := deleteCreditModelRowsTx(ctx, tx, kind, id); err != nil {
		return err
	}
	return notifyCreditChangeTx(ctx, tx)
}

func deleteCreditModelRowsTx(ctx context.Context, tx *sql.Tx, kind string, id int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM content_translation WHERE origin='model' AND entity_kind=? AND entity_id=?`, kind, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM translation_prefill_failure WHERE entity_kind=? AND entity_id=?`, kind, id)
	return err
}

func notifyCreditChangeTx(ctx context.Context, tx *sql.Tx) error {
	epoch, err := CreditEpoch(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO app_setting(key,value_json) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json,updated_at=CURRENT_TIMESTAMP`, creditEpochSetting, strconv.FormatInt(epoch+1, 10)); err != nil {
		return err
	}
	// No model row may exist yet, but a completed prefill cursor can still need
	// another pass. This is the existing semantic corpus revision, not a queue.
	_, err = tx.ExecContext(ctx, `UPDATE translation_corpus_revision SET revision=revision+1,entities=entities+1 WHERE id=1`)
	return err
}

type creditSnapshotContextKey struct{}
type creditScopeCheckContextKey struct{}

// WithCreditScopeCheck carries a caller-owned readability rule through queue
// dispatch and persistence. The check must read through the supplied querier so
// a cache or failure write validates the same locked snapshot it will change.
func WithCreditScopeCheck(ctx context.Context, check func(context.Context, CreditQuerier) error) context.Context {
	return context.WithValue(ctx, creditScopeCheckContextKey{}, check)
}

type creditSnapshot struct {
	kind  string
	id    int64
	text  string
	names []string
	entry *entryCreditEvidence
}

// CreditNamesSnapshot is an immutable capture shared by the fields and
// languages of one prefill item. Its evidence is local to that batch; it is
// never a process-wide cache or permission to skip a current database read.
type CreditNamesSnapshot struct {
	Names []string
	kind  string
	id    int64
	entry *entryCreditEvidence
}

func LoadCreditNamesSnapshot(ctx context.Context, db CreditQuerier, kind string, id int64) (CreditNamesSnapshot, error) {
	snapshot := CreditNamesSnapshot{kind: kind, id: id}
	var err error
	if kind == "entry" {
		snapshot.Names, snapshot.entry, err = loadEntryCreditNames(ctx, db, id, true)
	} else {
		snapshot.Names, err = LoadCreditNames(ctx, db, kind, id)
	}
	return snapshot, err
}

func (snapshot CreditNamesSnapshot) ForField(ctx context.Context, text string) context.Context {
	return context.WithValue(ctx, creditSnapshotContextKey{}, creditSnapshot{
		kind: snapshot.kind, id: snapshot.id, text: text,
		names: ProtectedNames(snapshot.Names, text), entry: snapshot.entry,
	})
}

func WithCreditSnapshot(ctx context.Context, kind string, id int64, names []string, text string) context.Context {
	return context.WithValue(ctx, creditSnapshotContextKey{}, creditSnapshot{kind: kind, id: id, text: text, names: ProtectedNames(names, text)})
}

// Queue jobs own their cancellation context but keep the names snapshot and
// caller readability rule of the readers that created that job.
func CopyCreditSnapshot(ctx, source context.Context) context.Context {
	if check, ok := source.Value(creditScopeCheckContextKey{}).(func(context.Context, CreditQuerier) error); ok {
		ctx = WithCreditScopeCheck(ctx, check)
	}
	if snapshot, ok := source.Value(creditSnapshotContextKey{}).(creditSnapshot); ok {
		return context.WithValue(ctx, creditSnapshotContextKey{}, snapshot)
	}
	return ctx
}

// CheckCreditSnapshot validates the caller's readability rule, when present,
// and this field's published protection set.
// Global epochs notify browser caches; another work's change cannot reject this
// result. Cache inserts call this under the same writer lock as the insert.
func CheckCreditSnapshot(ctx context.Context, db CreditQuerier) error {
	if check, ok := ctx.Value(creditScopeCheckContextKey{}).(func(context.Context, CreditQuerier) error); ok {
		if err := check(ctx, db); err != nil {
			return err
		}
	}
	expected, ok := ctx.Value(creditSnapshotContextKey{}).(creditSnapshot)
	if !ok || expected.kind == "" {
		return nil
	}
	if expected.entry != nil {
		var unchanged bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM published_source_catalog_entry
			WHERE id=? AND title=? AND work_id IS NULL AND sidecar_json=?)`, expected.id, expected.entry.title, expected.entry.sidecar).Scan(&unchanged); err != nil {
			return err
		}
		if unchanged {
			return nil
		}
		// An irrelevant evidence change may leave Names identical. Resolve that
		// case normally; missing entries and changed bindings also take this path.
	}
	current, err := LoadCreditNames(ctx, db, expected.kind, expected.id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &Error{Code: "translation_content_changed", Message: "Reload the content before translating."}
		}
		return err
	}
	if !slices.Equal(ProtectedNames(current, expected.text), expected.names) {
		return &Error{Code: "translation_content_changed", Message: "Reload the content before translating."}
	}
	return nil
}

func CreditQueueKey(ctx context.Context, key string) string {
	if snapshot, ok := ctx.Value(creditSnapshotContextKey{}).(creditSnapshot); ok {
		var input strings.Builder
		for _, name := range snapshot.names {
			input.WriteString(strconv.Itoa(len(name)))
			input.WriteByte(':')
			input.WriteString(name)
		}
		hash := sha256.Sum256([]byte(input.String()))
		return key + "|credits:" + hex.EncodeToString(hash[:])
	}
	return key
}
