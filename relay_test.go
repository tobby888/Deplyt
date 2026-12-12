package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"golang.org/x/crypto/ssh"
)

const (
	testToken      = "test-deployment-token-with-sufficient-length"
	testJARName    = "photolib-backend-0.1.0-SNAPSHOT.jar"
	testNativeName = "photolib-native-linux-x86_64.tar.gz"
)

func deploymentRequest(data []byte) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/deploy/photolib", bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set("X-Artifact-Name", testJARName)
	request.Header.Set("X-Artifact-SHA256", fmt.Sprintf("%x", sha256.Sum256(data)))
	request.Header.Set("X-Deploy-Run-ID", "12345")
	return request
}

func TestRelayRejectsInvalidUploads(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*relay, *http.Request)
		status int
	}{
		{"wrong token", func(_ *relay, r *http.Request) { r.Header.Del("Authorization") }, http.StatusUnauthorized},
		{"path traversal", func(_ *relay, r *http.Request) { r.Header.Set("X-Artifact-Name", "../"+testJARName) }, http.StatusBadRequest},
		{"declared size limit", func(s *relay, _ *http.Request) { s.maxSize = 1 }, http.StatusRequestEntityTooLarge},
		{"streaming size limit", func(s *relay, r *http.Request) { s.maxSize = 1; r.ContentLength = -1 }, http.StatusRequestEntityTooLarge},
		{"wrong hash", func(_ *relay, r *http.Request) { r.Header.Set("X-Artifact-SHA256", strings.Repeat("0", 64)) }, http.StatusUnprocessableEntity},
		{"matching hash for invalid jar", func(_ *relay, _ *http.Request) {}, http.StatusUnprocessableEntity},
		{"deployment in progress", func(s *relay, _ *http.Request) { s.mu.Lock() }, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := &relay{token: testToken, maxSize: maxJARSize, logger: slog.New(slog.DiscardHandler)}
			request := deploymentRequest([]byte("not a JAR"))
			test.change(s, request)
			response := httptest.NewRecorder()
			s.handleDeploy(response, request)
			if response.Code != test.status {
				t.Fatalf("got %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
}

func makeTestJAR(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for _, name := range []string{
		"META-INF/MANIFEST.MF",
		"BOOT-INF/classes/static/index.html",
		"BOOT-INF/classes/native/linux-x86_64/libphotolib-image.so",
		"BOOT-INF/classes/native/windows-x86_64/photolib-image.dll",
	} {
		entry, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, "test data"); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestRelayArchivesToOSSAndSwitchesThroughSSH(t *testing.T) {
	data := makeTestJAR(t)
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	const password = "test $ssh # password"
	configFile := filepath.Join(t.TempDir(), ".env")
	port := listener.Addr().(*net.TCPAddr).Port
	contents := fmt.Sprintf("DEPLOY_TOKEN=%s\nPRODUCTION_SSH_HOST=127.0.0.1\nPRODUCTION_SSH_PORT=%d\nPRODUCTION_SSH_PASSWORD='%s'\nPRODUCTION_SSH_HOST_KEY='%s'\nOSS_REGION=cn-hangzhou\nOSS_BUCKET=photolib-test\nOSS_PRODUCTION_ENDPOINT=https://oss-cn-hangzhou-internal.aliyuncs.com\nOSS_ACCESS_KEY_ID=test-key\nOSS_ACCESS_KEY_SECRET=test-secret\n", testToken, port, password, bytes.TrimSpace(ssh.MarshalAuthorizedKey(key.PublicKey())))
	if err := os.WriteFile(configFile, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}

	server := &ssh.ServerConfig{PasswordCallback: func(conn ssh.ConnMetadata, given []byte) (*ssh.Permissions, error) {
		if conn.User() != "root" || string(given) != password {
			return nil, fmt.Errorf("unexpected SSH credentials")
		}
		return nil, nil
	}}
	server.AddHostKey(key)
	result := make(chan error, 1)
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	tcp := listener.(*net.TCPListener)
	_ = tcp.SetDeadline(time.Now().Add(5 * time.Second))
	go func() { result <- verifySSHDeployment(listener, server, digest) }()

	cfg.archive.uploadClient = oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
		WithUseAccelerateEndpoint(true).
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret")).
		WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if r.Method != http.MethodPut || r.URL.Host != "photolib-test.oss-accelerate.aliyuncs.com" ||
				!strings.HasPrefix(r.URL.Path, "/"+archivePrefix+"photolib-backend-12345-") ||
				!strings.HasSuffix(r.URL.Path, "-"+digest+".jar") ||
				r.Header.Get("x-oss-meta-sha256") != digest || r.Header.Get("x-oss-forbid-overwrite") != "true" ||
				r.Header.Get("x-oss-object-acl") != "private" || !bytes.Equal(body, data) || err != nil {
				t.Errorf("unexpected OSS upload: %s %s", r.Method, r.URL)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
		})}))
	handler := &relay{token: cfg.token, maxSize: maxJARSize, logger: slog.New(slog.DiscardHandler), history: history(t.TempDir()),
		archive: cfg.archive.upload, downloadURL: cfg.archive.downloadURL, deploy: cfg.production.deploy}
	response := httptest.NewRecorder()
	handler.handleDeploy(response, deploymentRequest(data))
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("got %d: %s", response.Code, response.Body.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func verifySSHDeployment(listener net.Listener, server *ssh.ServerConfig, digest string) error {
	var runID, jarName string
	if err := expectSSHCommand(listener, server, func(command string, body []byte) error {
		match := regexp.MustCompile(`\.upload-([A-Za-z0-9-]+)\.jar`).FindStringSubmatch(command)
		if len(match) != 2 || !strings.Contains(command, digest) ||
			!strings.Contains(command, "curl -q") || strings.Contains(command, "Signature") {
			return fmt.Errorf("unexpected download command: %q", command)
		}
		runID = match[1]
		url, err := strconv.Unquote(strings.TrimSpace(strings.TrimPrefix(string(body), "url = ")))
		if err != nil || !strings.HasPrefix(url, "https://photolib-test.oss-cn-hangzhou-internal.aliyuncs.com/"+archivePrefix) ||
			!strings.Contains(url, "x-oss-signature=") {
			return fmt.Errorf("expected presigned OSS URL on SSH stdin")
		}
		jarName = "photolib-backend-12345-" + strings.TrimSuffix(runID, "-1") + "-" + digest + ".jar"
		if !strings.Contains(url, "/"+archivePrefix+jarName+"?") {
			return fmt.Errorf("download name does not match deployment name")
		}
		return nil
	}); err != nil {
		_ = listener.Close()
		return err
	}
	return expectSSHCommand(listener, server, func(command string, body []byte) error {
		want := fmt.Sprintf("DEPLOY_DIR='/opt/Photolib' ARTIFACT_FORMAT='jar' ARTIFACT_NAME='%s' JAR_NAME='%s' RUN_ID='%s' bash -s", jarName, jarName, runID)
		if command != want || string(body) != strings.ReplaceAll(restartScript, "\r\n", "\n") {
			return fmt.Errorf("unexpected restart: %q", command)
		}
		return nil
	})
}

func TestRelayDeploysNativeBundleThroughSSH(t *testing.T) {
	data := makeTestNativeBundle(t, nil, nil)
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(key)

	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	tcp := listener.(*net.TCPListener)
	_ = tcp.SetDeadline(time.Now().Add(5 * time.Second))
	result := make(chan error, 1)
	go func() {
		var runID, bundleName string
		if err := expectSSHCommand(listener, server, func(command string, body []byte) error {
			match := regexp.MustCompile(`\.upload-([A-Za-z0-9-]+)\.tar\.gz`).FindStringSubmatch(command)
			if len(match) != 2 || !strings.Contains(command, digest) || !strings.Contains(command, "curl -q") {
				return fmt.Errorf("unexpected native download command: %q", command)
			}
			runID = match[1]
			url, err := strconv.Unquote(strings.TrimSpace(strings.TrimPrefix(string(body), "url = ")))
			if err != nil || !strings.HasPrefix(url, "https://photolib-test.oss-cn-hangzhou-internal.aliyuncs.com/"+archivePrefix) {
				return fmt.Errorf("expected presigned native OSS URL on SSH stdin")
			}
			bundleName = "photolib-native-12345-" + strings.TrimSuffix(runID, "-1") + "-" + digest + ".tar.gz"
			if !strings.Contains(url, "/"+archivePrefix+bundleName+"?") {
				return fmt.Errorf("native download name does not match deployment name: %s", url)
			}
			return nil
		}); err != nil {
			_ = listener.Close()
			result <- err
			return
		}
		result <- expectSSHCommand(listener, server, func(command string, body []byte) error {
			want := fmt.Sprintf("DEPLOY_DIR='/opt/Photolib' ARTIFACT_FORMAT='native' ARTIFACT_NAME='%s' JAR_NAME='%s' RUN_ID='%s' bash -s", bundleName, bundleName, runID)
			if command != want || string(body) != strings.ReplaceAll(restartScript, "\r\n", "\n") {
				return fmt.Errorf("unexpected native restart: %q", command)
			}
			return nil
		})
	}()

	archiveClient := jarArchive{
		bucket: "photolib-test",
		uploadClient: oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
			WithUseAccelerateEndpoint(true).
			WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret")).
			WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			})})),
		productionClient: oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
			WithEndpoint("https://oss-cn-hangzhou-internal.aliyuncs.com").
			WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret"))),
	}
	prod := productionServer{address: listener.Addr().String(), hostKey: key.PublicKey(), user: "root"}
	handler := &relay{
		token:       testToken,
		maxSize:     maxJARSize,
		logger:      slog.New(slog.DiscardHandler),
		history:     history(t.TempDir()),
		archive:     archiveClient.upload,
		downloadURL: archiveClient.downloadURL,
		deploy:      prod.deploy,
	}
	response := httptest.NewRecorder()
	handler.handleDeploy(response, nativeDeploymentRequest(data, true))
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || response.Body.String() != "PhotoLib deployed\n" {
		t.Fatalf("got %d: %q", response.Code, response.Body.String())
	}
}

