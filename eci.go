package main

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
)

const (
	eciBinaryName = "photolib-eci-linux-amd64"
	eciObjectKey  = archivePrefix + "eci/" + eciBinaryName
)

func registerECI(mux *http.ServeMux, cfg config, logger *slog.Logger) {
	if token := cfg.values["ECI_DEPLOY_TOKEN"]; token != "" {
		// A worker release never locks, switches or restarts the PhotoLib service.
		s := &relay{token: token, archive: cfg.archive.upload, logger: logger, maxSize: maxJARSize}
		mux.HandleFunc("POST /v1/deploy/photolib-eci", s.handleECI)
	}
}

func (s *relay) handleECI(w http.ResponseWriter, r *http.Request) {
	if !s.authorizedDeployToken(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "invalid deployment token", http.StatusUnauthorized)
		return
	}
	runID, commit := r.Header.Get("X-Deploy-Run-ID"), r.Header.Get("X-Deploy-Commit")
	expectedSum, err := hex.DecodeString(r.Header.Get("X-Artifact-SHA256"))
	if !runIDPattern.MatchString(runID) || !commitPattern.MatchString(commit) || err != nil || len(expectedSum) != sha256.Size {
		http.Error(w, "invalid workflow run ID, commit, or SHA-256", http.StatusBadRequest)
		return
	}
	if r.ContentLength > s.maxSize {
		http.Error(w, "artifact exceeds upload limit", http.StatusRequestEntityTooLarge)
		return
	}
	if !s.mu.TryLock() {
		http.Error(w, "another ECI upload is in progress", http.StatusConflict)
		return
	}
	defer s.mu.Unlock()
	logger := s.logger.With("run_id", runID, "commit", commit, "object", eciObjectKey)
	staged, stageErr := stageArtifact(http.MaxBytesReader(w, r.Body, s.maxSize), eciBinaryName, artifactFormatECI, expectedSum, s.maxSize, logger)
	if stageErr != nil {
		http.Error(w, stageErr.Error(), stageErr.status)
		return
	}
	defer staged.remove(logger)
	if _, err := staged.file.Seek(0, io.SeekStart); err != nil {
		logger.Error("rewind ECI worker", "error", err)
		http.Error(w, "cannot stage ECI worker", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), uploadTimeout)
	defer cancel()
	if err := s.archive(ctx, eciObjectKey, staged.sha256, staged.file); err != nil {
		logger.Error("publish ECI worker to OSS", "error", err)
		http.Error(w, "cannot publish ECI worker to OSS", http.StatusBadGateway)
		return
	}
	logger.Info("published ECI worker", "sha256", staged.sha256)
	writeJSON(w, map[string]string{"object": eciObjectKey, "sha256": staged.sha256})
}

func validECIWorker(file io.ReaderAt) bool {
	info, err := buildinfo.Read(file)
	if err != nil {
		return false
	}
	var targetOS, arch, mode string
	for _, s := range info.Settings {
		switch s.Key {
		case "GOOS":
			targetOS = s.Value
		case "GOARCH":
			arch = s.Value
		case "-buildmode":
			mode = s.Value
		}
	}
	return targetOS == "linux" && arch == "amd64" && (mode == "exe" || mode == "pie")
}
