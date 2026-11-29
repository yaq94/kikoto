package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yexca/kikoto/backend/internal/catalogadmission"
	"github.com/yexca/kikoto/backend/internal/config"
	"github.com/yexca/kikoto/backend/internal/storage"
	"github.com/yexca/kikoto/backend/internal/testfixture"
	"github.com/yexca/kikoto/backend/internal/translation"
)

// A valid series must complete a cold translation and a cache hit within the
// real client's 15-second budget. The SQL ceilings catch a return to per-member
// queries even on a host fast enough to hide their wall-clock cost.
func TestContentTranslationSeriesCreditRequestBudget(t *testing.T) {
	for _, scenario := range []struct {
		members, maxStatements int
	}{{1000, 256}, {5000, 768}} {
		t.Run(fmt.Sprintf("members_%d", scenario.members), func(t *testing.T) {
			db, counter := openCatalogCountingTestDB(t)
			db.SetMaxOpenConns(storage.FilePoolSize)
			db.SetMaxIdleConns(storage.FilePoolSize)
			seedCreditCostSeries(t, db, scenario.members)
			s := NewServer(db, config.Config{Mode: config.ModeProduction, RootUsername: "synthetic-user", CacheRoot: t.TempDir()})
			createTestAdministrator(t, s, "synthetic-user", "synthetic-password")
			createAccountManagedTestUser(t, s, "listener", "listener-password")
			host := httptest.NewServer(s.Routes())
			t.Cleanup(host.Close)
			host.Client().Timeout = 15 * time.Second
			admin := creditCostLogin(t, host, "synthetic-user", "synthetic-password")
			listener := creditCostLogin(t, host, "listener", "listener-password")
			var calls atomic.Int32
			model := successfulPrefillModel(t, &calls)
			t.Cleanup(model.Close)
			configurePrefillModel(t, host, admin, model.URL)
			for _, phase := range []struct{ name, cacheStatus string }{{"cold_model", "stored"}, {"warm_cache", "hit"}} {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, host.URL+"/api/content-translations", strings.NewReader(`{"seriesId":1,"field":"title","text":"Example Series","language":"zh-cn"}`))
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				request.AddCookie(listener)
				request.Header.Set("Content-Type", "application/json")
				counter.reset()
				started := time.Now()
				response, err := host.Client().Do(request)
				var body map[string]any
				if err == nil {
					err = json.NewDecoder(response.Body).Decode(&body)
					closeErr := response.Body.Close()
					if err == nil {
						err = closeErr
					}
				}
				elapsed := time.Since(started)
				cancel()
				statements := len(counter.snapshot())
				t.Logf("phase=%s;members=%d;payload_kib=4;client_budget_ms=15000;elapsed_ms=%.3f;sql_statements=%d;model_calls=%d;cache_status=%v", phase.name, scenario.members, float64(elapsed.Microseconds())/1000, statements, calls.Load(), body["cacheStatus"])
				if err != nil {
					host.CloseClientConnections()
					t.Fatalf("%s exceeded the series translation request budget: %v", phase.name, err)
				}
				if response.StatusCode != http.StatusOK || body["text"] != "示例译文" || body["cacheStatus"] != phase.cacheStatus {
					t.Fatalf("%s series translation: status=%d body=%#v", phase.name, response.StatusCode, body)
				}
				if elapsed >= 15*time.Second {
					t.Errorf("%s completed outside the 15-second client budget: %s", phase.name, elapsed)
				}
				if statements > scenario.maxStatements {
					t.Errorf("%s executed %d SQL statements for %d members, want <=%d without N+1 name reads", phase.name, statements, scenario.members, scenario.maxStatements)
				}
			}
			if calls.Load() != 1 {
				t.Errorf("cold translation followed by a cache hit used %d model calls, want 1", calls.Load())
			}
		})
	}
}

func creditCostLogin(t *testing.T, host *httptest.Server, username, password string) *http.Cookie {
	t.Helper()
	body := string(mustCreditJSON(t, map[string]string{"username": username, "password": password}))
	response, err := host.Client().Post(host.URL+"/api/auth/login", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("login status=%d, want 200", response.StatusCode)
	}
	for _, cookie := range response.Cookies() {
		if cookie.Value != "" {
			return cookie
		}
	}
	t.Fatal("login returned no session cookie")
	return nil
}

