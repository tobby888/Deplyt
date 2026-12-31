package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	artifactFormatJAR    = "jar"
	artifactFormatNative = "native"
	artifactFormatECI    = "eci"
)

var (
	jarNamePattern     = regexp.MustCompile(`^photolib-backend-[A-Za-z0-9][A-Za-z0-9._+-]{0,159}\.jar$`)
	nativeNamePattern  = regexp.MustCompile(`^photolib-native-[A-Za-z0-9][A-Za-z0-9._+-]{0,159}\.tar\.gz$`)
	uploadEntryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,199}$`)
	bundleEntryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	runIDPattern       = regexp.MustCompile(`^[0-9]{1,20}$`)
)

type artifact struct {
	name   string
	format string
	sha256 string
	key    string
	file   *os.File
	size   int64
}

func (a artifact) effectiveFormat() string {
	if a.format == artifactFormatNative {
		return artifactFormatNative
	}
	return artifactFormatJAR
}

func parseArtifactFormat(raw string) (string, bool) {
	switch strings.TrimSpace(raw) {
	case "", artifactFormatJAR:
		return artifactFormatJAR, true
	case artifactFormatNative:
		return artifactFormatNative, true
	default:
		return "", false
	}
}

func parseDeployActivate(raw string) (bool, bool) {
	switch strings.TrimSpace(raw) {
	case "", "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func validArtifactName(format, name string) bool {
	if format == artifactFormatNative {
		return nativeNamePattern.MatchString(name)
	}
	return jarNamePattern.MatchString(name)
}

func validDeployOSSObject(format, key string) bool {
	if strings.Contains(key, "..") || strings.ContainsAny(key, "\\ \t\r\n\x00") {
		return false
	}
	suffix := ".jar"
	if format == artifactFormatNative {
		suffix = ".tar.gz"
	}
	if entry, ok := strings.CutPrefix(key, uploadStagingPrefix); ok {
		return !strings.Contains(entry, "/") && strings.HasSuffix(entry, suffix) && uploadEntryPattern.MatchString(entry)
	}
	if entry, ok := strings.CutPrefix(key, archivePrefix); ok {
		return !strings.Contains(entry, "/") && validArtifactName(format, entry)
	}
	return false
}

type relay struct {
	token            string
	maxSize          int64
	logger           *slog.Logger
	localDeploy      bool
	archive          func(context.Context, string, string, *os.File) error
	putECILibrary    func(context.Context, string, []byte) error
	downloadURL      func(context.Context, string) (string, error)
	uploadURL        func(context.Context, string) (string, error)
	presignUploadURL func(context.Context, string, string) (string, error)
	openObject       func(context.Context, string) (io.ReadCloser, error)
	copyArchive      func(context.Context, string, string, string) error
	deleteObject     func(context.Context, string) error
	putState         func(context.Context, string, []byte) error
	deploy           func(context.Context, artifact, string, string, *slog.Logger) error
	deployWithDBSync func(context.Context, artifact, string, string, dbSyncOptions, *slog.Logger) error
	notifySuccess    func(deployment)
	mu               sync.Mutex
	history          history
}

func (s *relay) authorizedDeployToken(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	presented, expected := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(s.token))
	return ok && subtle.ConstantTimeCompare(presented[:], expected[:]) == 1
}

func (s *relay) handleUploadURL(w http.ResponseWriter, r *http.Request) {
	if !s.authorizedDeployToken(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "invalid deployment token", http.StatusUnauthorized)
		return
	}
	if s.presignUploadURL == nil {
		http.Error(w, "OSS archive credentials are not configured", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Name   string `json:"name"`
		Format string `json:"format"`
		RunID  string `json:"runId"`
	}
	body := http.MaxBytesReader(w, r.Body, 16<<10)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		http.Error(w, "invalid upload URL request", http.StatusBadRequest)
		return
	}
	format, formatOK := parseArtifactFormat(req.Format)
	if !formatOK || !validArtifactName(format, req.Name) || !runIDPattern.MatchString(req.RunID) {
		http.Error(w, "invalid artifact metadata or workflow run ID", http.StatusBadRequest)
		return
	}
	ext := ".jar"
	if format == artifactFormatNative {
		ext = ".tar.gz"
	}
	key := fmt.Sprintf("%s%s-%s%s", uploadStagingPrefix, req.RunID, strings.ToLower(rand.Text()), ext)
	contentType := archiveContentType(key)
	uploadURL, err := s.presignUploadURL(r.Context(), key, contentType)
	if err != nil {
		s.logger.Error("sign OSS edge upload URL", "key", key, "error", err)
		http.Error(w, "cannot sign OSS upload URL", http.StatusBadGateway)
		return
	}
	writeJSON(w, struct {
		Object           string `json:"object"`
		UploadURL        string `json:"uploadUrl"`
		ContentType      string `json:"contentType"`
		ExpiresInSeconds int64  `json:"expiresInSeconds"`
	}{
		Object:           key,
		UploadURL:        uploadURL,
		ContentType:      contentType,
		ExpiresInSeconds: int64(ossUploadURLTTL / time.Second),
	})
}

func (s *relay) handleDeploy(w http.ResponseWriter, r *http.Request) {
	if !s.authorizedDeployToken(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "invalid deployment token", http.StatusUnauthorized)
		return
	}
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mediaType == "application/json" {
		s.handleOSSObjectDeploy(w, r)
		return
	}
	name := r.Header.Get("X-Artifact-Name")
	format, formatOK := parseArtifactFormat(r.Header.Get("X-Artifact-Format"))
	activate, activateOK := parseDeployActivate(r.Header.Get("X-Deploy-Activate"))
	runID := r.Header.Get("X-Deploy-Run-ID")
	expectedSum, err := hex.DecodeString(r.Header.Get("X-Artifact-SHA256"))
	if !formatOK || !activateOK || !validArtifactName(format, name) || !runIDPattern.MatchString(runID) || err != nil || len(expectedSum) != sha256.Size {
		http.Error(w, "invalid artifact metadata, SHA-256, or workflow run ID", http.StatusBadRequest)
		return
	}
	if !activate && s.archive == nil {
		http.Error(w, "archiving without activation requires OSS archive credentials", http.StatusServiceUnavailable)
		return
	}
	commit := r.Header.Get("X-Deploy-Commit")
	if commit != "" && !commitPattern.MatchString(commit) {
		http.Error(w, "invalid commit SHA", http.StatusBadRequest)
		return
	}
	if r.ContentLength > s.maxSize {
		http.Error(w, "artifact exceeds upload limit", http.StatusRequestEntityTooLarge)
		return
	}
	if !s.mu.TryLock() {
		http.Error(w, "another deployment is in progress", http.StatusConflict)
		return
	}
	defer s.mu.Unlock()
	logger := s.logger.With("run_id", runID, "artifact", name, "format", format, "activate", activate)

	staged, stageErr := stageArtifact(http.MaxBytesReader(w, r.Body, s.maxSize), name, format, expectedSum, s.maxSize, logger)
	if stageErr != nil {
		http.Error(w, stageErr.Error(), stageErr.status)
		return
	}
	defer staged.remove(logger)
	if r.Context().Err() != nil {
		return
	}
	if s.publish(w, r.Context(), staged, runID, commit, administrator{}, activate) {
		if activate {
			_, _ = io.WriteString(w, "PhotoLib deployed\n")
		} else {
			_, _ = io.WriteString(w, "PhotoLib artifact archived\n")
		}
	}
}

func (s *relay) handleOSSObjectDeploy(w http.ResponseWriter, r *http.Request) {
	if s.openObject == nil {
		http.Error(w, "OSS archive credentials are not configured", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Object   string `json:"object"`
		Name     string `json:"name"`
		Format   string `json:"format"`
		RunID    string `json:"runId"`
		Commit   string `json:"commit"`
		Activate *bool  `json:"activate"`
		SHA256   string `json:"sha256"`
	}
	body := http.MaxBytesReader(w, r.Body, 16<<10)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		http.Error(w, "invalid deployment request", http.StatusBadRequest)
		return
	}
	format, formatOK := parseArtifactFormat(req.Format)
	if !formatOK || !validArtifactName(format, req.Name) || !runIDPattern.MatchString(req.RunID) || !validDeployOSSObject(format, req.Object) {
		http.Error(w, "invalid OSS object, artifact metadata, or workflow run ID", http.StatusBadRequest)
		return
	}
	if req.Commit != "" && !commitPattern.MatchString(req.Commit) {
		http.Error(w, "invalid commit SHA", http.StatusBadRequest)
		return
	}
	var expectedSum []byte
	if req.SHA256 != "" {
		var err error
		expectedSum, err = hex.DecodeString(strings.TrimSpace(req.SHA256))
		if err != nil || len(expectedSum) != sha256.Size {
			http.Error(w, "invalid artifact SHA-256", http.StatusBadRequest)
			return
		}
	}
	activate := true
	if req.Activate != nil {
		activate = *req.Activate
	}
	if !s.mu.TryLock() {
		http.Error(w, "another deployment is in progress", http.StatusConflict)
		return
	}
	defer s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deployTimeout)
	defer cancel()
	logger := s.logger.With("run_id", req.RunID, "artifact", req.Name, "format", format, "activate", activate, "source_object", req.Object)

	reader, err := s.openObject(ctx, req.Object)
	if err != nil {
		logger.Error("read artifact from OSS", "error", err)
		http.Error(w, "cannot read artifact from OSS", http.StatusBadGateway)
		return
	}
	staged, stageErr := stageArtifact(reader, req.Name, format, expectedSum, s.maxSize, logger)
	_ = reader.Close()
	if stageErr != nil {
		if strings.HasPrefix(req.Object, uploadStagingPrefix) && s.deleteObject != nil {
			if err := s.deleteObject(ctx, req.Object); err != nil {
				logger.Warn("remove invalid staged OSS upload", "error", err)
			}
		}
		http.Error(w, stageErr.Error(), stageErr.status)
		return
	}
	defer staged.remove(logger)

	id := strings.ToLower(rand.Text())
	archiveName := fmt.Sprintf("photolib-backend-%s-%s-%s.jar", req.RunID, id, staged.sha256)
	if format == artifactFormatNative {
		archiveName = fmt.Sprintf("photolib-native-%s-%s-%s.tar.gz", req.RunID, id, staged.sha256)
	}
	archiveKey := archivePrefix + archiveName
	record := deployment{
		ID: id, Kind: "deploy", Format: format, Status: "running", Run: req.RunID, Commit: strings.ToLower(req.Commit),
		Name: archiveName, OriginalName: staged.name, Object: archiveKey,
		SHA256: staged.sha256, Size: staged.size, Started: time.Now().UTC(),
	}
	logger = logger.With("deployment_id", id, "sha256", staged.sha256, "object", archiveKey)
	if err := s.saveRecord(record); err != nil {
		logger.Error("create deployment record", "error", err)
		http.Error(w, "cannot save deployment record", http.StatusInternalServerError)
		return
	}
	if req.Object != archiveKey {
		var archiveErr error
		if s.copyArchive != nil {
			archiveErr = s.copyArchive(ctx, req.Object, archiveKey, staged.sha256)
		} else if s.archive != nil {
			if _, err := staged.file.Seek(0, io.SeekStart); err != nil {
				archiveErr = err
			} else {
				archiveErr = s.archive(ctx, archiveKey, staged.sha256, staged.file)
			}
		} else {
			archiveErr = errors.New("OSS archive handler is not configured")
		}
		if archiveErr != nil {
			logger.Error("archive uploaded OSS artifact", "error", archiveErr)
			if err := s.finishRecord(record, "failed", "OSS 归档未获确认"); err != nil {
				logger.Error("save archive failure", "error", err)
			}
			http.Error(w, "cannot archive artifact in OSS", http.StatusBadGateway)
			return
		}
		if strings.HasPrefix(req.Object, uploadStagingPrefix) && s.deleteObject != nil {
			if err := s.deleteObject(ctx, req.Object); err != nil {
				logger.Warn("remove temporary OSS upload object", "error", err)
			}
		}
	}
	record.Archived = true
	s.publishECILibraries(record, staged.file)
	if !activate {
		if err := s.finishRecord(record, "archived", ""); err != nil {
			logger.Error("save archived status", "error", err)
			http.Error(w, "cannot save archive status", http.StatusInternalServerError)
			return
		}
		logger.Info("OSS artifact verified, hashed, and archived without activation")
		writeJSON(w, map[string]any{
			"id":     record.ID,
			"status": "archived",
			"format": record.Format,
			"object": record.Object,
			"sha256": record.SHA256,
			"size":   record.Size,
		})
		return
	}
	if err := s.saveRecord(record); err != nil {
		logger.Error("record OSS archive", "error", err)
		http.Error(w, "cannot save archive status", http.StatusInternalServerError)
		return
	}
	var localFile *os.File
	if s.localDeploy {
		localFile = staged.file
	}
	if !s.applyWithFile(w, ctx, record, localFile) {
		return
	}
	writeJSON(w, map[string]any{
		"id":     record.ID,
		"status": "succeeded",
		"format": record.Format,
		"object": record.Object,
		"sha256": record.SHA256,
		"size":   record.Size,
	})
}

type stagingError struct {
	message string
	status  int
}

func (e *stagingError) Error() string { return e.message }

func stageArtifact(source io.Reader, name, format string, expectedSum []byte, maxSize int64, logger *slog.Logger) (artifact, *stagingError) {
	pattern := "deplyt-*.jar"
	if format == artifactFormatNative || format == artifactFormatECI {
		pattern = "deplyt-*.tar.gz"
	}
	file, err := os.CreateTemp("", pattern)
	if err != nil {
		logger.Error("create temporary file", "error", err)
		return artifact{}, &stagingError{"cannot stage artifact on relay", http.StatusInternalServerError}
	}
	staged := artifact{name: name, format: format, file: file}
	accepted := false
	defer func() {
		if !accepted {
			staged.remove(logger)
		}
	}()

	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(source, maxSize+1))
	var tooLarge *http.MaxBytesError
	if size > maxSize || errors.As(err, &tooLarge) {
		return artifact{}, &stagingError{"artifact exceeds upload limit", http.StatusRequestEntityTooLarge}
	}
	if err != nil {
		var fileError *os.PathError
		if errors.As(err, &fileError) {
			logger.Error("write temporary artifact", "error", err)
			return artifact{}, &stagingError{"cannot stage artifact on relay", http.StatusInternalServerError}
		}
		return artifact{}, &stagingError{"incomplete artifact transfer", http.StatusBadRequest}
	}
	actualSum := hash.Sum(nil)
	if len(expectedSum) > 0 && subtle.ConstantTimeCompare(actualSum, expectedSum) != 1 {
		return artifact{}, &stagingError{"artifact SHA-256 mismatch", http.StatusUnprocessableEntity}
	}
	switch format {
	case artifactFormatECI:
		if !validECIBundle(io.NewSectionReader(file, 0, size)) {
			return artifact{}, &stagingError{"invalid PhotoLib ECI runtime bundle", http.StatusUnprocessableEntity}
		}
	case artifactFormatNative:
		if err := validateNativeBundle(file); err != nil {
			logger.Warn("invalid PhotoLib native bundle", "error", err)
			return artifact{}, &stagingError{"invalid PhotoLib native bundle", http.StatusUnprocessableEntity}
		}
	default:
		if err := validateJAR(file, size); err != nil {
			logger.Warn("invalid PhotoLib JAR", "error", err)
			return artifact{}, &stagingError{"invalid PhotoLib JAR", http.StatusUnprocessableEntity}
		}
	}
	staged.sha256 = hex.EncodeToString(actualSum)
	staged.size = size
	accepted = true
	return staged, nil
}

func (a artifact) remove(logger *slog.Logger) {
	_ = a.file.Close()
	if err := os.Remove(a.file.Name()); err != nil {
		logger.Warn("remove temporary artifact", "error", err)
	}
}

func (s *relay) publish(w http.ResponseWriter, ctx context.Context, staged artifact, runID, commit string, operator administrator, activate bool) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deployTimeout)
	defer cancel()
	id := strings.ToLower(rand.Text())
	kind, source := "deploy", runID
	if runID == "" {
		kind, source = "oss", "oss"
	}
	format := staged.effectiveFormat()
	name := fmt.Sprintf("photolib-backend-%s-%s-%s.jar", source, id, staged.sha256)
	if format == artifactFormatNative {
		name = fmt.Sprintf("photolib-native-%s-%s-%s.tar.gz", source, id, staged.sha256)
	}
	record := deployment{
		ID: id, Kind: kind, Format: format, Status: "running", Run: runID, Commit: strings.ToLower(commit),
		Name: name, OriginalName: staged.name, Operator: operator,
		SHA256: staged.sha256, Size: staged.size, Started: time.Now().UTC(),
	}
	if s.archive != nil {
		record.Object = archivePrefix + name
	}
	logger := s.logger.With("deployment_id", id, "run_id", runID, "user_id", operator.ID, "format", format, "activate", activate)
	if _, err := staged.file.Seek(0, io.SeekStart); err != nil {
		logger.Error("rewind staged artifact", "error", err)
		http.Error(w, "cannot stage artifact on relay", http.StatusInternalServerError)
		return false
	}
	if err := s.saveRecord(record); err != nil {
		logger.Error("create deployment record", "error", err)
		http.Error(w, "cannot save deployment record", http.StatusInternalServerError)
		return false
	}
	if s.archive == nil {
		if !activate {
			http.Error(w, "archiving without activation requires OSS archive credentials", http.StatusServiceUnavailable)
			return false
		}
		staged.name = name
		err := s.deploy(ctx, staged, record.ID, "", logger)
		return s.finishDeployment(w, record, err, logger)
	}
	if err := s.archive(ctx, record.Object, staged.sha256, staged.file); err != nil {
		logger.Error("archive artifact in OSS", "error", err)
		if err := s.finishRecord(record, "failed", "OSS 归档未获确认"); err != nil {
			logger.Error("save archive failure", "error", err)
		}
		http.Error(w, "cannot archive artifact in OSS", http.StatusBadGateway)
		return false
	}
	record.Archived = true
	s.publishECILibraries(record, staged.file)
	if !activate {
		if err := s.finishRecord(record, "archived", ""); err != nil {
			logger.Error("save archived status", "error", err)
			http.Error(w, "cannot save archive status", http.StatusInternalServerError)
			return false
		}
		logger.Info("artifact archived in OSS without activation")
		return true
	}
	if err := s.saveRecord(record); err != nil {
		logger.Error("record OSS archive", "error", err)
		http.Error(w, "cannot save archive status", http.StatusInternalServerError)
		return false
	}
	var localFile *os.File
	if s.localDeploy {
		localFile = staged.file
	}
	return s.applyWithFile(w, ctx, record, localFile)
}

func (s *relay) activate(ctx context.Context, jar artifact, stageID string, logger *slog.Logger) error {
	return s.activateWithOptions(ctx, jar, stageID, "", logger)
}

func (s *relay) activateWithOptions(ctx context.Context, jar artifact, stageID, restoreDBFrom string, logger *slog.Logger) error {
	var downloadURL string
	if jar.file == nil {
		if s.downloadURL == nil {
			return errors.New("OSS archive credentials are not configured")
		}
		var err error
		downloadURL, err = s.downloadURL(ctx, jar.key)
		if err != nil {
			return errors.New("cannot sign OSS download")
		}
	}
	var opts dbSyncOptions
	if s.uploadURL != nil {
		snapshotURL, err := s.uploadURL(ctx, dbSnapshotKey(stageID))
		if err != nil {
			return errors.New("cannot sign OSS database snapshot upload")
		}
		opts.snapshotUploadURL = snapshotURL
	}
	if restoreDBFrom != "" {
		opts.restoreFrom = restoreDBFrom
		restoreURL, err := s.downloadURL(ctx, dbSnapshotKey(restoreDBFrom))
		if err != nil {
			return errors.New("cannot sign OSS database snapshot download")
		}
		opts.restoreDownloadURL = restoreURL
		if s.uploadURL != nil {
			beforeRollbackURL, err := s.uploadURL(ctx, dbBeforeRollbackKey(stageID))
			if err != nil {
				return errors.New("cannot sign OSS pre-rollback snapshot upload")
			}
			opts.beforeRollbackUploadURL = beforeRollbackURL
		}
	}
	if opts.hasAny() && s.deployWithDBSync != nil {
		return s.deployWithDBSync(ctx, jar, stageID, downloadURL, opts, logger)
	}
	return s.deploy(ctx, jar, stageID, downloadURL, logger)
}

func validateJAR(file io.ReaderAt, size int64) error {
	reader, err := zip.NewReader(file, size)
	if err != nil {
		return err
	}
	// Match PhotoLib CI's artifact checks and require a JAR manifest.
	required := map[string]bool{
		"META-INF/MANIFEST.MF":                                      false,
		"BOOT-INF/classes/static/index.html":                        false,
		"BOOT-INF/classes/native/linux-x86_64/libphotolib-image.so": false,
		"BOOT-INF/classes/native/windows-x86_64/photolib-image.dll": false,
	}
	for _, entry := range reader.File {
		if seen, needed := required[entry.Name]; needed {
			if seen || !entry.Mode().IsRegular() || entry.UncompressedSize64 == 0 {
				return fmt.Errorf("invalid JAR entry %s", entry.Name)
			}
			required[entry.Name] = true
		}
	}
	for name, seen := range required {
		if !seen {
			return fmt.Errorf("missing JAR entry %s", name)
		}
	}
	return nil
}

func validateNativeBundle(file *os.File) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()

	// Only the executable is mandatory. GraalVM emits companion JDK libraries (*.so) solely for the
	// native code the image really reaches, so their set changes with PhotoLib itself (PhotoLib #214
	// dropped AWT fonts / ImageIO JPEG and with them libfontmanager.so, libjavajpeg.so and liblcms.so).
	// PhotoLib CI checks that every companion library's unversioned DT_NEEDED dependencies ship in
	// the bundle; here every entry must still be a regular, non-empty photolib or *.so file.
	required := map[string]bool{
		"photolib": false,
	}
	seen := make(map[string]bool)
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			return fmt.Errorf("unexpected non-regular tar entry %s", header.Name)
		}
		name := header.Name
		if !bundleEntryPattern.MatchString(name) || strings.Contains(name, "..") {
			return fmt.Errorf("invalid native bundle entry %s", name)
		}
		if name != "photolib" && !strings.HasSuffix(name, ".so") && !strings.Contains(name, ".so.") {
			return fmt.Errorf("unexpected native bundle entry %s", name)
		}
		if seen[name] || header.Size <= 0 {
			return fmt.Errorf("invalid native bundle entry %s", name)
		}
		seen[name] = true
		if name == "photolib" {
			var magic [4]byte
			if _, err := io.ReadFull(reader, magic[:]); err != nil {
				return fmt.Errorf("read photolib ELF header: %w", err)
			}
			if !bytes.Equal(magic[:], []byte{0x7f, 'E', 'L', 'F'}) {
				return errors.New("photolib entry is not an ELF binary")
			}
		}
		if _, needed := required[name]; needed {
			required[name] = true
		}
	}
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	for name, present := range required {
		if !present {
			return fmt.Errorf("missing native bundle entry %s", name)
		}
	}
	return nil
}
