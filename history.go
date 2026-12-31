package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

var (
	recordIDPattern = regexp.MustCompile(`^[a-z2-7]{26,64}$`)
	commitPattern   = regexp.MustCompile(`^[a-fA-F0-9]{40}$`)
	sha256Pattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

type deployment struct {
	ID              string        `json:"id"`
	Kind            string        `json:"kind"`
	Format          string        `json:"format,omitempty"`
	Status          string        `json:"status"`
	Message         string        `json:"message,omitempty"`
	Name            string        `json:"name"`
	OriginalName    string        `json:"originalName"`
	Object          string        `json:"object"`
	SHA256          string        `json:"sha256"`
	Archived        bool          `json:"archived"`
	Size            int64         `json:"size"`
	Run             string        `json:"run"`
	Commit          string        `json:"commit,omitempty"`
	Operator        administrator `json:"operator"`
	Target          string        `json:"target,omitempty"`
	RestoreDatabase bool          `json:"restoreDatabase,omitempty"`
	Started         time.Time     `json:"started"`
	Finished        *time.Time    `json:"finished,omitempty"`
}

func (d deployment) effectiveFormat() string {
	if d.Format == artifactFormatNative {
		return artifactFormatNative
	}
	return artifactFormatJAR
}

type history string

func openHistory(values map[string]string) (history, error) {
	dir := values["DEPLOY_STATE_DIR"]
	if dir == "" {
		dir = os.Getenv("STATE_DIRECTORY")
	}
	if dir == "" {
		dir = "data"
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	store := history(dir)
	records, err := store.list()
	if err != nil {
		return "", err
	}
	for _, record := range records {
		if record.Status == "running" {
			if err := store.finish(record, "interrupted", "Deplyt 在完成确认前重启，请核实生产版本"); err != nil {
				return "", err
			}
		}
	}
	return store, nil
}

func (h history) save(record deployment) error {
	return writeStateJSON(filepath.Join(string(h), record.ID+".json"), record)
}

func writeStateJSON(path string, value any) error {
	directory := filepath.Dir(path)
	f, err := os.CreateTemp(directory, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := json.NewEncoder(f).Encode(value); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	// Windows does not support fsync on a directory opened by os.Open.
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func validateDeployment(id string, record deployment) error {
	format, formatOK := parseArtifactFormat(record.Format)
	directTransfer := (record.Kind == "oss" || record.Kind == "deploy") && !record.Archived && record.Object == ""
	if record.ID != id || !formatOK || !validArtifactName(format, record.Name) ||
		!sha256Pattern.MatchString(record.SHA256) || (!directTransfer && record.Object != archivePrefix+record.Name) {
		return fmt.Errorf("invalid deployment record %s", id)
	}
	return nil
}

func (h history) load(id string) (deployment, error) {
	if !recordIDPattern.MatchString(id) {
		return deployment{}, os.ErrNotExist
	}
	data, err := os.ReadFile(filepath.Join(string(h), id+".json"))
	if err != nil {
		return deployment{}, err
	}
	var record deployment
	if err := json.Unmarshal(data, &record); err != nil {
		return deployment{}, err
	}
	if err := validateDeployment(id, record); err != nil {
		return deployment{}, err
	}
	return record, nil
}

func (h history) ids() (map[string]bool, error) {
	files, err := os.ReadDir(string(h))
	if err != nil {
		return nil, err
	}
	existing := make(map[string]bool, len(files))
	for _, file := range files {
		id, ok := strings.CutSuffix(file.Name(), ".json")
		if file.IsDir() || !ok || !recordIDPattern.MatchString(id) {
			continue
		}
		existing[id] = true
	}
	return existing, nil
}

func (h history) list() ([]deployment, error) {
	files, err := os.ReadDir(string(h))
	if err != nil {
		return nil, err
	}
	records := make([]deployment, 0, len(files))
	for _, file := range files {
		id, ok := strings.CutSuffix(file.Name(), ".json")
		if file.IsDir() || !ok || !recordIDPattern.MatchString(id) {
			continue
		}
		record, err := h.load(id)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	slices.SortFunc(records, func(a, b deployment) int { return b.Started.Compare(a.Started) })
	return records, nil
}

func (h history) finish(record deployment, status, message string) error {
	now := time.Now().UTC()
	record.Status, record.Message, record.Finished = status, message, &now
	return h.save(record)
}

func (s *relay) saveRecord(record deployment) error {
	if err := s.history.save(record); err != nil {
		return err
	}
	s.mirrorRecord(record)
	return nil
}

func (s *relay) finishRecord(record deployment, status, message string) error {
	now := time.Now().UTC()
	record.Status, record.Message, record.Finished = status, message, &now
	return s.saveRecord(record)
}

func (s *relay) mirrorRecord(record deployment) {
	if s.putState == nil {
		return
	}
	data, err := json.Marshal(record)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("encode deployment state for OSS mirror", "deployment_id", record.ID, "error", err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ossStateWriteTimeout)
	defer cancel()
	if err := s.putState(ctx, stateDeploymentKey(record.ID), data); err != nil && s.logger != nil {
		s.logger.Warn("mirror deployment record to OSS", "deployment_id", record.ID, "error", err)
	}
}

func (s *relay) handleHistory(w http.ResponseWriter, _ *http.Request, _ administrator) {
	records, err := s.history.list()
	if err != nil {
		s.logger.Error("load deployment history", "error", err)
		http.Error(w, "无法读取部署记录", http.StatusInternalServerError)
		return
	}
	writeJSON(w, records)
}

func (s *relay) handleRollback(w http.ResponseWriter, r *http.Request, admin administrator) {
	s.handleActivateRecord(w, r, admin, "rollback", false)
}

func (s *relay) handleSwitch(w http.ResponseWriter, r *http.Request, admin administrator) {
	s.handleActivateRecord(w, r, admin, "switch", true)
}

func (s *relay) handleActivateRecord(w http.ResponseWriter, r *http.Request, admin administrator, kind string, allowArchived bool) {
	if !s.mu.TryLock() {
		http.Error(w, "已有部署或回滚正在进行", http.StatusConflict)
		return
	}
	defer s.mu.Unlock()

	target, err := s.history.load(r.PathValue("id"))
	eligible := err == nil && target.Archived && (target.Status == "succeeded" || (allowArchived && target.Status == "archived"))
	if errors.Is(err, os.ErrNotExist) || (err == nil && !eligible) {
		if allowArchived {
			http.Error(w, "找不到可切换的 OSS 归档版本", http.StatusNotFound)
		} else {
			http.Error(w, "找不到已验证成功的 OSS 版本", http.StatusNotFound)
		}
		return
	}
	if err != nil {
		s.logger.Error("load activation target", "kind", kind, "error", err)
		http.Error(w, "无法读取目标版本", http.StatusInternalServerError)
		return
	}
	if s.downloadURL == nil {
		http.Error(w, "切换或回滚需要配置 OSS 归档凭证", http.StatusServiceUnavailable)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	var options struct {
		RestoreDatabase bool `json:"restoreDatabase"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		body := http.MaxBytesReader(w, r.Body, 1024)
		if err := json.NewDecoder(body).Decode(&options); err != nil {
			http.Error(w, "无效的操作参数", http.StatusBadRequest)
			return
		}
	}
	if options.RestoreDatabase && target.Status != "succeeded" {
		http.Error(w, "仅已上线过的版本包含部署前数据库快照，无法同步回滚数据库", http.StatusBadRequest)
		return
	}

	record := target
	record.ID, record.Kind, record.Format, record.Status = strings.ToLower(rand.Text()), kind, target.effectiveFormat(), "running"
	record.Message = ""
	record.Operator, record.Target, record.RestoreDatabase = admin, target.ID, options.RestoreDatabase
	record.Started, record.Finished = time.Now().UTC(), nil
	if err := s.saveRecord(record); err != nil {
		s.logger.Error("create activation record", "kind", kind, "error", err)
		http.Error(w, "无法保存部署记录", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deployTimeout)
	defer cancel()
	s.publishECILibraries(record, nil)
	if !s.apply(w, ctx, record) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *relay) apply(w http.ResponseWriter, ctx context.Context, record deployment) bool {
	return s.applyWithFile(w, ctx, record, nil)
}

func (s *relay) applyWithFile(w http.ResponseWriter, ctx context.Context, record deployment, localFile *os.File) bool {
	format := record.effectiveFormat()
	logger := s.logger.With("deployment_id", record.ID, "run_id", record.Run, "object", record.Object, "format", format, "restore_db", record.RestoreDatabase)
	restoreFrom := ""
	if record.RestoreDatabase {
		restoreFrom = record.Target
	}
	err := s.activateWithOptions(ctx, artifact{name: record.Name, format: format, key: record.Object, sha256: record.SHA256, file: localFile}, record.ID, restoreFrom, logger)
	return s.finishDeployment(w, record, err, logger)
}

func (s *relay) finishDeployment(w http.ResponseWriter, record deployment, err error, logger *slog.Logger) bool {
	status, message := "succeeded", ""
	if err != nil {
		logger.Error("production deployment failed", "error", err)
		status, message = "failed", "生产切换未获确认，请查看 Deplyt 日志"
	}
	now := time.Now().UTC()
	record.Status, record.Message, record.Finished = status, message, &now
	if err := s.saveRecord(record); err != nil {
		logger.Error("save deployment result", "error", err)
		http.Error(w, "无法保存部署结果，请查看 Deplyt 日志", http.StatusInternalServerError)
		return false
	}
	if status == "failed" {
		http.Error(w, message, http.StatusBadGateway)
		return false
	}
	logger.Info("production deployment succeeded")
	if s.notifySuccess != nil {
		s.notifySuccess(record)
	}
	return true
}
