package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	ossSyncTimeout       = 60 * time.Second
	ossStateWriteTimeout = 15 * time.Second
	maxStateJSONSize     = 1 << 20

	reconstructedFromSnapshotMessage = "已从 OSS 归档与数据库快照自动同步恢复"
	reconstructedFromArchiveMessage  = "已从 OSS 归档自动同步恢复"
)

var errOSSSyncInProgress = errors.New("OSS state sync already in progress")

type ossStateStore interface {
	listObjects(ctx context.Context, prefix string) ([]ossObject, error)
	getObject(ctx context.Context, key string, maxBytes int64) ([]byte, error)
	putJSON(ctx context.Context, key string, data []byte) error
}

type ossSyncReport struct {
	ScannedObjects       int  `json:"scannedObjects"`
	RestoredRecords      int  `json:"restoredRecords"`
	ReconstructedRecords int  `json:"reconstructedRecords"`
	RestoredAccessUsers  int  `json:"restoredAccessUsers"`
	BackedUpRecords      int  `json:"backedUpRecords"`
	BackedUpAccess       bool `json:"backedUpAccess"`
	SkippedExisting      int  `json:"skippedExisting"`
	SkippedInvalid       int  `json:"skippedInvalid"`
}

type ossStateSyncer struct {
	store   ossStateStore
	history history
	access  *accessRegistry
	logger  *slog.Logger
	mu      sync.Mutex
}

type parsedArchiveArtifact struct {
	key          string
	name         string
	format       string
	kind         string
	run          string
	id           string
	sha256       string
	size         int64
	lastModified time.Time
}

func parseArchiveArtifactName(name string) (parsedArchiveArtifact, bool) {
	var format, middle string
	switch {
	case strings.HasPrefix(name, "photolib-backend-") && strings.HasSuffix(name, ".jar"):
		format = artifactFormatJAR
		middle = strings.TrimSuffix(strings.TrimPrefix(name, "photolib-backend-"), ".jar")
	case strings.HasPrefix(name, "photolib-native-") && strings.HasSuffix(name, ".tar.gz"):
		format = artifactFormatNative
		middle = strings.TrimSuffix(strings.TrimPrefix(name, "photolib-native-"), ".tar.gz")
	default:
		return parsedArchiveArtifact{}, false
	}
	parts := strings.Split(middle, "-")
	if len(parts) != 3 {
		return parsedArchiveArtifact{}, false
	}
	source, id, sum := parts[0], parts[1], parts[2]
	if !recordIDPattern.MatchString(id) || !sha256Pattern.MatchString(sum) || !validArtifactName(format, name) {
		return parsedArchiveArtifact{}, false
	}
	kind, run := "deploy", source
	if source == "oss" {
		kind, run = "oss", ""
	} else if !runIDPattern.MatchString(source) {
		return parsedArchiveArtifact{}, false
	}
	return parsedArchiveArtifact{
		key:    archivePrefix + name,
		name:   name,
		format: format,
		kind:   kind,
		run:    run,
		id:     id,
		sha256: sum,
	}, true
}