func expectSSHCommand(listener net.Listener, config *ssh.ServerConfig, verify func(string, []byte) error) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	sshConn, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return err
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(requests)
	newChannel := <-channels
	if newChannel == nil || newChannel.ChannelType() != "session" {
		return fmt.Errorf("expected an SSH session")
	}
	channel, sessionRequests, err := newChannel.Accept()
	if err != nil {
		return err
	}
	defer channel.Close()
	request := <-sessionRequests
	if request == nil || request.Type != "exec" {
		return fmt.Errorf("expected an SSH command")
	}
	var payload struct{ Command string }
	if err := ssh.Unmarshal(request.Payload, &payload); err != nil {
		return err
	}
	if err := request.Reply(true, nil); err != nil {
		return err
	}
	body, err := io.ReadAll(channel)
	if err != nil {
		return err
	}
	if err := verify(payload.Command, body); err != nil {
		return err
	}
	_, err = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
	return err
}

func makeTestNativeBundle(t *testing.T, entries map[string][]byte, extra func(*tar.Writer)) []byte {
	t.Helper()
	if entries == nil {
		// The companion libraries PhotoLib CI ships since PhotoLib #214 (no font / JPEG / LCMS).
		entries = map[string][]byte{
			"photolib":             append([]byte{0x7f, 'E', 'L', 'F'}, []byte("test-native-elf")...),
			"libawt.so":            []byte("so-data"),
			"libawt_headless.so":   []byte("so-data"),
			"libawt_xawt.so":       []byte("so-data"),
			"libjava.so":           []byte("so-data"),
			"libjvm.so":            []byte("so-data"),
			"libmanagement_ext.so": []byte("so-data"),
		}
	}
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0755,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if extra != nil {
		extra(tw)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func nativeDeploymentRequest(data []byte, activate bool) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/deploy/photolib", bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set("X-Artifact-Name", testNativeName)
	request.Header.Set("X-Artifact-Format", artifactFormatNative)
	request.Header.Set("X-Artifact-SHA256", fmt.Sprintf("%x", sha256.Sum256(data)))
	request.Header.Set("X-Deploy-Run-ID", "12345")
	request.Header.Set("X-Deploy-Commit", strings.Repeat("b", 40))
	request.Header.Set("X-Deploy-Activate", strconv.FormatBool(activate))
	return request
}

func TestRelayRejectsInvalidNativeUploads(t *testing.T) {
	validBundle := makeTestNativeBundle(t, nil, nil)
	nonELF := makeTestNativeBundle(t, map[string][]byte{
		"photolib":             []byte("not-an-elf"),
		"libawt.so":            []byte("so"),
		"libawt_headless.so":   []byte("so"),
		"libfontmanager.so":    []byte("so"),
		"libjava.so":           []byte("so"),
		"libjavajpeg.so":       []byte("so"),
		"libjvm.so":            []byte("so"),
		"liblcms.so":           []byte("so"),
		"libmanagement_ext.so": []byte("so"),
	}, nil)
	missingExecutable := makeTestNativeBundle(t, map[string][]byte{
		"libawt.so": []byte("so"),
		"libjvm.so": []byte("so"),
	}, nil)
	unexpectedEntry := makeTestNativeBundle(t, map[string][]byte{
		"photolib":  append([]byte{0x7f, 'E', 'L', 'F'}, []byte("elf")...),
		"README.md": []byte("not a library"),
	}, nil)
	emptyLib := makeTestNativeBundle(t, map[string][]byte{
		"photolib":  append([]byte{0x7f, 'E', 'L', 'F'}, []byte("elf")...),
		"libjvm.so": {},
	}, nil)
	pathTraversal := makeTestNativeBundle(t, nil, func(tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "../evil.so", Mode: 0644, Size: 2, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("xx")); err != nil {
			t.Fatal(err)
		}
	})
	symlinkBundle := makeTestNativeBundle(t, nil, func(tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "libextra.so", Mode: 0777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}); err != nil {
			t.Fatal(err)
		}
	})

	for _, tc := range []struct {
		name   string
		req    func() *http.Request
		status int
	}{
		{"invalid format", func() *http.Request {
			r := nativeDeploymentRequest(validBundle, true)
			r.Header.Set("X-Artifact-Format", "docker")
			return r
		}, http.StatusBadRequest},
		{"invalid activate flag", func() *http.Request {
			r := nativeDeploymentRequest(validBundle, true)
			r.Header.Set("X-Deploy-Activate", "maybe")
			return r
		}, http.StatusBadRequest},
		{"jar name for native format", func() *http.Request {
			r := nativeDeploymentRequest(validBundle, true)
			r.Header.Set("X-Artifact-Name", testJARName)
			return r
		}, http.StatusBadRequest},
		{"native name for jar format", func() *http.Request {
			r := deploymentRequest(validBundle)
			r.Header.Set("X-Artifact-Name", testNativeName)
			return r
		}, http.StatusBadRequest},
		{"archive-only without OSS credentials", func() *http.Request {
			return nativeDeploymentRequest(validBundle, false)
		}, http.StatusServiceUnavailable},
		{"non-ELF photolib binary", func() *http.Request {
			return nativeDeploymentRequest(nonELF, true)
		}, http.StatusUnprocessableEntity},
		{"missing photolib executable", func() *http.Request {
			return nativeDeploymentRequest(missingExecutable, true)
		}, http.StatusUnprocessableEntity},
		{"entry that is neither photolib nor a shared library", func() *http.Request {
			return nativeDeploymentRequest(unexpectedEntry, true)
		}, http.StatusUnprocessableEntity},
		{"empty shared library", func() *http.Request {
			return nativeDeploymentRequest(emptyLib, true)
		}, http.StatusUnprocessableEntity},
		{"path traversal entry in tar", func() *http.Request {
			return nativeDeploymentRequest(pathTraversal, true)
		}, http.StatusUnprocessableEntity},
		{"symlink entry in tar", func() *http.Request {
			return nativeDeploymentRequest(symlinkBundle, true)
		}, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &relay{token: testToken, maxSize: maxJARSize, logger: slog.New(slog.DiscardHandler)}
			response := httptest.NewRecorder()
			s.handleDeploy(response, tc.req())
			if response.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", response.Code, tc.status, response.Body.String())
			}
		})
	}
}

