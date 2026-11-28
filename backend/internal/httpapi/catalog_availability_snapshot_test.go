package httpapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yexca/kikoto/backend/internal/account"
	"github.com/yexca/kikoto/backend/internal/config"
	"github.com/yexca/kikoto/backend/internal/storage"
)

func TestCatalogAvailabilityQueuedCheckSkipsFreshExplicitRefresh(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Path string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path != "/api/fs/list" || input.Path != "/Example/One" {
			http.Error(w, "unexpected scope", http.StatusInternalServerError)
			return
		}
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"total": 1, "content": []map[string]any{{"name": "checked.wav", "size": 16, "type": 3}}}})
	}))
	t.Cleanup(blocked.Close)
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Path string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path != "/api/fs/list" || input.Path != "/Example/Two" {
			http.Error(w, "unexpected scope", http.StatusInternalServerError)
			return
		}
		targetCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"total": 1, "content": []map[string]any{{"name": "checked.wav", "size": 16, "type": 3}}}})
	}))
	t.Cleanup(target.Close)
	f := catalogAvailabilityFixture(t, blocked.URL, false, "unavailable", "2000-01-01 00:00:00")
	f.server.db.SetMaxOpenConns(storage.FilePoolSize)
	metadataReviewExec(t, f.server.db, `INSERT INTO file_source(id,code,display_name,source_type,enabled) VALUES(2,'example_remote_b','Example Remote B','openlist',1);
		INSERT INTO source_catalog_entry(id,file_source_id,root_path,title,availability_status,status_checked_at) VALUES(2,2,'/Example/Two','Example Work 2','unavailable','2000-01-01 00:00:00');
		INSERT INTO source_catalog_file(catalog_entry_id,relative_path,title,kind,size_bytes) VALUES(2,'saved.wav','Example Track 2','audio',16)`)
	metadataReviewExec(t, f.server.db, `INSERT INTO file_source_endpoint(file_source_id,api_url,base_url) VALUES(2,?,?)`, target.URL, target.URL)
	startCatalogAvailabilityWorker(t, f.server)
	t.Cleanup(unblock)
	reviewRequest(t, f.handler, f.cookies["contributor"], http.MethodGet, "/api/source-catalog/1", "", http.StatusOK)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first availability check did not reach its loopback source")
	}
	queued := reviewRequest(t, f.handler, f.cookies["contributor"], http.MethodGet, "/api/source-catalog/2", "", http.StatusOK)
	if queued["checkPending"] != true {
		t.Fatalf("second entry was not queued: %#v", queued)
	}
	reviewRequest(t, f.handler, f.cookies["admin"], http.MethodPost, "/api/source-catalog/2/refresh", `{}`, http.StatusOK)
	fresh := reviewRequest(t, f.handler, f.cookies["user"], http.MethodGet, "/api/source-catalog/2", "", http.StatusOK)
	if fresh["status"] != "available" || fresh["checkedAt"] == "2000-01-01T00:00:00Z" || targetCalls.Load() != 1 {
		t.Fatalf("explicit refresh did not publish fresh availability: entry=%#v calls=%d", fresh, targetCalls.Load())
	}
	unblock()
	settled := waitCatalogAvailability(t, f, "2", func(entry map[string]any) bool {
		return entry["checkPending"] == false
	})
	if targetCalls.Load() != 1 {
		t.Fatalf("queued background check repeated a fresh explicit observation: calls=%d, want 1; entry=%#v", targetCalls.Load(), settled)
	}
	tracks := reviewRequest(t, f.handler, f.cookies["user"], http.MethodGet, "/api/source-catalog/2/tracks?depth=1", "", http.StatusOK)["tracks"].([]any)
	if len(tracks) != 1 || tracks[0].(map[string]any)["path"] != "checked.wav" {
		t.Fatalf("fresh saved directory was not retained: %#v", tracks)
	}
}

type catalogAvailabilitySnapshotGate struct {
	armed  atomic.Bool
	read   chan struct{}
	resume chan struct{}
	once   sync.Once
}

func (g *catalogAvailabilitySnapshotGate) release() { g.once.Do(func() { close(g.resume) }) }