func seedCreditCostSeries(t *testing.T, db *sql.DB, members int) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		`INSERT INTO file_source(id,code,display_name,source_type,enabled) VALUES(70,'example_remote_a','Example Remote A','openlist',1)`,
		`INSERT OR IGNORE INTO metadata_provider(code,display_name) VALUES('dlsite','Example Metadata')`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	var providerID int64
	if err := tx.QueryRow(`SELECT id FROM metadata_provider WHERE code='dlsite'`).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	padding := strings.Repeat("x", 4*1024)
	sidecar := string(mustCreditJSON(t, translation.CreditSidecars{Sidecars: []translation.CreditSidecar{{RelativePath: "readme.txt", Size: int64(len(padding)), VoiceActors: []string{"Example Voice"}, Circles: []string{"Example Circle"}, Title: padding}}}))
	snapshot := `{"product":{"maker_name":"Example Circle","creaters":{"voice_by":[{"name":"Example Voice"}]},"synthetic_padding":"` + padding + `"}}`
	parent := int64(members + 1)
	workCode := testfixture.WorkCodeAt
	if members > 100 {
		workCode = testfixture.HighCardinalityWorkCodeAt
	}
	if _, err := tx.Exec(`INSERT INTO work(id,primary_code,title) VALUES(?,?,'Example Work Parent')`, parent, workCode(members)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO catalog_series(id,title,work_id) VALUES(1,'Example Series',?)`, parent); err != nil {
		t.Fatal(err)
	}
	work, err := tx.Prepare(`INSERT INTO work(id,primary_code,title,parent_work_id) VALUES(?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = work.Close() }()
	for ordinal := 0; ordinal < members; ordinal++ {
		if _, err := work.Exec(ordinal+1, workCode(ordinal), fmt.Sprintf("Example Work %d", ordinal+1), parent); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO metadata_snapshot(work_id,provider_id,external_id,snapshot_json) SELECT id,?,primary_code,? FROM work`, []any{providerID, snapshot}},
		{`INSERT INTO source_catalog_entry(id,file_source_id,root_path,title,work_id,sidecar_json,availability_status) SELECT id,70,'/Example/'||id,'Example title '||id,id,?,'available' FROM work WHERE parent_work_id=?`, []any{sidecar, parent}},
		{`INSERT INTO source_catalog_file(catalog_entry_id,relative_path,title,kind,size_bytes) SELECT id,'track.mp3','Example track','audio',128 FROM source_catalog_entry`, nil},
		{`INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) SELECT 1,id,id,'manual' FROM source_catalog_entry`, nil},
		{`INSERT INTO source_catalog_entry_admission(catalog_entry_id,generation,files,audio,non_audio) SELECT id,0,1,1,0 FROM source_catalog_entry`, nil},
	} {
		if _, err := tx.Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestSeriesCreditResolverKeepsManualAndProsePrecedence(t *testing.T) {
	db := openMigratedTestDB(t)
	seedCreditCostSeries(t, db, 3)
	metadataReviewExec(t, db, `UPDATE work SET title='Example Work (CV Example Work Voice)' WHERE id=1;
		UPDATE source_catalog_entry SET title='Example title (CV Example Entry Voice)',sidecar_json='invalid unused sidecar' WHERE id=1;
		UPDATE source_catalog_entry SET work_id=NULL,sidecar_json=? WHERE id=3;
		INSERT INTO person(id,display_name) VALUES(1,'Example Native Voice');
		INSERT INTO work_credit(work_id,person_id,role) VALUES(1,1,'voice_actor'),(2,1,'voice_actor');
		INSERT INTO work_manual_override(work_id,field_name,value_json) VALUES
		(1,'circle','{"name":"Example Manual Circle"}'),
		(1,'voice_actors','[{"name":"Example Manual Voice"}]'),
		(1,'description','"CV: Example Manual Prose Voice"'),
		(2,'voice_actors','[]');`, string(mustCreditJSON(t, translation.CreditSidecars{Sidecars: []translation.CreditSidecar{{VoiceActors: []string{"Example Sidecar Voice"}}}})))
	names, err := translation.LoadCreditNames(context.Background(), db, "series", 1)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Example Circle", "Example Entry Voice", "Example Manual Circle", "Example Manual Prose Voice", "Example Manual Voice", "Example Native Voice", "Example Sidecar Voice", "Example Voice", "Example Work Voice"}
	if !slices.Equal(names, want) {
		t.Fatalf("series protection names=%q, want %q", names, want)
	}
}

func TestSeriesCreditResolverKeepsProjectedAndInheritedCircles(t *testing.T) {
	db := openMigratedTestDB(t)
	seedCreditCostSeries(t, db, 3)
	metadataReviewExec(t, db, `
		UPDATE metadata_snapshot SET snapshot_json='{"product":{"maker_name":"Example Hidden Maker"}}' WHERE work_id IN (1,2,3);
		INSERT INTO party(id,display_name) VALUES
			(1,'Example Overridden Circle'),(2,'Example Projected Circle'),(3,'Example Inherited Circle');
		INSERT INTO work(id,primary_code,title) VALUES(5,?,'Example Canonical Work');
		INSERT INTO logical_work(id,canonical_work_id,canonical_code) VALUES(1,5,?);
		INSERT INTO work_edition(work_id,logical_work_id,primary_code) VALUES(3,1,?);
		INSERT INTO work_party(work_id,party_id,role,source) VALUES
			(1,1,'circle','manual_override'),(2,2,'circle','manual_override'),(5,3,'circle','manual_override');
		INSERT INTO work_manual_override(work_id,field_name,value_json)
			VALUES(1,'circle','{"name":"Example Manual Circle"}');`,
		testfixture.WorkCodeAt(4), testfixture.WorkCodeAt(4), testfixture.WorkCodeAt(2))
	names, err := translation.LoadCreditNames(context.Background(), db, "series", 1)
	if err != nil {
		t.Fatal(err)
	}
	// The canonical work is outside this series and its work batch. Its circle
	// still belongs to the member edition through the primary-circle projection.
	want := []string{"Example Circle", "Example Inherited Circle", "Example Manual Circle", "Example Projected Circle", "Example Voice"}
	if !slices.Equal(names, want) {
		t.Fatalf("series projected circles=%q, want %q", names, want)
	}
}

func TestSeriesCreditMembersSeekSharedIdentity(t *testing.T) {
	db := openMigratedTestDB(t)
	seedCreditCostSeries(t, db, 3)
	query := `SELECT id FROM (` + catalogadmission.SeriesMembersSQL(false) + `)`
	plan := strings.Join(queryPlan(t, db, query, 1), "\n")
	if strings.Contains(plan, "MATERIALIZE shared_work_identity") {
		t.Fatalf("member identity lookup materializes the whole library:\n%s", plan)
	}
	if !strings.Contains(plan, "SEARCH identity USING INTEGER PRIMARY KEY") {
		t.Fatalf("member identity lookup does not seek its work id:\n%s", plan)
	}
	read := func(want []int64) {
		t.Helper()
		for _, published := range []bool{false, true} {
			for _, projection := range []string{`SELECT id FROM (` + catalogadmission.SeriesMembersSQL(published) + `)`, catalogadmission.SeriesMemberIDsSQL(published)} {
				rows, err := db.Query(projection, 1)
				if err != nil {
					t.Fatal(err)
				}
				var ids []int64
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						t.Fatal(err)
					}
					ids = append(ids, id)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				if err := rows.Close(); err != nil {
					t.Fatal(err)
				}
				slices.Sort(ids)
				if !slices.Equal(ids, want) {
					t.Fatalf("series members=%v, want %v", ids, want)
				}
			}
		}
	}
	// Unassociated works keep their own identity, including duplicate entries.
	metadataReviewExec(t, db, `UPDATE source_catalog_entry SET work_id=1 WHERE id=2`)
	read([]int64{1, 3})
	// A shared identity uses the available peer even when it sorts later.
	metadataReviewExec(t, db, `INSERT INTO shared_association(id,operation,status,version,fingerprint,snapshot_json)
		VALUES(1,'link','completed','example','example','{}');
		INSERT INTO shared_identity_member(work_id,identity_work_id,operation_id) VALUES(1,1,1),(3,1,1);
		UPDATE source_catalog_entry SET availability_status='missing' WHERE id IN (1,2)`)
	read([]int64{3})
	// An unlinked entry keeps its separate negative entry identity.
	metadataReviewExec(t, db, `UPDATE source_catalog_entry SET work_id=NULL WHERE id=2`)
	read([]int64{2, 3})
}

func TestSeriesCreditResolverUsesHeldWriterForMissingEntityGuard(t *testing.T) {
	db := openMigratedTestDB(t)
	db.SetMaxOpenConns(1)
	metadataReviewExec(t, db, `INSERT INTO catalog_series(id,title) VALUES(1,'Example Series')`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	names, err := translation.LoadCreditNames(ctx, db, "series", 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx = translation.WithCreditSnapshot(ctx, "series", 1, names, "Example Series")
	tx, release, err := beginTxWithDatabaseBusyRetry(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	finish, err := translation.WatchSeriesCreditsTx(ctx, tx.Tx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_series WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if epoch, err := translation.CreditEpoch(ctx, tx); err != nil || epoch != 0 {
		t.Fatalf("empty-name deletion epoch=%d, err=%v, want 0", epoch, err)
	}
	if _, err := translation.LoadCreditNames(ctx, tx, "series", 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing series error=%v, want sql.ErrNoRows", err)
	}
	if err := translation.CheckCreditSnapshot(ctx, tx); !translation.CreditsChanged(err) {
		t.Fatalf("unchanged epoch accepted a deleted empty-name series: %v", err)
	}
}

func TestSeriesCreditResolverRejectsMalformedEvidence(t *testing.T) {
	for _, scenario := range []struct{ name, statement, want string }{
		{"sidecar", `UPDATE source_catalog_entry SET work_id=NULL,sidecar_json='{' WHERE id=1`, "decode catalog credit evidence"},
		{"snapshot", `UPDATE metadata_snapshot SET snapshot_json='{' WHERE work_id=1`, "decode work credit snapshot"},
		{"product", `UPDATE metadata_snapshot SET snapshot_json='{"product":[]}' WHERE work_id=1`, "decode work credit product"},
		{"product language editions", `UPDATE metadata_snapshot SET snapshot_json='{"product":{"language_editions":false}}' WHERE work_id=1`, "decode work credit product"},
		{"manual", `INSERT INTO work_manual_override(work_id,field_name,value_json) VALUES(1,'voice_actors','{')`, "decode manual credit evidence"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			db := openMigratedTestDB(t)
			seedCreditCostSeries(t, db, 1)
			metadataReviewExec(t, db, scenario.statement)
			_, err := translation.LoadCreditNames(context.Background(), db, "series", 1)
			if err == nil || !strings.Contains(err.Error(), scenario.want) {
				t.Fatalf("malformed %s error=%v, want %q", scenario.name, err, scenario.want)
			}
		})
	}
}

func TestSeriesCreditResolverRevalidatesRepeatedSnapshots(t *testing.T) {
	db := openMigratedTestDB(t)
	seedCreditCostSeries(t, db, 3)
	ctx := context.Background()
	names, err := translation.LoadCreditNames(ctx, db, "series", 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx = translation.WithCreditSnapshot(ctx, "series", 1, names, "Example Series")
	// A changed full payload must be decoded even if its name fields match a
	// previously decoded member. Invalid non-credit product fields still fail.
	metadataReviewExec(t, db, `UPDATE metadata_snapshot SET snapshot_json='{"product":{"maker_name":"Example Circle","creaters":{"voice_by":[{"name":"Example Voice"}]},"language_editions":false}}' WHERE work_id=2`)
	if err := translation.CheckCreditSnapshot(ctx, db); err == nil || !strings.Contains(err.Error(), "decode work credit product") {
		t.Fatalf("guard accepted malformed changed snapshot: %v", err)
	}
	metadataReviewExec(t, db, `UPDATE metadata_snapshot SET snapshot_json='{"product":{"maker_name":"Example Changed Circle"}}' WHERE work_id=2`)
	if err := translation.CheckCreditSnapshot(ctx, db); !translation.CreditsChanged(err) {
		t.Fatalf("guard accepted changed snapshot names: %v", err)
	}
}