// The companion libraries follow what GraalVM links into each PhotoLib build, so bundles from
// before and after PhotoLib #214 (which dropped AWT fonts / ImageIO JPEG) must both validate.
func TestValidateNativeBundleAcceptsCompanionLibrariesOfAnyBuild(t *testing.T) {
	elf := append([]byte{0x7f, 'E', 'L', 'F'}, []byte("elf")...)
	for name, entries := range map[string]map[string][]byte{
		"before PhotoLib #214": {
			"photolib": elf, "libawt.so": []byte("so"), "libawt_headless.so": []byte("so"),
			"libfontmanager.so": []byte("so"), "libjava.so": []byte("so"), "libjavajpeg.so": []byte("so"),
			"libjvm.so": []byte("so"), "liblcms.so": []byte("so"), "libmanagement_ext.so": []byte("so"),
		},
		"PhotoLib #214 and later": {
			"photolib": elf, "libawt.so": []byte("so"), "libawt_headless.so": []byte("so"),
			"libawt_xawt.so": []byte("so"), "libjava.so": []byte("so"), "libjvm.so": []byte("so"),
			"libmanagement_ext.so": []byte("so"),
		},
		"executable only":         {"photolib": elf},
		"versioned shared object": {"photolib": elf, "libz.so.1": []byte("so")},
	} {
		t.Run(name, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "bundle-*.tar.gz")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err := file.Write(makeTestNativeBundle(t, entries, nil)); err != nil {
				t.Fatal(err)
			}
			if err := validateNativeBundle(file); err != nil {
				t.Fatalf("bundle rejected: %v", err)
			}
		})
	}
}

