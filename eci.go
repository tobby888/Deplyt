package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
)

const (
	eciBundleName = "photolib-eci-linux-amd64.tar.gz"
	eciObjectKey  = archivePrefix + "eci/" + eciBundleName
)

func registerECI(mux *http.ServeMux, cfg config, logger *slog.Logger) {
	if token := cfg.values["ECI_DEPLOY_TOKEN"]; token != "" {
		// A worker release never locks, switches or restarts the PhotoLib service.
		s := &relay{token: token, archive: cfg.archive.upload, logger: logger, maxSize: 64 << 20}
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
	staged, stageErr := stageArtifact(http.MaxBytesReader(w, r.Body, s.maxSize), eciBundleName, artifactFormatECI, expectedSum, s.maxSize, logger)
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

func validECIBundle(file io.Reader) bool {
	gz, err := gzip.NewReader(file)
	if err != nil {
		return false
	}
	defer gz.Close()
	required := map[string]bool{
		"photolib-eci": true, "ld-linux-x86-64.so.2": true, "libc.so.6": true, "libm.so.6": true,
		"libpthread.so.0": true, "libdl.so.2": true, "libresolv.so.2": true, "libstdc++.so.6": true, "libgcc_s.so.1": true,
	}
	// Bound the entire expanded stream, including tar headers and padding.
	stream := &io.LimitedReader{R: gz, N: (128 << 20) + 1}
	reader := tar.NewReader(stream)
	for {
		h, err := reader.Next()
		if err == io.EOF {
			break
		}
		// BSD tar's space-terminated USTAR fields are reported as FormatUnknown.
		if err != nil || (h.Format != tar.FormatUSTAR && h.Format != tar.FormatUnknown) ||
			h.Typeflag != tar.TypeReg || h.Linkname != "" || (h.Mode != 0644 && h.Mode != 0755) ||
			!required[h.Name] || h.Size <= 0 || h.Size > 64<<20 {
			return false
		}
		delete(required, h.Name)
		data := make([]byte, h.Size)
		if _, err := io.ReadFull(reader, data); err != nil {
			return false
		}
		if h.Name == "photolib-eci" {
			if !validECIWorker(bytes.NewReader(data)) {
				return false
			}
		} else if !validECILibrary(data) {
			return false
		}
	}
	// Read through the gzip checksum. Only zero padding may follow the tar.
	padding, err := io.ReadAll(stream)
	return err == nil && stream.N > 0 && len(required) == 0 && len(bytes.Trim(padding, "\x00")) == 0
}

func validECIWorker(file io.ReaderAt) bool {
	exe, err := elf.NewFile(file)
	if err != nil || exe.Class != elf.ELFCLASS64 || exe.Data != elf.ELFDATA2LSB ||
		exe.Machine != elf.EM_X86_64 || (exe.Type != elf.ET_EXEC && exe.Type != elf.ET_DYN) {
		return false
	}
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
