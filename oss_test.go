package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"golang.org/x/crypto/ssh"
)

func TestOSSProductionEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, productionHost string
	}{
		{"defaults to the regional public endpoint", "", "photolib-test.oss-cn-hangzhou.aliyuncs.com"},
		{"uses the configured internal endpoint", "https://oss-cn-hangzhou-internal.aliyuncs.com/", "photolib-test.oss-cn-hangzhou-internal.aliyuncs.com"},
		{"rejects acceleration", "https://oss-accelerate.aliyuncs.com", ""},
		{"rejects bucket acceleration", "https://photolib-test.oss-accelerate-overseas.aliyuncs.com", ""},
		{"rejects HTTP", "http://oss-cn-hangzhou.aliyuncs.com", ""},
		{"rejects object paths", "https://oss-cn-hangzhou.aliyuncs.com/object", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive, err := newArchive(map[string]string{
				"OSS_BUCKET": "photolib-test", "OSS_REGION": "cn-hangzhou",
				"OSS_ACCESS_KEY_ID": "test-key", "OSS_ACCESS_KEY_SECRET": "test-secret",
				"OSS_PRODUCTION_ENDPOINT": tc.endpoint,
			})
			if tc.productionHost == "" {
				if err == nil || !strings.Contains(err.Error(), "OSS_PRODUCTION_ENDPOINT") {
					t.Fatalf("expected a production endpoint configuration error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			key := archivePrefix + testJARName
			download, err := archive.downloadURL(t.Context(), key)
			if err != nil || !strings.HasPrefix(download, "https://"+tc.productionHost+"/"+key+"?") {
				t.Fatalf("expected a download URL on %s, got %v", tc.productionHost, err)
			}
			snapshotKey := dbSnapshotKey("abc123")
			snapshotUpload, err := archive.uploadURL(t.Context(), snapshotKey)
			if err != nil || !strings.HasPrefix(snapshotUpload, "https://"+tc.productionHost+"/"+snapshotKey+"?") ||
				!strings.Contains(snapshotUpload, "x-oss-signature=") {
				t.Fatalf("expected a snapshot upload URL on %s, got %q (%v)", tc.productionHost, snapshotUpload, err)
			}
			snapshotPresign, err := archive.productionClient.Presign(t.Context(), &oss.PutObjectRequest{
				Bucket:      oss.Ptr("photolib-test"),
				Key:         oss.Ptr(snapshotKey),
				ContentType: oss.Ptr("application/gzip"),
			}, func(options *oss.PresignOptions) { options.Expires = deployTimeout })
			if err != nil {
				t.Fatal(err)
			}
			if got := snapshotPresign.SignedHeaders["Content-Type"]; got != "application/gzip" || len(snapshotPresign.SignedHeaders) != 1 {
				t.Fatalf("unexpected SignedHeaders for snapshot upload: %+v", snapshotPresign.SignedHeaders)
			}
			upload, err := archive.uploadClient.Presign(t.Context(), &oss.PutObjectRequest{
				Bucket: oss.Ptr("photolib-test"), Key: oss.Ptr(key),
			})
			if err != nil || !strings.HasPrefix(upload.URL, "https://photolib-test.oss-accelerate.aliyuncs.com/"+key+"?") {
				t.Fatalf("expected an accelerated upload URL, got %v", err)
			}
		})
	}
}

func TestOSSPresignedDownloadAndRedirectRejection(t *testing.T) {
	const query = "x-oss-signature=test%2Bsignature&x-oss-security-token=test-token"
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/"+testJARName+"?"+query, http.StatusFound)
			return
		}
		if r.URL.Path != "/"+testJARName || r.Header.Get("Authorization") != "" || r.URL.RawQuery != query {
			http.Error(w, "invalid presigned URL", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "artifact")
	}))
	defer source.Close()

	artifact, err := loadOSSArtifact(map[string]string{
		"OSS_ARTIFACT_URL":    source.URL + "/" + testJARName + "?" + query,
		"OSS_ARTIFACT_SHA256": fmt.Sprintf("%064x", 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := outboundClient(time.Second)
	client.Transport = source.Client().Transport
	result, err := artifact.download(t.Context(), client, maxJARSize)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	body, err := io.ReadAll(result)
	if err != nil || string(body) != "artifact" {
		t.Fatalf("download = %q, %v", body, err)
	}
	artifact.url = source.URL + "/redirect?" + query
	if _, err := artifact.download(t.Context(), client, maxJARSize); err == nil ||
		!strings.Contains(err.Error(), "HTTP 302") || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("unexpected redirect response: %v", err)
	}
}

func TestBearerOSSDeploymentStreamsVerifiedJARToProduction(t *testing.T) {
	data := makeTestJAR(t)
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer oss-token" {
			t.Error("missing OSS bearer token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(data)
	}))
	defer source.Close()
	digest := sha256.Sum256(data)
	artifact, err := loadOSSArtifact(map[string]string{
		"OSS_ARTIFACT_URL": source.URL + "/" + testJARName, "OSS_ARTIFACT_SHA256": fmt.Sprintf("%x", digest),
		"OSS_ACCESS_TOKEN": "oss-token",
	})
	if err != nil {
		t.Fatal(err)
	}

	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(key)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_ = listener.SetDeadline(time.Now().Add(5 * time.Second))
	result := make(chan error, 1)
	go func() {
		err := expectSSHCommand(listener, server, func(command string, body []byte) error {
			if !strings.Contains(command, "cat > ") || strings.Contains(command, "oss-token") ||
				!strings.Contains(command, fmt.Sprintf("%x", digest)) || !bytes.Equal(body, data) {
				return fmt.Errorf("unexpected SSH transfer")
			}
			return nil
		})
		if err != nil {
			_ = listener.Close()
			result <- err
			return
		}
		result <- expectSSHCommand(listener, server, func(command string, body []byte) error {
			if !strings.Contains(command, "photolib-backend-oss-") || string(body) != restartScript {
				return fmt.Errorf("unexpected SSH activation")
			}
			return nil
		})
	}()

	p := productionServer{address: listener.Addr().String(), hostKey: key.PublicKey(), user: "root"}
	s := &relay{maxSize: maxJARSize, logger: slog.New(slog.DiscardHandler), history: history(t.TempDir()), deploy: p.deploy}
	w := httptest.NewRecorder()
	user := consoleIdentity{administrator: administrator{ID: "27", Username: "member"}, Allowed: true}
	s.handleOSS(artifact, source.Client())(w, httptest.NewRequest(http.MethodPost, "/api/deployments/oss", nil), user)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	records, err := s.history.list()
	if w.Code != http.StatusNoContent || err != nil || len(records) != 1 || records[0].Status != "succeeded" ||
		records[0].Kind != "oss" || records[0].Archived || records[0].Operator != user.administrator {
		t.Fatalf("unexpected manual deployment result: %d %v %v", w.Code, records, err)
	}
}