func TestRelayArchivesNativeBundleWithoutActivation(t *testing.T) {
	data := makeTestNativeBundle(t, nil, nil)
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	dir := t.TempDir()

	var uploadedKey, uploadedContentType string
	archiveClient := jarArchive{
		bucket: "photolib-test",
		uploadClient: oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
			WithUseAccelerateEndpoint(true).
			WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret")).
			WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(body, data) {
					t.Errorf("uploaded body mismatch: %v", err)
				}
				uploadedKey = strings.TrimPrefix(r.URL.Path, "/")
				uploadedContentType = r.Header.Get("Content-Type")
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			})})),
	}

	deployCalled := false
	handler := &relay{
		token:   testToken,
		maxSize: maxJARSize,
		logger:  slog.New(slog.DiscardHandler),
		history: history(dir),
		archive: archiveClient.upload,
		deploy: func(context.Context, artifact, string, string, *slog.Logger) error {
			deployCalled = true
			return nil
		},
	}

	response := httptest.NewRecorder()
	handler.handleDeploy(response, nativeDeploymentRequest(data, false))
	if response.Code != http.StatusOK || response.Body.String() != "PhotoLib artifact archived\n" {
		t.Fatalf("got %d: %q", response.Code, response.Body.String())
	}
	if deployCalled {
		t.Fatal("archive-only upload should not trigger production deployment")
	}
	if uploadedContentType != "application/gzip" ||
		!strings.HasPrefix(uploadedKey, archivePrefix+"photolib-native-12345-") ||
		!strings.HasSuffix(uploadedKey, "-"+digest+".tar.gz") {
		t.Fatalf("unexpected OSS upload metadata: key=%q contentType=%q", uploadedKey, uploadedContentType)
	}

	records, err := history(dir).list()
	if err != nil || len(records) != 1 {
		t.Fatalf("expected 1 archived record, got %d: %v", len(records), err)
	}
	rec := records[0]
	if rec.Format != artifactFormatNative || rec.Status != "archived" || !rec.Archived || rec.Finished == nil ||
		rec.Object != uploadedKey || rec.OriginalName != testNativeName || rec.SHA256 != digest {
		t.Fatalf("unexpected archived record: %+v", rec)
	}
}

