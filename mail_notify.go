package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"
)

const (
	deplytDeployTemplateCode = "deplyt.deploy.succeeded"
	deplytSwitchTemplateCode = "deplyt.switch.succeeded"
)

type mailNotifier struct {
	endpoint       string
	token          string
	recipients     []string
	notifyOperator bool
	consoleURL     string
	client         *http.Client
	logger         *slog.Logger
}

func newMailNotifier(values map[string]string, consoleURL string, logger *slog.Logger) (*mailNotifier, error) {
	rawURL := strings.Trim(strings.TrimSpace(values["MAIL_SERVICE_URL"]), `'"`)
	token := strings.Trim(strings.TrimSpace(values["MAIL_SERVICE_TOKEN"]), `'"`)
	rawEmails := strings.Trim(strings.TrimSpace(values["DEPLOY_NOTIFY_EMAILS"]), `'"`)
	if rawURL == "" && token == "" && rawEmails == "" {
		return nil, nil
	}
	if rawURL == "" || token == "" {
		return nil, errors.New("MAIL_SERVICE_URL and MAIL_SERVICE_TOKEN must both be set to enable email notifications")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("MAIL_SERVICE_URL must be a valid http(s) base URL")
	}
	if strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("MAIL_SERVICE_TOKEN must not contain whitespace")
	}
	recipients, err := parseNotifyEmails(rawEmails)
	if err != nil {
		return nil, err
	}
	notifyOperator := true
	if raw := strings.TrimSpace(values["DEPLOY_NOTIFY_OPERATOR"]); raw != "" {
		v, err := parseBoolConfig(raw, "DEPLOY_NOTIFY_OPERATOR")
		if err != nil {
			return nil, err
		}
		notifyOperator = v
	}
	return &mailNotifier{
		endpoint:       strings.TrimRight(rawURL, "/") + "/api/v1/send",
		token:          token,
		recipients:     recipients,
		notifyOperator: notifyOperator,
		consoleURL:     consoleURL,
		client:         &http.Client{Timeout: 10 * time.Second, CheckRedirect: rejectRedirect},
		logger:         logger,
	}, nil
}

func parseNotifyEmails(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool)
	for _, p := range parts {
		email := strings.TrimSpace(p)
		if email == "" {
			continue
		}
		addr, err := mail.ParseAddress(email)
		if err != nil || addr.Address != email || !strings.Contains(email, "@") {
			return nil, fmt.Errorf("DEPLOY_NOTIFY_EMAILS contains invalid email address: %s", email)
		}
		key := strings.ToLower(email)
		if !seen[key] {
			seen[key] = true
			out = append(out, email)
		}
	}
	return out, nil
}

func (n *mailNotifier) notifyAsync(record deployment) {
	if n == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		n.notify(ctx, record)
	}()
}

func (n *mailNotifier) notify(ctx context.Context, record deployment) {
	if n == nil {
		return
	}
	recipients := n.resolveRecipients(record)
	if len(recipients) == 0 {
		return
	}
	templateCode, vars := n.buildTemplatePayload(record)
	for _, rcpt := range recipients {
		payload := map[string]any{
			"mode":           "async",
			"idempotencyKey": "deplyt-" + record.ID + "-" + strings.ToLower(rcpt),
			"priority":       2,
			"to":             rcpt,
			"templateCode":   templateCode,
			"variables":      vars,
		}
		if err := n.postSend(ctx, payload); err != nil && n.logger != nil {
			n.logger.Warn("send deployment notification email failed",
				"deployment_id", record.ID, "kind", record.Kind, "to", rcpt, "error", err)
		}
	}
}

func (n *mailNotifier) resolveRecipients(record deployment) []string {
	out := make([]string, 0, len(n.recipients)+1)
	seen := make(map[string]bool)
	for _, email := range n.recipients {
		key := strings.ToLower(email)
		if !seen[key] {
			seen[key] = true
			out = append(out, email)
		}
	}
	if n.notifyOperator {
		opEmail := strings.TrimSpace(record.Operator.Email)
		if opEmail != "" {
			if addr, err := mail.ParseAddress(opEmail); err == nil && addr.Address == opEmail {
				key := strings.ToLower(opEmail)
				if !seen[key] {
					seen[key] = true
					out = append(out, opEmail)
				}
			}
		}
	}
	return out
}

func (n *mailNotifier) buildTemplatePayload(record deployment) (string, map[string]string) {
	formatLabel := "JAR (JVM)"
	if record.effectiveFormat() == artifactFormatNative {
		formatLabel = "原生镜像 (Native)"
	}
	artifactName := strings.TrimSpace(record.OriginalName)
	if artifactName == "" {
		artifactName = record.Name
	}
	operator := formatOperator(record.Operator, record.Kind)
	finishedAt := time.Now()
	if record.Finished != nil {
		finishedAt = *record.Finished
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	finishedText := finishedAt.In(loc).Format("2006-01-02 15:04:05")

	if record.Kind == "switch" || record.Kind == "rollback" {
		actionLabel := "版本切换"
		if record.Kind == "rollback" {
			actionLabel = "版本回滚"
		}
		dbRestored := "仅切换制品（未回滚数据库）"
		if record.RestoreDatabase {
			dbRestored = "已同步回滚至部署前数据库快照"
		}
		return deplytSwitchTemplateCode, map[string]string{
			"actionLabel":      actionLabel,
			"formatLabel":      formatLabel,
			"artifactName":     artifactName,
			"commit":           record.Commit,
			"databaseRestored": dbRestored,
			"operator":         operator,
			"deploymentId":     record.ID,
			"finishedAt":       finishedText,
			"consoleUrl":       n.consoleURL,
		}
	}

	triggerSource := "GitHub Actions 自动部署"
	if record.Kind == "oss" {
		triggerSource = "控制台手动部署 OSS 制品"
	}
	return deplytDeployTemplateCode, map[string]string{
		"triggerSource": triggerSource,
		"formatLabel":   formatLabel,
		"artifactName":  artifactName,
		"commit":        record.Commit,
		"runId":         record.Run,
		"operator":      operator,
		"deploymentId":  record.ID,
		"finishedAt":    finishedText,
		"consoleUrl":    n.consoleURL,
	}
}

func formatOperator(op administrator, kind string) string {
	name := strings.TrimSpace(op.DisplayName)
	user := strings.TrimSpace(op.Username)
	switch {
	case name != "" && user != "" && name != user:
		return fmt.Sprintf("%s (@%s)", name, user)
	case name != "":
		return name
	case user != "":
		return user
	case kind == "deploy":
		return "GitHub Actions"
	default:
		return "系统操作"
	}
}

func (n *mailNotifier) postSend(ctx context.Context, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.token)
	res, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("PhotolibMail returned HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}