func TestOSSEdgeUploadURLAndLocalServerClient(t *testing.T) {
	archive, err := newArchive(map[string]string{
		"OSS_BUCKET":              "photolib-test",
		"OSS_REGION":              "cn-hangzhou",
		"OSS_PRODUCTION_ENDPOINT": "https://oss-cn-hangzhou-internal.aliyuncs.com",
		"OSS_ACCESS_KEY_ID":       "test-key",
		"OSS_ACCESS_KEY_SECRET":   "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !archive.useProductionForServer {
		t.Fatal("expected local mode without PRODUCTION_SSH_HOST to use productionClient for server OSS calls")
	}

	key := uploadStagingPrefix + "98765-abc.jar"
	edgeURL, err := archive.presignArtifactUploadURL(t.Context(), key, "application/java-archive")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(edgeURL, "https://photolib-test.oss-accelerate.aliyuncs.com/"+key+"?") ||
		!strings.Contains(edgeURL, "x-oss-signature=") {
		t.Fatalf("expected OSS edge accelerate upload URL, got %q", edgeURL)
	}

	// Verify serverClient uses internal endpoint for ListObjectsV2 (with pagination), GetObject, CopyObject, PutJSON, and DeleteObject.
	var listCalls, copyCalls, putCalls, deleteCalls int
	archive.productionClient = oss.NewClient(oss.LoadDefaultConfig().
		WithRegion("cn-hangzhou").
		WithEndpoint("https://oss-cn-hangzhou-internal.aliyuncs.com").
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test-key", "test-secret")).
		WithHttpClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "photolib-test.oss-cn-hangzhou-internal.aliyuncs.com" {
				t.Errorf("expected internal OSS endpoint host, got %s", r.URL.Host)
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
				listCalls++
				var xmlBody string
				if listCalls == 1 {
					xmlBody = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>photolib-test</Name>
  <IsTruncated>true</IsTruncated>
  <NextContinuationToken>page-2</NextContinuationToken>
  <Contents>
    <Key>deplyt/photolib/a.jar</Key>
    <LastModified>2026-12-12T10:00:00.000Z</LastModified>
    <Size>123</Size>
  </Contents>
</ListBucketResult>`
				} else {
					if r.URL.Query().Get("continuation-token") != "page-2" {
						t.Errorf("missing continuation-token on page 2: %s", r.URL.RawQuery)
					}
					xmlBody = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>photolib-test</Name>
  <IsTruncated>false</IsTruncated>
  <Contents>
    <Key>deplyt/photolib/b.jar</Key>
    <LastModified>2026-12-12T11:00:00.000Z</LastModified>
    <Size>456</Size>
  </Contents>
</ListBucketResult>`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/xml"}},
					Body:       io.NopCloser(strings.NewReader(xmlBody)),
				}, nil
			case r.Method == http.MethodGet && r.URL.Path == "/"+stateAccessKey:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"issuer":"https://photolib.example.com","users":{}}`)),
				}, nil
			case r.Method == http.MethodPut && r.Header.Get("x-oss-copy-source") != "":
				copyCalls++
				if r.Header.Get("x-oss-forbid-overwrite") != "true" ||
					r.Header.Get("x-oss-object-acl") != "private" ||
					r.Header.Get("x-oss-metadata-directive") != "REPLACE" {
					t.Errorf("unexpected copy headers: %+v", r.Header)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/xml"}},
					Body:       io.NopCloser(strings.NewReader(`<CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult>`)),
				}, nil
			case r.Method == http.MethodPut && r.URL.Path == "/"+stateAccessKey:
				putCalls++
				if r.Header.Get("x-oss-object-acl") != "private" || r.Header.Get("x-oss-forbid-overwrite") != "" {
					t.Errorf("unexpected putJSON headers: %+v", r.Header)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			case r.Method == http.MethodDelete && r.URL.Path == "/"+key:
				deleteCalls++
				return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody}, nil
			default:
				t.Errorf("unexpected OSS request: %s %s", r.Method, r.URL.String())
				return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: http.NoBody}, nil
			}
		})}))

	objects, err := archive.listObjects(t.Context(), archivePrefix)
	if err != nil || len(objects) != 2 || listCalls != 2 {
		t.Fatalf("listObjects failed: len=%d calls=%d err=%v", len(objects), listCalls, err)
	}
	if objects[0].Key != "deplyt/photolib/a.jar" || objects[1].Size != 456 {
		t.Fatalf("unexpected listed objects: %+v", objects)
	}
	raw, err := archive.getObject(t.Context(), stateAccessKey, 4096)
	if err != nil || !strings.Contains(string(raw), "photolib.example.com") {
		t.Fatalf("getObject failed: %q %v", string(raw), err)
	}
	if err := archive.copyArchive(t.Context(), key, archivePrefix+testJARName, strings.Repeat("a", 64)); err != nil || copyCalls != 1 {
		t.Fatalf("copyArchive failed: calls=%d err=%v", copyCalls, err)
	}
	if err := archive.putJSON(t.Context(), stateAccessKey, []byte(`{}`)); err != nil || putCalls != 1 {
		t.Fatalf("putJSON failed: calls=%d err=%v", putCalls, err)
	}
	if err := archive.deleteObject(t.Context(), key); err != nil || deleteCalls != 1 {
		t.Fatalf("deleteObject failed: calls=%d err=%v", deleteCalls, err)
	}
}