func TestSSHRejectsUntrustedHost(t *testing.T) {
	newKey := func() ssh.Signer {
		t.Helper()
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ssh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(newKey())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() { done <- expectSSHCommand(listener, server, nil) }()
	production := productionServer{address: listener.Addr().String(), hostKey: newKey().PublicKey(), user: "root"}
	if _, err := production.run(context.Background(), 5*time.Second, "true", nil); err == nil || !strings.Contains(err.Error(), "host key mismatch") {
		t.Fatalf("expected host key mismatch, got %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("unexpected successful SSH connection")
	}
}

func TestRelayInjectsOSSDBSnapshotUploadURLViaSSHStdin(t *testing.T) {
	data := makeTestJAR(t)
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(key)
	tcp := listener.(*net.TCPListener)
	_ = tcp.SetDeadline(time.Now().Add(5 * time.Second))

	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	result := make(chan error, 1)
	go func() {
		var runID, jarName, deploymentID string
		if err := expectSSHCommand(listener, server, func(command string, body []byte) error {
			match := regexp.MustCompile(`\.upload-([A-Za-z0-9-]+)\.jar`).FindStringSubmatch(command)
			if len(match) != 2 {
				return fmt.Errorf("unexpected download command: %q", command)
			}
			runID = match[1]
			deploymentID = strings.TrimSuffix(runID, "-1")
			jarName = "photolib-backend-12345-" + deploymentID + "-" + digest + ".jar"
			return nil
		}); err != nil {
			_ = listener.Close()
			result <- err
			return
		}
		result <- expectSSHCommand(listener, server, func(command string, body []byte) error {
			wantCmd := fmt.Sprintf("DEPLOY_DIR='/opt/Photolib' ARTIFACT_FORMAT='jar' ARTIFACT_NAME='%s' JAR_NAME='%s' RUN_ID='%s' bash -s", jarName, jarName, runID)
			if command != wantCmd {
				return fmt.Errorf("unexpected restart command: %q", command)
			}
			if strings.Contains(command, "x-oss-signature") || strings.Contains(command, "db-snapshots") {
				return fmt.Errorf("presigned URL leaked into SSH command: %q", command)
			}
			script := string(body)
			wantPrefix := "DB_SNAPSHOT_UPLOAD_URL='https://photolib-test.oss-cn-hangzhou-internal.aliyuncs.com/" + dbSnapshotKey(deploymentID) + "?"
			if !strings.HasPrefix(script, wantPrefix) || !strings.Contains(script, "x-oss-signature=") {
				return fmt.Errorf("expected DB_SNAPSHOT_UPLOAD_URL prefix in stdin script, got: %.200s", script)
			}
			if !strings.HasSuffix(script, strings.ReplaceAll(restartScript, "\r\n", "\n")) {
				return fmt.Errorf("restart script body mismatch")
			}
			return nil
		})
	}()

	archiveClient := jarArchive{
		bucket: "photolib-test",
		uploadClient: oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
			WithUseAccelerateEndpoint(true).
			WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret")).
			WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			})})),
		productionClient: oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
			WithEndpoint("https://oss-cn-hangzhou-internal.aliyuncs.com").
			WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret"))),
	}
	prod := productionServer{address: listener.Addr().String(), hostKey: key.PublicKey(), user: "root"}
	handler := &relay{
		token:            testToken,
		maxSize:          maxJARSize,
		logger:           slog.New(slog.DiscardHandler),
		history:          history(t.TempDir()),
		archive:          archiveClient.upload,
		downloadURL:      archiveClient.downloadURL,
		uploadURL:        archiveClient.uploadURL,
		deploy:           prod.deploy,
		deployWithDBSync: prod.deployWithOptions,
	}
	response := httptest.NewRecorder()
	handler.handleDeploy(response, deploymentRequest(data))
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("got %d: %s", response.Code, response.Body.String())
	}
}

