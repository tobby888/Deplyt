package main

import (
	"archive/zip"
	"bytes"
	"context"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Keep optional ECI uploads off the production deploy path. Reopen the staging
// file before its caller removes it. Historical switches only have an OSS key.
func (s *relay) publishECILibraries(record deployment, staged *os.File) {
	if s.putECILibrary == nil || record.effectiveFormat() != artifactFormatJAR {
		return
	}
	logger := s.logger.With("deployment_id", record.ID)
	var file *os.File
	if staged != nil {
		var err error
		file, err = os.Open(staged.Name())
		if err != nil {
			logger.Warn("open JAR for ECI libraries", "error", err)
			return
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		size := record.Size
		if file != nil {
			defer file.Close()
		} else {
			source, err := s.openObject(ctx, record.Object)
			if err != nil {
				logger.Warn("read archived JAR for ECI libraries", "error", err)
				return
			}
			// history.load already validates the stored hex digest.
			sum, _ := hex.DecodeString(record.SHA256)
			jar, stageErr := stageArtifact(source, record.Name, artifactFormatJAR, sum, s.maxSize, logger)
			_ = source.Close()
			if stageErr != nil {
				logger.Warn("verify archived JAR for ECI libraries", "error", stageErr)
				return
			}
			defer jar.remove(logger)
			file, size = jar.file, jar.size
		}
		if err := s.uploadECILibraries(ctx, file, size); err != nil {
			logger.Warn("publish ECI libraries", "error", err)
		}
	}()
}

func (s *relay) uploadECILibraries(ctx context.Context, jar io.ReaderAt, size int64) error {
	const prefix = "BOOT-INF/classes/native/linux-x86_64/"
	const maxSize = 64 << 20
	reader, err := zip.NewReader(jar, size)
	if err != nil {
		return err
	}
	entries := make(map[string]*zip.File)
	for _, entry := range reader.File {
		name, ok := strings.CutPrefix(entry.Name, prefix)
		if !ok || (name != "libphotolib-image.so" && name != "libvips-cpp.so.8.18.3") {
			continue
		}
		if entries[name] != nil || !entry.Mode().IsRegular() || entry.UncompressedSize64 > maxSize {
			return fmt.Errorf("invalid ECI library entry %s", name)
		}
		entries[name] = entry
	}
	if len(entries) != 2 {
		return nil // Older PhotoLib releases do not carry this pair.
	}
	for name, entry := range entries {
		r, err := entry.Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(r, maxSize+1))
		_ = r.Close()
		if err != nil {
			return err
		}
		if len(data) > maxSize {
			return errors.New("ECI library exceeds size limit")
		}
		if !validECILibrary(data) {
			return fmt.Errorf("invalid x86-64 shared library %s", name)
		}
		if err := s.putECILibrary(ctx, name, data); err != nil {
			return err
		}
	}
	return nil
}

func validECILibrary(data []byte) bool {
	lib, err := elf.NewFile(bytes.NewReader(data))
	return err == nil && lib.Class == elf.ELFCLASS64 && lib.Data == elf.ELFDATA2LSB &&
		lib.Machine == elf.EM_X86_64 && lib.Type == elf.ET_DYN
}
