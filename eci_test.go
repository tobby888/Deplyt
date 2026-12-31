package main

import (
	"bytes"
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

func TestECIPublishesOnlyVerifiedWorkerToPrivateOSS(t *testing.T) {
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
	request := eciRequest(binary)
	request.Header.Set("X-Artifact-Name", "../../other")
	puts := 0
	client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
		WithEndpoint("https://oss-cn-hangzhou-internal.aliyuncs.com").
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret")).
		WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			puts++
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, binary) || r.Method != http.MethodPut ||
				r.URL.Host != "photolib-test.oss-cn-hangzhou-internal.aliyuncs.com" ||
				r.URL.Path != "/deplyt/photolib/eci/photolib-eci-linux-amd64" ||
				r.Header.Get("Content-Type") != "application/octet-stream" ||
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
	wrongArch := bytes.ReplaceAll(binary, []byte("GOARCH=amd64"), []byte("GOARCH=arm64"))
	mux.ServeHTTP(w, eciRequest(wrongArch))
	if w.Code != http.StatusUnprocessableEntity || puts != 1 {
		t.Fatalf("wrong architecture reached OSS: status=%d, PUTs=%d", w.Code, puts)
	}

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, eciRequest(binary))
	if w.Code != http.StatusBadGateway || puts != 2 {
		t.Fatalf("OSS failure: status=%d, PUTs=%d", w.Code, puts)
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