func TestRollbackWithDBSyncInjectsAllOSSSnapshotURLsViaSSHStdin(t *testing.T) {
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(key)
	tcp := listener.(*net.TCPListener)
	_ = tcp.SetDeadline(time.Now().Add(5 * time.Second))

	dir := t.TempDir()
	store := history(dir)
	target := deployment{
		ID: strings.Repeat("a", 26), Name: testJARName, Object: archivePrefix + testJARName,
		SHA256: strings.Repeat("1", 64), Status: "succeeded", Archived: true,
		Kind: "deploy", Run: "12345", Commit: strings.Repeat("a", 40), Started: time.Now().Add(-time.Hour),
	}
	if err := store.save(target); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		var runID, rollbackID string
		if err := expectSSHCommand(listener, server, func(command string, body []byte) error {
			match := regexp.MustCompile(`\.upload-([A-Za-z0-9-]+)\.jar`).FindStringSubmatch(command)
			if len(match) != 2 {
				return fmt.Errorf("unexpected artifact download command: %q", command)
			}
			runID = match[1]
			rollbackID = strings.TrimSuffix(runID, "-1")
			return nil
		}); err != nil {
			_ = listener.Close()
			result <- err
			return
		}
		result <- expectSSHCommand(listener, server, func(command string, body []byte) error {
			wantCmd := fmt.Sprintf("DEPLOY_DIR='/opt/Photolib' ARTIFACT_FORMAT='jar' ARTIFACT_NAME='%s' JAR_NAME='%s' RUN_ID='%s' RESTORE_DB_FROM='%s' bash -s",
				target.Name, target.Name, runID, target.ID)
			if command != wantCmd {
				return fmt.Errorf("unexpected rollback command: %q", command)
			}
			if strings.Contains(command, "x-oss-signature") || strings.Contains(command, "https://") {
				return fmt.Errorf("presigned URL leaked into SSH command: %q", command)
			}
			script := string(body)
			for _, want := range []string{
				"DB_SNAPSHOT_UPLOAD_URL='https://photolib-test.oss-cn-hangzhou-internal.aliyuncs.com/" + dbSnapshotKey(rollbackID) + "?",
				"DB_RESTORE_URL='https://photolib-test.oss-cn-hangzhou-internal.aliyuncs.com/" + dbSnapshotKey(target.ID) + "?",
				"DB_BEFORE_ROLLBACK_UPLOAD_URL='https://photolib-test.oss-cn-hangzhou-internal.aliyuncs.com/" + dbBeforeRollbackKey(rollbackID) + "?",
			} {
				if !strings.Contains(script, want) {
					return fmt.Errorf("missing expected env injection %q in script header", want)
				}
			}
			return nil
		})
	}()

	archiveClient := jarArchive{
		bucket: "photolib-test",
		productionClient: oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
			WithEndpoint("https://oss-cn-hangzhou-internal.aliyuncs.com").
			WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret"))),
	}
	prod := productionServer{address: listener.Addr().String(), hostKey: key.PublicKey(), user: "root"}
	handler := &relay{
		history:          store,
		logger:           slog.New(slog.DiscardHandler),
		downloadURL:      archiveClient.downloadURL,
		uploadURL:        archiveClient.uploadURL,
		deploy:           prod.deploy,
		deployWithDBSync: prod.deployWithOptions,
	}
	req := httptest.NewRequest(http.MethodPost, "/api/deployments/"+target.ID+"/rollback", strings.NewReader(`{"restoreDatabase":true}`))
	req.SetPathValue("id", target.ID)
	w := httptest.NewRecorder()
	handler.handleRollback(w, req, administrator{ID: "1", Username: "admin"})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusNoContent {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
}

func TestBuildRestartScriptRejectsUnsafeURL(t *testing.T) {
	for _, bad := range []string{
		"http://insecure.example/a.sql.gz",
		"https://oss.example/a.sql.gz'$(whoami)'",
		"https://oss.example/a.sql.gz\nid",
		`https://oss.example/a.sql.gz"bad`,
	} {
		if _, err := buildRestartScript(dbSyncOptions{snapshotUploadURL: bad}); err == nil {
			t.Errorf("expected error for unsafe URL %q", bad)
		}
	}
}

