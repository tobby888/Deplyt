package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

func testECILibrary(name string) []byte {
	header := make([]byte, 64)
	copy(header, "\x7fELF\x02\x01\x01")
	header[16], header[18], header[20], header[52] = 3, 62, 1, 64
	return append(header, name...)
}

func testECIJAR(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, name := range []string{
		"META-INF/MANIFEST.MF", "BOOT-INF/classes/static/index.html",
		"BOOT-INF/classes/native/windows-x86_64/photolib-image.dll",
		"BOOT-INF/classes/native/linux-x86_64/libphotolib-image.so",
		"BOOT-INF/classes/native/linux-x86_64/libvips-cpp.so.8.18.3",
		"BOOT-INF/classes/native/linux-x86_64/other.so",
	} {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(testECILibrary(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestECILibrariesPrivateAndContentAddressed(t *testing.T) {
	jar := testECIJAR(t)
	reader, err := zip.NewReader(bytes.NewReader(jar), int64(len(jar)))
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[string][]byte)
	for _, name := range []string{"libphotolib-image.so", "libvips-cpp.so.8.18.3"} {
		r, err := reader.Open("BOOT-INF/classes/native/linux-x86_64/" + name)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		want[fmt.Sprintf("/deplyt/photolib/eci/native/%x/%s", sha256.Sum256(data), name)] = data
	}
	client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-id", "test-secret")).
		WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			data, err := io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodPut || !bytes.Equal(want[r.URL.Path], data) ||
				r.Header.Get("x-oss-meta-sha256") != fmt.Sprintf("%x", sha256.Sum256(data)) ||
				r.Header.Get("Content-Type") != "application/octet-stream" ||
				r.Header.Get("x-oss-object-acl") != "private" || r.Header.Get("x-oss-forbid-overwrite") != "true" {
				t.Errorf("unexpected OSS PUT %s", r.URL.Path)
			}
			delete(want, r.URL.Path)
			if strings.HasSuffix(r.URL.Path, "/libvips-cpp.so.8.18.3") {
				return &http.Response{Request: r, StatusCode: http.StatusConflict,
					Header: http.Header{"Content-Type": {"application/xml"}},
					Body:   io.NopCloser(strings.NewReader("<Error><Code>FileAlreadyExists</Code></Error>"))}, nil
			}
			return &http.Response{Request: r, StatusCode: 200, Header: make(http.Header), Body: http.NoBody}, nil
		})}))
	a := jarArchive{bucket: "photolib-test", uploadClient: client}
	s := &relay{putECILibrary: a.putECILibrary}
	if err := s.uploadECILibraries(t.Context(), bytes.NewReader(jar), int64(len(jar))); err != nil || len(want) != 0 {
		t.Fatalf("missing %d libraries, err=%v", len(want), err)
	}
}

func TestECILibrarySources(t *testing.T) {
	jar := testECIJAR(t)
	digest := sha256.Sum256(jar)
	for _, kind := range []string{"edge", "direct", "manual", "switch", "rollback"} {
		t.Run(kind, func(t *testing.T) {
			done := make(chan struct{})
			s := &relay{
				token: testToken, history: history(t.TempDir()), logger: slog.New(slog.DiscardHandler), maxSize: maxJARSize,
				openObject: func(context.Context, string) (io.ReadCloser, error) {
					return io.NopCloser(bytes.NewReader(jar)), nil
				},
				archive:     func(context.Context, string, string, *os.File) error { return nil },
				downloadURL: func(context.Context, string) (string, error) { return "https://example.org/jar", nil },
				deploy:      func(context.Context, artifact, string, string, *slog.Logger) error { return nil },
				putECILibrary: func(context.Context, string, []byte) error {
					close(done)
					return errors.New("ECI prefix unavailable")
				},
			}
			w := httptest.NewRecorder()
			want := http.StatusNoContent
			switch kind {
			case "edge":
				body := fmt.Sprintf(`{"name":%q,"object":"deplyt/photolib/uploads/42-test.jar","runId":"42","format":"jar"}`, testJARName)
				r := httptest.NewRequest(http.MethodPost, "/v1/deploy/photolib", strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+testToken)
				r.Header.Set("Content-Type", "application/json")
				s.handleDeploy(w, r)
				want = http.StatusOK
			case "direct":
				s.handleDeploy(w, deploymentRequest(jar))
				want = http.StatusOK
			case "manual":
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(bytes.NewReader(jar))}, nil
				})}
				src := &ossArtifact{url: "https://example.org/jar", name: testJARName, checksum: digest[:]}
				s.handleOSS(src, client)(w, httptest.NewRequest("POST", "/", nil), consoleIdentity{})
			default:
				d := deployment{ID: strings.Repeat("a", 26), Status: "succeeded", Archived: true, Name: testJARName,
					Object: archivePrefix + testJARName, SHA256: hex.EncodeToString(digest[:])}
				if err := s.history.save(d); err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest("POST", "/", nil)
				r.SetPathValue("id", d.ID)
				s.handleActivateRecord(w, r, administrator{}, kind, kind == "switch")
			}
			if w.Code != want {
				t.Fatalf("main deployment failed: %d %s", w.Code, w.Body)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("missing ECI upload")
			}
		})
	}
}

func TestECILibrariesSkipLegacyJAR(t *testing.T) {
	jar := makeTestJAR(t)
	s := &relay{putECILibrary: func(context.Context, string, []byte) error { return errors.New("unexpected upload") }}
	if err := s.uploadECILibraries(t.Context(), bytes.NewReader(jar), int64(len(jar))); err != nil {
		t.Fatal(err)
	}
}
