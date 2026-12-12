package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type memoryOSSStateStore struct {
	mu      sync.Mutex
	objects map[string]memoryOSSObject
	listErr error
}

type memoryOSSObject struct {
	data         []byte
	size         int64
	lastModified time.Time
}

func newMemoryOSSStateStore() *memoryOSSStateStore {
	return &memoryOSSStateStore{objects: make(map[string]memoryOSSObject)}
}

func (m *memoryOSSStateStore) put(key string, data []byte, size int64, modified time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if size == 0 && len(data) > 0 {
		size = int64(len(data))
	}
	m.objects[key] = memoryOSSObject{
		data:         slices.Clone(data),
		size:         size,
		lastModified: modified,
	}
}

func (m *memoryOSSStateStore) listObjects(_ context.Context, prefix string) ([]ossObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErr != nil {
		return nil, m.listErr
	}
	result := make([]ossObject, 0, len(m.objects))
	for key, obj := range m.objects {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		result = append(result, ossObject{Key: key, Size: obj.size, LastModified: obj.lastModified})
	}
	slices.SortFunc(result, func(a, b ossObject) int { return strings.Compare(a.Key, b.Key) })
	return result, nil
}

func (m *memoryOSSStateStore) getObject(_ context.Context, key string, maxBytes int64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	if int64(len(obj.data)) > maxBytes {
		return nil, errors.New("object exceeds limit")
	}
	return slices.Clone(obj.data), nil
}

func (m *memoryOSSStateStore) putJSON(_ context.Context, key string, data []byte) error {
	m.put(key, data, int64(len(data)), time.Now().UTC())
	return nil
}

