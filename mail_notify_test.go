package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestMailNotifierDeployAndSwitchTemplates(t *testing.T) {
	var mu sync.Mutex
	var received []map[string]any
	var authHeader string

	mailServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/send" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		authHeader = r.Header.Get("Authorization")
		received = append(received, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"OK","data":{"id":"1","status":"PENDING"}}`))
	}))
	defer mailServer.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	notifier, err := newMailNotifier(map[string]string{
		"MAIL_SERVICE_URL":       mailServer.URL,
		"MAIL_SERVICE_TOKEN":     "pm_deplyt_test_token_1234567890",
		"DEPLOY_NOTIFY_EMAILS":   "ops@example.test, admin@example.test",
		"DEPLOY_NOTIFY_OPERATOR": "true",
	}, "https://deploy.example.test", logger)
	if err != nil {
		t.Fatalf("newMailNotifier failed: %v", err)
	}

	now := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)
	notifier.notify(context.Background(), deployment{
		ID:           "dep123",
		Kind:         "deploy",
		Format:       artifactFormatNative,
		OriginalName: "photolib-native-99.tar.gz",
		Commit:       "abcdef1234567890abcdef1234567890abcdef12",
		Run:          "99001",
		Finished:     &now,
	})

	mu.Lock()
	if authHeader != "Bearer pm_deplyt_test_token_1234567890" {
		t.Fatalf("unexpected auth header: %q", authHeader)
	}
	if len(received) != 2 {
		t.Fatalf("expected 2 emails for deploy, got %d", len(received))
	}
	first := received[0]
	if first["templateCode"] != deplytDeployTemplateCode || first["mode"] != "async" {
		t.Fatalf("unexpected deploy payload: %v", first)
	}
	vars := first["variables"].(map[string]any)
	if vars["formatLabel"] != "原生镜像 (Native)" || vars["runId"] != "99001" {
		t.Fatalf("unexpected deploy vars: %v", vars)
	}
	received = nil
	mu.Unlock()

	// Switch event with operator email deduplicated against fixed list
	notifier.notify(context.Background(), deployment{
		ID:              "sw456",
		Kind:            "switch",
		Format:          artifactFormatJAR,
		OriginalName:    "photolib-backend-1.jar",
		Commit:          "1111111111111111111111111111111111111111",
		RestoreDatabase: true,
		Operator:        administrator{ID: "1", Username: "admin", DisplayName: "系统管理员", Email: "admin@example.test"},
		Finished:        &now,
	})

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected deduplicated 2 emails for switch, got %d", len(received))
	}
	sw := received[0]
	if sw["templateCode"] != deplytSwitchTemplateCode {
		t.Fatalf("expected switch template, got %v", sw["templateCode"])
	}
	swVars := sw["variables"].(map[string]any)
	if swVars["actionLabel"] != "版本切换" || swVars["databaseRestored"] != "已同步回滚至部署前数据库快照" {
		t.Fatalf("unexpected switch vars: %v", swVars)
	}
}

func TestMailNotifierFailureDoesNotBlockDeployment(t *testing.T) {
	mailServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer mailServer.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	notifier, err := newMailNotifier(map[string]string{
		"MAIL_SERVICE_URL":     mailServer.URL,
		"MAIL_SERVICE_TOKEN":   "pm_deplyt_test_token_1234567890",
		"DEPLOY_NOTIFY_EMAILS": "ops@example.test",
	}, "https://deploy.example.test", logger)
	if err != nil {
		t.Fatal(err)
	}

	r := &relay{
		history:       history(t.TempDir()),
		logger:        logger,
		notifySuccess: notifier.notifyAsync,
	}
	rec := httptest.NewRecorder()
	ok := r.finishDeployment(rec, deployment{
		ID:     "aaaaaaaaaaaaaaaaaaaaaaaaaa",
		Kind:   "deploy",
		Format: artifactFormatJAR,
		Name:   "photolib-backend-1.jar",
		SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
	}, nil, logger)
	if !ok {
		t.Fatal("deployment completion should succeed even if PhotolibMail returns 503")
	}
}