func TestLoadConfigDefaultsToLocalModeWithoutSSH(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	content := strings.Join([]string{
		"DEPLOY_TOKEN=" + testToken,
		"OSS_BUCKET=photolib-test",
		"OSS_REGION=cn-hangzhou",
		"OSS_PRODUCTION_ENDPOINT=https://oss-cn-hangzhou-internal.aliyuncs.com",
		"OSS_ACCESS_KEY_ID=test-key",
		"OSS_ACCESS_KEY_SECRET=test-secret",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(envPath)
	if err != nil {
		t.Fatalf("expected local mode config without SSH settings to load: %v", err)
	}
	if cfg.deployMode != deployModeLocal || !cfg.production.isLocal() || !cfg.archive.useProductionForServer {
		t.Fatalf("expected local deploy mode and local server OSS client, got mode=%s local=%v useProd=%v",
			cfg.deployMode, cfg.production.isLocal(), cfg.archive.useProductionForServer)
	}

	sshEnvPath := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(sshEnvPath, []byte(content+"\nPRODUCTION_DEPLOY_MODE=ssh\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(sshEnvPath); err == nil || !strings.Contains(err.Error(), "PRODUCTION_SSH_HOST") {
		t.Fatalf("expected missing SSH host error in ssh mode, got %v", err)
	}
}

func TestOSSEdgeUploadAndDirectLocalDeployCalculatesSHA256(t *testing.T) {
	jarBytes := makeTestJAR(t)
	jarDigest := fmt.Sprintf("%x", sha256.Sum256(jarBytes))
	nativeBytes := makeTestNativeBundle(t, nil, nil)
	nativeDigest := fmt.Sprintf("%x", sha256.Sum256(nativeBytes))
	commit := strings.Repeat("b", 40)

	var ossMu sync.Mutex
	ossObjects := make(map[string][]byte)
	var mirroredKeys []string
	var deletedKeys []string
	var localCommands []string

	localExec := localProductionServer{
		dir: "/opt/Photolib",
		runner: func(_ context.Context, _ time.Duration, command string, stdin io.Reader) (string, error) {
			localCommands = append(localCommands, command)
			body, err := io.ReadAll(stdin)
			if err != nil {
				return "", err
			}
			if len(localCommands) == 1 {
				// First command: stream staged local file directly (no curl second download) and verify calculated SHA-256.
				if !strings.Contains(command, "cat > '/opt/Photolib/.upload-") ||
					strings.Contains(command, "curl") ||
					!strings.Contains(command, jarDigest) ||
					!bytes.Equal(body, jarBytes) {
					return "", fmt.Errorf("unexpected local transfer command or body: %q (len=%d)", command, len(body))
				}
			} else {
				// Second command: run restart.sh directly with DB snapshot upload URL injected.
				if !strings.Contains(command, "DEPLOY_DIR='/opt/Photolib'") ||
					!strings.Contains(command, "ARTIFACT_FORMAT='jar'") ||
					!strings.Contains(string(body), "DB_SNAPSHOT_UPLOAD_URL='https://oss-internal.example/") {
					return "", fmt.Errorf("unexpected local restart command: %q", command)
				}
			}
			return "ok", nil
		},
	}

	dir := t.TempDir()
	handler := &relay{
		token:       testToken,
		maxSize:     maxJARSize,
		logger:      slog.New(slog.DiscardHandler),
		history:     history(dir),
		localDeploy: localExec.isLocal(),
		deploy:      localExec.deploy,
		deployWithDBSync: localExec.deployWithOptions,
		presignUploadURL: func(_ context.Context, key, contentType string) (string, error) {
			return "https://photolib-test.oss-accelerate.aliyuncs.com/" + key + "?ct=" + contentType + "&x-oss-signature=sig", nil
		},
		openObject: func(_ context.Context, key string) (io.ReadCloser, error) {
			ossMu.Lock()
			defer ossMu.Unlock()
			data, ok := ossObjects[key]
			if !ok {
				return nil, os.ErrNotExist
			}
			return io.NopCloser(bytes.NewReader(data)), nil
		},
		copyArchive: func(_ context.Context, src, dst, sum string) error {
			ossMu.Lock()
			defer ossMu.Unlock()
			data, ok := ossObjects[src]
			if !ok {
				return os.ErrNotExist
			}
			if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != sum {
				return fmt.Errorf("copyArchive sha256 mismatch: %s != %s", got, sum)
			}
			ossObjects[dst] = append([]byte(nil), data...)
			return nil
		},
		deleteObject: func(_ context.Context, key string) error {
			ossMu.Lock()
			defer ossMu.Unlock()
			delete(ossObjects, key)
			deletedKeys = append(deletedKeys, key)
			return nil
		},
		uploadURL: func(_ context.Context, key string) (string, error) {
			return "https://oss-internal.example/" + key + "?sig=1", nil
		},
		putState: func(_ context.Context, key string, data []byte) error {
			ossMu.Lock()
			defer ossMu.Unlock()
			ossObjects[key] = append([]byte(nil), data...)
			mirroredKeys = append(mirroredKeys, key)
			return nil
		},
	}

	// Step 1: GitHub Action requests edge upload URL for JAR.
	reqURL := httptest.NewRequest(http.MethodPost, "/v1/deploy/photolib/upload-url",
		strings.NewReader(`{"name":"`+testJARName+`","format":"jar","runId":"88801"}`))
	reqURL.Header.Set("Authorization", "Bearer "+testToken)
	reqURL.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.handleUploadURL(w, reqURL)
	if w.Code != http.StatusOK {
		t.Fatalf("upload-url failed: %d %s", w.Code, w.Body.String())
	}
	var uploadResp struct {
		Object      string `json:"object"`
		UploadURL   string `json:"uploadUrl"`
		ContentType string `json:"contentType"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &uploadResp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(uploadResp.Object, uploadStagingPrefix+"88801-") ||
		!strings.HasSuffix(uploadResp.Object, ".jar") ||
		!strings.Contains(uploadResp.UploadURL, ".oss-accelerate.aliyuncs.com/") ||
		uploadResp.ContentType != "application/java-archive" {
		t.Fatalf("unexpected upload-url response: %+v", uploadResp)
	}

	// Step 2: Simulate GitHub Action uploading JAR directly to OSS edge endpoint.
	ossMu.Lock()
	ossObjects[uploadResp.Object] = jarBytes
	ossMu.Unlock()

	// Step 3: GitHub Action notifies Deplyt WITHOUT sending sha256; Deplyt computes SHA-256 from OSS and deploys locally.
	deployBody := fmt.Sprintf(`{"object":%q,"name":%q,"format":"jar","runId":"88801","commit":%q,"activate":true}`,
		uploadResp.Object, testJARName, commit)
	reqDeploy := httptest.NewRequest(http.MethodPost, "/v1/deploy/photolib", strings.NewReader(deployBody))
	reqDeploy.Header.Set("Authorization", "Bearer "+testToken)
	reqDeploy.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	handler.handleDeploy(w, reqDeploy)
	if w.Code != http.StatusOK {
		t.Fatalf("OSS object deploy failed: %d %s", w.Code, w.Body.String())
	}
	var deployResp struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Object string `json:"object"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &deployResp); err != nil {
		t.Fatal(err)
	}
	if deployResp.Status != "succeeded" || deployResp.SHA256 != jarDigest || deployResp.Size != int64(len(jarBytes)) ||
		!strings.HasPrefix(deployResp.Object, archivePrefix+"photolib-backend-88801-"+deployResp.ID+"-"+jarDigest+".jar") {
		t.Fatalf("unexpected JAR deploy response: %+v", deployResp)
	}
	if len(localCommands) != 2 {
		t.Fatalf("expected 2 local commands (stage + restart), got %d", len(localCommands))
	}

	// Step 4: Native archive-only via OSS edge upload (activate=false).
	nativeStagingKey := uploadStagingPrefix + "88801-native01.tar.gz"
	ossMu.Lock()
	ossObjects[nativeStagingKey] = nativeBytes
	ossMu.Unlock()
	nativeBody := fmt.Sprintf(`{"object":%q,"name":%q,"format":"native","runId":"88801","commit":%q,"activate":false}`,
		nativeStagingKey, testNativeName, commit)
	reqNative := httptest.NewRequest(http.MethodPost, "/v1/deploy/photolib", strings.NewReader(nativeBody))
	reqNative.Header.Set("Authorization", "Bearer "+testToken)
	reqNative.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	handler.handleDeploy(w, reqNative)
	if w.Code != http.StatusOK {
		t.Fatalf("native archive deploy failed: %d %s", w.Code, w.Body.String())
	}
	var nativeResp struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Object string `json:"object"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &nativeResp); err != nil {
		t.Fatal(err)
	}
	if nativeResp.Status != "archived" || nativeResp.SHA256 != nativeDigest {
		t.Fatalf("unexpected native archive response: %+v", nativeResp)
	}
	if len(localCommands) != 2 {
		t.Fatalf("archive-only native deployment should not invoke local commands, got %d", len(localCommands))
	}

	// Verify staging objects were cleaned up and state JSONs were mirrored to OSS.
	if len(deletedKeys) != 2 {
		t.Fatalf("expected both staging objects deleted, got %v", deletedKeys)
	}
	if _, ok := ossObjects[stateDeploymentKey(deployResp.ID)]; !ok {
		t.Fatalf("expected JAR deployment record mirrored to OSS state, mirrored=%v", mirroredKeys)
	}
	if _, ok := ossObjects[stateDeploymentKey(nativeResp.ID)]; !ok {
		t.Fatalf("expected native deployment record mirrored to OSS state, mirrored=%v", mirroredKeys)
	}
	records, err := history(dir).list()
	if err != nil || len(records) != 2 {
		t.Fatalf("expected 2 persisted local records, got %d (%v)", len(records), err)
	}
}

func TestOSSObjectDeployRejectsInvalidOrOutOfScopeObjects(t *testing.T) {
	var deleted string
	handler := &relay{
		token:   testToken,
		maxSize: maxJARSize,
		logger:  slog.New(slog.DiscardHandler),
		history: history(t.TempDir()),
		openObject: func(_ context.Context, _ string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("not-a-valid-jar")), nil
		},
		deleteObject: func(_ context.Context, key string) error {
			deleted = key
			return nil
		},
	}

	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"outside prefix", `{"object":"photos/2026/a.jar","name":"` + testJARName + `","format":"jar","runId":"1"}`, http.StatusBadRequest},
		{"db snapshot key", `{"object":"` + dbSnapshotPrefix + `abc.sql.gz","name":"` + testJARName + `","format":"jar","runId":"1"}`, http.StatusBadRequest},
		{"path traversal", `{"object":"` + uploadStagingPrefix + `../secret.jar","name":"` + testJARName + `","format":"jar","runId":"1"}`, http.StatusBadRequest},
		{"wrong extension", `{"object":"` + uploadStagingPrefix + `1-a.tar.gz","name":"` + testJARName + `","format":"jar","runId":"1"}`, http.StatusBadRequest},
		{"invalid jar content", `{"object":"` + uploadStagingPrefix + `1-bad.jar","name":"` + testJARName + `","format":"jar","runId":"1"}`, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/deploy/photolib", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+testToken)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.handleDeploy(w, req)
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
		})
	}
	if deleted != uploadStagingPrefix+"1-bad.jar" {
		t.Fatalf("expected invalid staged upload to be cleaned up, got %q", deleted)
	}
}