func TestOSSStateSyncRestoresAndReconstructsRecordsAndAccess(t *testing.T) {
	dir := t.TempDir()
	store, err := openHistory(map[string]string{"DEPLOY_STATE_DIR": dir})
	if err != nil {
		t.Fatal(err)
	}
	access, err := openAccessRegistry(dir, "https://photolib.example.com", 1)
	if err != nil {
		t.Fatal(err)
	}

	ossStore := newMemoryOSSStateStore()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// 1. Access state in OSS.
	accessJSON, err := json.Marshal(accessState{
		Issuer: "https://photolib.example.com",
		Users: map[int64]accessAccount{
			2: {ID: 2, Username: "alice", DisplayName: "Alice", Granted: true},
			3: {ID: 3, Username: "bob", DisplayName: "Bob", Granted: false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ossStore.put(stateAccessKey, accessJSON, 0, now)

	// 2. Full state record (rollback record with commit & operator).
	idState := strings.Repeat("a", 26)
	sha1 := strings.Repeat("1", 64)
	stateName := "photolib-backend-100-" + idState + "-" + sha1 + ".jar"
	finishedAt := now.Add(-time.Hour)
	fullRecord := deployment{
		ID: idState, Kind: "rollback", Format: artifactFormatJAR, Status: "succeeded",
		Name: stateName, OriginalName: "photolib-backend-0.1.0.jar", Object: archivePrefix + stateName,
		SHA256: sha1, Archived: true, Size: 50 << 20, Run: "100", Commit: strings.Repeat("f", 40),
		Operator: administrator{ID: "1", Username: "admin"}, Target: strings.Repeat("b", 26),
		RestoreDatabase: true, Started: finishedAt.Add(-time.Minute), Finished: &finishedAt,
	}
	fullJSON, _ := json.Marshal(fullRecord)
	ossStore.put(stateDeploymentKey(idState), fullJSON, 0, finishedAt)
	ossStore.put(archivePrefix+stateName, nil, 50<<20, finishedAt)

	// 3. Running state record in OSS -> must be recovered as interrupted.
	idRunning := strings.Repeat("r", 26)
	shaRunning := strings.Repeat("2", 64)
	runningName := "photolib-backend-101-" + idRunning + "-" + shaRunning + ".jar"
	runningRecord := deployment{
		ID: idRunning, Kind: "deploy", Format: artifactFormatJAR, Status: "running",
		Name: runningName, OriginalName: runningName, Object: archivePrefix + runningName,
		SHA256: shaRunning, Archived: true, Size: 42 << 20, Run: "101", Started: now.Add(-10 * time.Minute),
	}
	runningJSON, _ := json.Marshal(runningRecord)
	ossStore.put(stateDeploymentKey(idRunning), runningJSON, 0, now.Add(-9*time.Minute))

	// 4. Legacy JAR archive WITH DB snapshot -> reconstructed as succeeded.
	idSnap := strings.Repeat("c", 26)
	shaSnap := strings.Repeat("3", 64)
	snapName := "photolib-backend-200-" + idSnap + "-" + shaSnap + ".jar"
	ossStore.put(archivePrefix+snapName, nil, 60<<20, now.Add(-2*time.Hour))
	ossStore.put(dbSnapshotKey(idSnap), nil, 1024, now.Add(-2*time.Hour))

	// 5. Legacy Native archive WITHOUT DB snapshot -> reconstructed as archived.
	idNative := strings.Repeat("d", 26)
	shaNative := strings.Repeat("4", 64)
	nativeName := "photolib-native-200-" + idNative + "-" + shaNative + ".tar.gz"
	ossStore.put(archivePrefix+nativeName, nil, 35<<20, now.Add(-90*time.Minute))

	// 6. Legacy manual OSS JAR archive -> reconstructed as kind=oss, run="", status=archived.
	idManual := strings.Repeat("e", 26)
	shaManual := strings.Repeat("5", 64)
	manualName := "photolib-backend-oss-" + idManual + "-" + shaManual + ".jar"
	ossStore.put(archivePrefix+manualName, nil, 48<<20, now.Add(-3*time.Hour))

	// 7. Objects that must be ignored or skipped safely.
	ossStore.put(uploadStagingPrefix+"999-temp.jar", nil, 100, now)
	ossStore.put(dbBeforeRollbackKey(idState), nil, 512, now)
	ossStore.put(stateDeploymentKey(strings.Repeat("z", 26)), []byte("{broken json"), 0, now)

	syncer := &ossStateSyncer{
		store:   ossStore,
		history: store,
		access:  access,
		logger:  slog.New(slog.DiscardHandler),
	}
	report, err := syncer.sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if report.RestoredRecords != 2 || report.ReconstructedRecords != 3 ||
		report.RestoredAccessUsers != 2 || report.SkippedInvalid != 1 {
		t.Fatalf("unexpected sync report: %+v", report)
	}

	// Verify restored access registry.
	if !access.allowed(2) || access.allowed(3) {
		t.Fatalf("restored access grants incorrect: alice=%v bob=%v", access.allowed(2), access.allowed(3))
	}
	reopenedAccess, err := openAccessRegistry(dir, "https://photolib.example.com", 1)
	if err != nil || !reopenedAccess.allowed(2) || len(reopenedAccess.list()) != 2 {
		t.Fatalf("reopened access mismatch: %v %+v", err, reopenedAccess.list())
	}

	// Verify restored & reconstructed deployment records.
	reopenedHistory, err := openHistory(map[string]string{"DEPLOY_STATE_DIR": dir})
	if err != nil {
		t.Fatal(err)
	}
	records, err := reopenedHistory.list()
	if err != nil || len(records) != 5 {
		t.Fatalf("expected 5 records after sync, got %d (%v)", len(records), err)
	}
	byID := make(map[string]deployment, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	if r := byID[idState]; r.Kind != "rollback" || r.Commit != fullRecord.Commit || !r.RestoreDatabase || r.Operator.Username != "admin" {
		t.Errorf("full state record not preserved: %+v", r)
	}
	if r := byID[idRunning]; r.Status != "interrupted" || r.Finished == nil {
		t.Errorf("running record was not marked interrupted: %+v", r)
	}
	if r := byID[idSnap]; r.Status != "succeeded" || r.Kind != "deploy" || r.Run != "200" || r.Size != 60<<20 || !r.Archived {
		t.Errorf("snapshot-backed archive not reconstructed as succeeded: %+v", r)
	}
	if r := byID[idNative]; r.Status != "archived" || r.Format != artifactFormatNative || r.Run != "200" || r.Size != 35<<20 {
		t.Errorf("native archive not reconstructed as archived: %+v", r)
	}
	if r := byID[idManual]; r.Status != "archived" || r.Kind != "oss" || r.Run != "" {
		t.Errorf("manual OSS archive not reconstructed correctly: %+v", r)
	}

	// Second sync: add one real local record not yet in OSS state -> should back up ONLY the real local record,
	// not reconstructed placeholders, and not overwrite existing local records.
	idLocal := strings.Repeat("m", 26)
	shaLocal := strings.Repeat("6", 64)
	localName := "photolib-backend-300-" + idLocal + "-" + shaLocal + ".jar"
	localRecord := deployment{
		ID: idLocal, Kind: "deploy", Format: artifactFormatJAR, Status: "succeeded",
		Name: localName, OriginalName: "photolib-backend-0.2.0.jar", Object: archivePrefix + localName,
		SHA256: shaLocal, Archived: true, Size: 55 << 20, Run: "300", Commit: strings.Repeat("e", 40),
		Started: now, Finished: &now,
	}
	if err := store.save(localRecord); err != nil {
		t.Fatal(err)
	}
	report2, err := syncer.sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if report2.RestoredRecords != 0 || report2.ReconstructedRecords != 0 || report2.BackedUpRecords != 1 {
		t.Fatalf("unexpected second sync report: %+v", report2)
	}
	if _, err := ossStore.getObject(t.Context(), stateDeploymentKey(idLocal), maxStateJSONSize); err != nil {
		t.Fatalf("expected local record to be backed up to OSS state: %v", err)
	}
	if _, err := ossStore.getObject(t.Context(), stateDeploymentKey(idSnap), maxStateJSONSize); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reconstructed placeholder should not be mirrored into OSS state: %v", err)
	}
}

func TestOSSSyncHTTPHandler(t *testing.T) {
	admin := administrator{ID: "1", Username: "admin", Admin: true}

	// Nil syncer returns 503.
	var nilSyncer *ossStateSyncer
	w := httptest.NewRecorder()
	nilSyncer.handleSync(w, httptest.NewRequest(http.MethodPost, "/api/deployments/sync", nil), admin)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unconfigured syncer, got %d", w.Code)
	}

	ossStore := newMemoryOSSStateStore()
	ossStore.listErr = errors.New("AccessDenied")
	syncer := &ossStateSyncer{
		store:   ossStore,
		history: history(t.TempDir()),
		logger:  slog.New(slog.DiscardHandler),
	}
	w = httptest.NewRecorder()
	syncer.handleSync(w, httptest.NewRequest(http.MethodPost, "/api/deployments/sync", nil), admin)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on OSS list error, got %d", w.Code)
	}

	ossStore.listErr = nil
	syncer.mu.Lock()
	w = httptest.NewRecorder()
	syncer.handleSync(w, httptest.NewRequest(http.MethodPost, "/api/deployments/sync", nil), admin)
	syncer.mu.Unlock()
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 when sync is already running, got %d", w.Code)
	}

	w = httptest.NewRecorder()
	syncer.handleSync(w, httptest.NewRequest(http.MethodPost, "/api/deployments/sync", nil), admin)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on manual sync, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAccessRegistryMirrorsUpdatesToOSS(t *testing.T) {
	dir := t.TempDir()
	reg, err := openAccessRegistry(dir, "https://photolib.example.com", 1)
	if err != nil {
		t.Fatal(err)
	}
	var mirrored []byte
	reg.setMirror(func(_ context.Context, data []byte) error {
		mirrored = slices.Clone(data)
		return nil
	}, slog.New(slog.DiscardHandler))

	if err := reg.register(photoLibUser{ID: 42, Username: "member", DisplayName: "Member"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.update(42, true); err != nil {
		t.Fatal(err)
	}
	var state accessState
	if err := json.Unmarshal(mirrored, &state); err != nil {
		t.Fatalf("mirrored access state invalid JSON: %v", err)
	}
	if !state.Users[42].Granted || state.Users[42].Username != "member" {
		t.Fatalf("unexpected mirrored access state: %+v", state)
	}
}