type catalogAvailabilitySnapshotConnector struct {
	base driver.Driver
	dsn  string
	gate *catalogAvailabilitySnapshotGate
}

func (c *catalogAvailabilitySnapshotConnector) Driver() driver.Driver { return c.base }
func (c *catalogAvailabilitySnapshotConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &catalogAvailabilitySnapshotConn{Conn: conn, gate: c.gate}, nil
}

type catalogAvailabilitySnapshotConn struct {
	driver.Conn
	gate *catalogAvailabilitySnapshotGate
}

func (c *catalogAvailabilitySnapshotConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}
func (c *catalogAvailabilitySnapshotConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (c *catalogAvailabilitySnapshotConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	// A scheduling barrier at database/sql I/O, after the actual SQLite value
	// has been computed. No application method, map, queue or verdict is mocked.
	if strings.HasPrefix(q, "SELECT COALESCE(strftime('%Y-%m-%dT%H:%M:%SZ',status_checked_at),'')") && len(args) == 1 && args[0].Value == int64(1) && c.gate.armed.CompareAndSwap(true, false) {
		return &catalogAvailabilitySnapshotRows{Rows: rows, gate: c.gate, ctx: ctx}, nil
	}
	return rows, nil
}

type catalogAvailabilitySnapshotRows struct {
	driver.Rows
	gate *catalogAvailabilitySnapshotGate
	ctx  context.Context
	hit  bool
}

func (r *catalogAvailabilitySnapshotRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil && !r.hit {
		r.hit = true
		close(r.gate.read)
		select {
		case <-r.gate.resume:
		case <-r.ctx.Done():
			return r.ctx.Err()
		}
	}
	return err
}

type catalogAvailabilitySnapshotPublicEntry struct {
	Title        string `json:"title"`
	Status       string `json:"status"`
	CheckedAt    string `json:"checkedAt"`
	CheckPending bool   `json:"checkPending"`
}

func catalogAvailabilitySnapshotFixture(t *testing.T, upstream string, gate *catalogAvailabilitySnapshotGate) roleBoundaryFixture {
	t.Helper()
	original := openMigratedTestDBWithProductionPool(t)
	var seq int
	var name, path string
	if err := original.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	baseDriver := original.Driver()
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	dsn := path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(30000)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db := sql.OpenDB(&catalogAvailabilitySnapshotConnector{base: baseDriver, dsn: dsn, gate: gate})
	db.SetMaxOpenConns(storage.FilePoolSize)
	db.SetMaxIdleConns(storage.FilePoolSize)
	t.Cleanup(func() { _ = db.Close() })
	s := NewServer(db, config.Config{Mode: config.ModeProduction, RootUsername: "root", DataRoot: t.TempDir(), CacheRoot: t.TempDir()})
	createTestAdministrator(t, s, "root", "synthetic-password")
	root, err := s.accountStore.LoadByUsername(context.Background(), "root")
	if err != nil {
		t.Fatal(err)
	}
	f := roleBoundaryFixture{server: s, handler: s.Routes(), cookies: map[string]*http.Cookie{}}
	for _, role := range []string{"user", "contributor"} {
		username := "synthetic-" + role
		_, err = s.accountStore.CreateManagedUser(context.Background(), account.CreateUserInput{Username: username, DisplayName: username, Role: role, Password: "synthetic-password", Enabled: true, ActorUserID: root.ID})
		if err != nil {
			t.Fatal(err)
		}
		f.cookies[role] = loginTestSession(t, f.handler, username, "synthetic-password")
	}
	metadataReviewExec(t, db, `INSERT INTO file_source(id,code,display_name,source_type,enabled) VALUES(1,'example_remote_a','Example Remote A','openlist',1);
        INSERT INTO source_catalog_entry(id,file_source_id,root_path,title,availability_status,status_checked_at) VALUES(1,1,'/Example/One','Example Work','unavailable','2000-01-01 00:00:00');
        INSERT INTO source_catalog_file(catalog_entry_id,relative_path,title,kind,size_bytes) VALUES(1,'saved.wav','Example Track','audio',16)`)
	metadataReviewExec(t, db, `INSERT INTO file_source_endpoint(file_source_id,api_url,base_url) VALUES(1,?,?)`, upstream, upstream)
	return f
}

func TestCatalogAvailabilityDetailKeepsCompletedObservation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		role      string
		fullQueue bool
	}{
		{"contributor queues old observation", "contributor", false},
		{"contributor with full queue", "contributor", true},
		{"read-only viewer", "user", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := &catalogAvailabilitySnapshotGate{read: make(chan struct{}), resume: make(chan struct{})}
			defer gate.release()
			started, releaseFirst := make(chan struct{}), make(chan struct{})
			blocked, releaseBlocked := make(chan struct{}), make(chan struct{})
			releaseSecond := make(chan struct{})
			var firstOnce, blockedOnce, secondOnce sync.Once
			unblockFirst := func() { firstOnce.Do(func() { close(releaseFirst) }) }
			unblockBlocked := func() { blockedOnce.Do(func() { close(releaseBlocked) }) }
			unblockSecond := func() { secondOnce.Do(func() { close(releaseSecond) }) }
			var targetCalls, otherCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					Path string `json:"path"`
				}
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					http.Error(w, "invalid fixture", 500)
					return
				}
				if r.URL.Path != "/api/fs/list" {
					http.Error(w, "unexpected route", 500)
					return
				}
				if in.Path == "/Example/One" {
					if targetCalls.Add(1) == 1 {
						close(started)
						select {
						case <-releaseFirst:
						case <-r.Context().Done():
							return
						}
					} else {
						select {
						case <-releaseSecond:
						case <-r.Context().Done():
							return
						}
					}
				} else if in.Path == "/Example/Blocked" {
					if otherCalls.Add(1) == 1 {
						close(blocked)
					}
					select {
					case <-releaseBlocked:
					case <-r.Context().Done():
						return
					}
				} else {
					http.Error(w, "unexpected queued fixture execution", 500)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"total": 1, "content": []map[string]any{{"name": "checked.wav", "size": 16, "type": 3}}}})
			}))
			t.Cleanup(upstream.Close)
			f := catalogAvailabilitySnapshotFixture(t, upstream.URL, gate)
			stopWorker := startCatalogAvailabilityWorker(t, f.server)
			defer stopWorker()
			defer unblockFirst()
			defer unblockBlocked()
			defer unblockSecond()
			public := httptest.NewServer(f.handler)
			t.Cleanup(public.Close)
			client := public.Client()
			client.Timeout = 15 * time.Second
			read := func(role string, id int) (catalogAvailabilitySnapshotPublicEntry, error) {
				req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/source-catalog/%d", public.URL, id), nil)
				if err != nil {
					return catalogAvailabilitySnapshotPublicEntry{}, err
				}
				req.AddCookie(f.cookies[role])
				resp, err := client.Do(req)
				if err != nil {
					return catalogAvailabilitySnapshotPublicEntry{}, err
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					return catalogAvailabilitySnapshotPublicEntry{}, err
				}
				if resp.StatusCode != 200 {
					return catalogAvailabilitySnapshotPublicEntry{}, fmt.Errorf("GET %d HTTP %d: %s", id, resp.StatusCode, body)
				}
				var out catalogAvailabilitySnapshotPublicEntry
				err = json.Unmarshal(body, &out)
				return out, err
			}
			initial, err := read("contributor", 1)
			if err != nil {
				t.Fatal(err)
			}
			if !initial.CheckPending {
				t.Fatalf("initial GET did not queue: %+v", initial)
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("first actual upstream check did not start")
			}
			gate.armed.Store(true)
			type response struct {
				entry catalogAvailabilitySnapshotPublicEntry
				err   error
			}
			result := make(chan response, 1)
			go func() { entry, err := read(tc.role, 1); result <- response{entry, err} }()
			select {
			case <-gate.read:
			case <-time.After(3 * time.Second):
				t.Fatal("public GET did not reach actual SQLite availability read")
			}
			unblockFirst()
			deadline := time.Now().Add(5 * time.Second)
			var fresh catalogAvailabilitySnapshotPublicEntry
			for {
				fresh, err = read("user", 1)
				if err != nil {
					t.Fatal(err)
				}
				if fresh.Status == "available" && !fresh.CheckPending && fresh.CheckedAt != "2000-01-01T00:00:00Z" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("first success did not settle: %+v", fresh)
				}
				time.Sleep(time.Millisecond)
			}
			t.Logf("held %s GET owns old SQLite snapshot; independently completed public GET: %+v targetCalls=%d", tc.role, fresh, targetCalls.Load())
			if tc.fullQueue {
				metadataReviewExec(t, f.server.db, `INSERT INTO file_source(id,code,display_name,source_type,enabled) VALUES(2,'example_remote_b','Example Remote B','openlist',1)`)
				metadataReviewExec(t, f.server.db, `INSERT INTO file_source_endpoint(file_source_id,api_url,base_url) VALUES(2,?,?)`, upstream.URL, upstream.URL)
				for id := 2; id <= catalogAvailabilityQueueLimit+2; id++ {
					root := "/Example/Blocked"
					if id > 2 {
						root = fmt.Sprintf("/Example/Queue/%d", id)
					}
					metadataReviewExec(t, f.server.db, `INSERT INTO source_catalog_entry(id,file_source_id,root_path,title,availability_status,status_checked_at) VALUES(?,2,?,'Example Queue Entry','unavailable','2000-01-01 00:00:00');
                        INSERT INTO source_catalog_file(catalog_entry_id,relative_path,title,kind,size_bytes) VALUES(?,'saved.wav','Example Track','audio',16)`, id, root, id)
				}
				if _, err = read("contributor", 2); err != nil {
					t.Fatal(err)
				}
				select {
				case <-blocked:
				case <-time.After(3 * time.Second):
					t.Fatal("second real worker target did not start")
				}
				for id := 3; id <= catalogAvailabilityQueueLimit+2; id++ {
					entry, err := read("contributor", id)
					if err != nil {
						t.Fatal(err)
					}
					if !entry.CheckPending {
						t.Fatalf("queue fixture %d was not admitted", id)
					}
				}
			}
			gate.release()
			held := <-result
			if held.err != nil {
				t.Fatal(held.err)
			}
			t.Logf("released %s public GET: %+v targetCalls=%d queueFull=%v", tc.role, held.entry, targetCalls.Load(), tc.fullQueue)
			wantPending := tc.role == "contributor" && !tc.fullQueue
			if held.entry.CheckPending != wantPending {
				t.Fatalf("checkPending=%v, want %v for %s", held.entry.CheckPending, wantPending, tc.name)
			}
			if held.entry.CheckPending {
				if held.entry.Status != "unavailable" || held.entry.CheckedAt != "2000-01-01T00:00:00Z" || held.entry.Title != "Example Work" {
					t.Fatalf("pending response mixed the saved and completed snapshots: %+v", held.entry)
				}
			} else if held.entry.Status != "available" || held.entry.CheckedAt != fresh.CheckedAt || held.entry.Title != "One" {
				t.Fatalf("completed check returned a stale or mixed detail snapshot: got %+v; completed %+v", held.entry, fresh)
			}
			if tc.fullQueue {
				if held.entry.CheckPending {
					t.Fatalf("full-queue stale GET unexpectedly remains pending: %+v", held.entry)
				}
				if targetCalls.Load() != 1 {
					t.Fatalf("full queue must not repeat target check: %d", targetCalls.Load())
				}

				stopWorker()
			} else {
				deadline = time.Now().Add(5 * time.Second)
				for {
					if targetCalls.Load() > 1 {
						unblockSecond()
					}
					fresh, err = read("user", 1)
					if err != nil {
						t.Fatal(err)
					}
					if !fresh.CheckPending {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("follow-up did not settle: %+v", fresh)
					}
					time.Sleep(time.Millisecond)
				}
				t.Logf("settled public GET after old-snapshot enqueue: %+v targetCalls=%d", fresh, targetCalls.Load())
				if targetCalls.Load() != 1 {
					t.Fatalf("completed observation was checked again: calls=%d", targetCalls.Load())
				}
			}
		})
	}
}
