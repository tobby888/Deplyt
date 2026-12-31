package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

const eciTestToken = "independent-eci-deployment-token-for-tests"

func eciRequest(binary []byte) *http.Request {
	r := deploymentRequest(binary)
	r.URL.Path = "/v1/deploy/photolib-eci"
	r.Header.Del("X-Artifact-Name")
	r.Header.Set("Authorization", "Bearer "+eciTestToken)
	r.Header.Set("X-Deploy-Commit", strings.Repeat("b", 40))
	return r
}

func testECIWorker(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\nfunc main() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "worker")
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", bin, src)
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build test worker: %v: %s", err, out)
	}
	binary, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return binary
}

func testECIBundle(t *testing.T, worker []byte, change func(*tar.Header, []byte)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"ld-linux-x86-64.so.2", "libc.so.6", "libm.so.6", "libpthread.so.0",
		"libdl.so.2", "libresolv.so.2", "libstdc++.so.6", "libgcc_s.so.1", "photolib-eci"} {
		data := testECILibrary(name)
		if name == "photolib-eci" {
			data = worker
		}
		h := tar.Header{Name: name, Size: int64(len(data)), Mode: 0755, Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}
		if change != nil {
			change(&h, data)
		}
		if h.Name == "" {
			continue
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write(data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestECIPublishesOnlyVerifiedWorkerToPrivateOSS(t *testing.T) {
	worker := testECIWorker(t)
	bundle := testECIBundle(t, worker, nil)
	request := eciRequest(bundle)
	request.Header.Set("X-Artifact-Name", "../../other")
	puts := 0
	client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
		WithEndpoint("https://oss-cn-hangzhou-internal.aliyuncs.com").
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret")).
		WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			puts++
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, bundle) || r.Method != http.MethodPut ||
				r.URL.Host != "photolib-test.oss-cn-hangzhou-internal.aliyuncs.com" ||
				r.URL.Path != "/deplyt/photolib/eci/photolib-eci-linux-amd64.tar.gz" ||
				r.Header.Get("Content-Type") != "application/gzip" ||
				r.Header.Get("x-oss-meta-sha256") != request.Header.Get("X-Artifact-SHA256") ||
				r.Header.Get("x-oss-object-acl") != "private" || r.Header.Get("x-oss-forbid-overwrite") != "" {
				t.Errorf("unexpected OSS request: %s %s", r.Method, r.URL)
			}
			if puts == 2 {
				return &http.Response{StatusCode: http.StatusForbidden, Request: r, Header: make(http.Header), Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
		})}))
	cfg := config{values: map[string]string{"ECI_DEPLOY_TOKEN": eciTestToken},
		archive: jarArchive{bucket: "photolib-test", productionClient: client, useProductionForServer: true}}
	mux := http.NewServeMux()
	registerECI(mux, cfg, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, request)
	if w.Code != http.StatusOK || puts != 1 {
		t.Fatalf("got %d, %d PUTs: %s", w.Code, puts, w.Body)
	}

	w = httptest.NewRecorder()
	wrongArch := bytes.ReplaceAll(worker, []byte("GOARCH=amd64"), []byte("GOARCH=arm64"))
	mux.ServeHTTP(w, eciRequest(testECIBundle(t, wrongArch, nil)))
	if w.Code != http.StatusUnprocessableEntity || puts != 1 {
		t.Fatalf("wrong architecture reached OSS: status=%d, PUTs=%d", w.Code, puts)
	}

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, eciRequest(bundle))
	if w.Code != http.StatusBadGateway || puts != 2 {
		t.Fatalf("OSS failure: status=%d, PUTs=%d", w.Code, puts)
	}
}

func TestECIRejectsInvalidBundles(t *testing.T) {
	worker := testECIWorker(t)
	for name, change := range map[string]func(*tar.Header, []byte){
		"unsafe mode":     func(h *tar.Header, _ []byte) { h.Mode = 04755 },
		"missing loader":  func(h *tar.Header, _ []byte) { h.Name = "" },
		"unexpected path": func(h *tar.Header, _ []byte) { h.Name = "./" + h.Name },
		"duplicate":       func(h *tar.Header, _ []byte) { h.Name = "libc.so.6" },
		"symlink":         func(h *tar.Header, _ []byte) { h.Typeflag, h.Size, h.Linkname = tar.TypeSymlink, 0, "libc.so.6" },
		"directory":       func(h *tar.Header, _ []byte) { h.Typeflag, h.Size = tar.TypeDir, 0 },
		"empty library":   func(h *tar.Header, _ []byte) { h.Size = 0 },
		"wrong arch":      func(_ *tar.Header, data []byte) { data[18] = 183 },
		"non-ustar":       func(h *tar.Header, _ []byte) { h.Format = tar.FormatGNU },
	} {
		t.Run(name, func(t *testing.T) {
			bundle := testECIBundle(t, worker, func(h *tar.Header, data []byte) {
				if h.Name == "ld-linux-x86-64.so.2" {
					change(h, data)
				}
			})
			if validECIBundle(bytes.NewReader(bundle)) {
				t.Fatal("accepted invalid ECI bundle")
			}
		})
	}
	bundle := testECIBundle(t, worker, nil)
	if validECIBundle(bytes.NewReader(bundle[:len(bundle)-1])) {
		t.Fatal("accepted truncated gzip")
	}
}

func TestECIRejectsInvalidUploads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*relay, *http.Request)
		status int
	}{
		{"main service token", func(_ *relay, r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken) }, 401},
		{"invalid commit", func(_ *relay, r *http.Request) { r.Header.Del("X-Deploy-Commit") }, 400},
		{"invalid run", func(_ *relay, r *http.Request) { r.Header.Set("X-Deploy-Run-ID", "a") }, 400},
		{"missing digest", func(_ *relay, r *http.Request) { r.Header.Del("X-Artifact-SHA256") }, 400},
		{"mismatched digest", func(_ *relay, r *http.Request) { r.Header.Set("X-Artifact-SHA256", strings.Repeat("0", 64)) }, 422},
		{"invalid Go executable", func(_ *relay, _ *http.Request) {}, 422},
		{"size limit", func(s *relay, r *http.Request) { s.maxSize = 1; r.ContentLength = -1 }, 413},
		{"busy", func(s *relay, _ *http.Request) { s.mu.Lock() }, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &relay{token: eciTestToken, logger: slog.New(slog.DiscardHandler), maxSize: maxJARSize}
			r := eciRequest([]byte("\x7fELFcorrupt"))
			tc.change(s, r)
			w := httptest.NewRecorder()
			s.handleECI(w, r)
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body)
			}
		})
	}
}

func TestECITokenIsOptInAndIndependent(t *testing.T) {
	mux := http.NewServeMux()
	registerECI(mux, config{}, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, eciRequest(nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected disabled route, got %d", w.Code)
	}
	for _, token := range []string{"short", testToken, eciTestToken} {
		path := filepath.Join(t.TempDir(), ".env")
		text := fmt.Sprintf("DEPLOY_TOKEN=%s\nECI_DEPLOY_TOKEN=%s\nOSS_REGION=cn-hangzhou\nOSS_BUCKET=test\nOSS_ACCESS_KEY_ID=test\nOSS_ACCESS_KEY_SECRET=test\n", testToken, token)
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := loadConfig(path)
		if (err == nil) != (token == eciTestToken) {
			t.Fatalf("unexpected ECI token validation result: %v", err)
		}
	}
}