func (s *ossStateSyncer) sync(ctx context.Context) (ossSyncReport, error) {
	if s == nil || s.store == nil {
		return ossSyncReport{}, errors.New("OSS archive credentials are not configured")
	}
	if !s.mu.TryLock() {
		return ossSyncReport{}, errOSSSyncInProgress
	}
	defer s.mu.Unlock()

	objects, err := s.store.listObjects(ctx, archivePrefix)
	if err != nil {
		return ossSyncReport{}, err
	}
	report := ossSyncReport{ScannedObjects: len(objects)}

	hasAccessState := false
	stateRecords := make(map[string]ossObject)
	dbSnapshotIDs := make(map[string]bool)
	artifacts := make([]parsedArchiveArtifact, 0)

	for _, obj := range objects {
		switch {
		case obj.Key == stateAccessKey:
			hasAccessState = true
		case strings.HasPrefix(obj.Key, stateDeploymentsPrefix) && strings.HasSuffix(obj.Key, ".json"):
			id := strings.TrimSuffix(strings.TrimPrefix(obj.Key, stateDeploymentsPrefix), ".json")
			if !strings.Contains(id, "/") && recordIDPattern.MatchString(id) {
				stateRecords[id] = obj
			}
		case strings.HasPrefix(obj.Key, dbSnapshotPrefix) && strings.HasSuffix(obj.Key, ".sql.gz"):
			id := strings.TrimSuffix(strings.TrimPrefix(obj.Key, dbSnapshotPrefix), ".sql.gz")
			if !strings.Contains(id, "/") && !strings.HasPrefix(id, "before-rollback-") && recordIDPattern.MatchString(id) {
				dbSnapshotIDs[id] = true
			}
		case strings.HasPrefix(obj.Key, archivePrefix):
			name := strings.TrimPrefix(obj.Key, archivePrefix)
			if strings.Contains(name, "/") {
				continue
			}
			if art, ok := parseArchiveArtifactName(name); ok {
				art.size = obj.Size
				art.lastModified = obj.LastModified
				artifacts = append(artifacts, art)
			}
		}
	}

	initialLocalIDs, err := s.history.ids()
	if err != nil {
		return report, err
	}
	knownIDs := maps.Clone(initialLocalIDs)

	if s.access != nil {
		if hasAccessState {
			data, err := s.store.getObject(ctx, stateAccessKey, maxStateJSONSize)
			if err != nil {
				report.SkippedInvalid++
				s.warn("download access state from OSS", "error", err)
			} else {
				var state accessState
				if err := json.Unmarshal(data, &state); err != nil {
					report.SkippedInvalid++
					s.warn("decode access state from OSS", "error", err)
				} else if added, err := s.access.merge(state); err != nil {
					report.SkippedInvalid++
					s.warn("merge access state from OSS", "error", err)
				} else {
					report.RestoredAccessUsers = added
				}
			}
		} else if data, ok, err := s.access.snapshotJSON(); err != nil {
			s.warn("encode local access state for OSS backup", "error", err)
		} else if ok {
			if err := s.store.putJSON(ctx, stateAccessKey, data); err != nil {
				s.warn("backup local access state to OSS", "error", err)
			} else {
				report.BackedUpAccess = true
			}
		}
	}

	stateIDs := make([]string, 0, len(stateRecords))
	for id := range stateRecords {
		stateIDs = append(stateIDs, id)
	}
	slices.Sort(stateIDs)

	for _, id := range stateIDs {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if knownIDs[id] {
			report.SkippedExisting++
			continue
		}
		obj := stateRecords[id]
		data, err := s.store.getObject(ctx, obj.Key, maxStateJSONSize)
		if err != nil {
			report.SkippedInvalid++
			s.warn("download deployment state from OSS", "key", obj.Key, "error", err)
			continue
		}
		var record deployment
		if err := json.Unmarshal(data, &record); err != nil {
			report.SkippedInvalid++
			s.warn("decode deployment state from OSS", "key", obj.Key, "error", err)
			continue
		}
		if err := validateDeployment(id, record); err != nil {
			report.SkippedInvalid++
			s.warn("ignore invalid deployment state from OSS", "key", obj.Key, "error", err)
			continue
		}
		if record.Status == "running" {
			ts := obj.LastModified.UTC()
			if ts.IsZero() {
				ts = time.Now().UTC()
			}
			record.Status = "interrupted"
			record.Message = "Deplyt 在完成确认前重启，请核实生产版本"
			record.Finished = &ts
		}
		if err := s.history.save(record); err != nil {
			return report, err
		}
		knownIDs[id] = true
		report.RestoredRecords++
	}

	for _, art := range artifacts {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if knownIDs[art.id] {
			if _, fromState := stateRecords[art.id]; !fromState {
				report.SkippedExisting++
			}
			continue
		}
		ts := art.lastModified.UTC()
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		status, message := "archived", reconstructedFromArchiveMessage
		if dbSnapshotIDs[art.id] {
			status, message = "succeeded", reconstructedFromSnapshotMessage
		}
		record := deployment{
			ID:           art.id,
			Kind:         art.kind,
			Format:       art.format,
			Status:       status,
			Message:      message,
			Name:         art.name,
			OriginalName: art.name,
			Object:       art.key,
			SHA256:       art.sha256,
			Archived:     true,
			Size:         art.size,
			Run:          art.run,
			Started:      ts,
			Finished:     &ts,
		}
		if err := validateDeployment(art.id, record); err != nil {
			report.SkippedInvalid++
			s.warn("ignore unrecoverable archive object", "key", art.key, "error", err)
			continue
		}
		if err := s.history.save(record); err != nil {
			return report, err
		}
		knownIDs[art.id] = true
		report.ReconstructedRecords++
	}

	localIDs := make([]string, 0, len(initialLocalIDs))
	for id := range initialLocalIDs {
		localIDs = append(localIDs, id)
	}
	slices.Sort(localIDs)

	for _, id := range localIDs {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if _, existsInOSS := stateRecords[id]; existsInOSS {
			continue
		}
		record, err := s.history.load(id)
		if err != nil {
			continue
		}
		if record.Message == reconstructedFromSnapshotMessage || record.Message == reconstructedFromArchiveMessage {
			continue
		}
		data, err := json.Marshal(record)
		if err != nil {
			s.warn("encode local deployment record for OSS backup", "deployment_id", id, "error", err)
			continue
		}
		if err := s.store.putJSON(ctx, stateDeploymentKey(id), data); err != nil {
			s.warn("backup local deployment record to OSS", "deployment_id", id, "error", err)
			continue
		}
		report.BackedUpRecords++
	}

	return report, nil
}

func (s *ossStateSyncer) handleSync(w http.ResponseWriter, r *http.Request, admin administrator) {
	if s == nil || s.store == nil {
		http.Error(w, "从 OSS 同步需要配置 OSS 归档凭证", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ossSyncTimeout)
	defer cancel()
	report, err := s.sync(ctx)
	if errors.Is(err, errOSSSyncInProgress) {
		http.Error(w, "正在从 OSS 同步部署记录，请稍候", http.StatusConflict)
		return
	}
	if err != nil {
		if s.logger != nil {
			s.logger.Error("manual OSS state sync failed", "user_id", admin.ID, "error", err)
		}
		http.Error(w, "无法从 OSS 同步部署记录，请确认 OSS 凭据已授予 deplyt/photolib/* 的 ListObjects 与 GetObject 权限", http.StatusBadGateway)
		return
	}
	if s.logger != nil {
		s.logger.Info("completed manual OSS state sync",
			"user_id", admin.ID,
			"scanned", report.ScannedObjects,
			"restored_records", report.RestoredRecords,
			"reconstructed_records", report.ReconstructedRecords,
			"restored_access_users", report.RestoredAccessUsers,
			"backed_up_records", report.BackedUpRecords,
			"backed_up_access", report.BackedUpAccess)
	}
	writeJSON(w, report)
}

func (s *ossStateSyncer) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}
