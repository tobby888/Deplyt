package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	productionDir       = "/opt/Photolib"
	sshConnectTimeout   = 30 * time.Second
	sshTransferTimeout  = 12 * time.Minute
	sshRestartTimeout   = 7 * time.Minute
	sshRetryDelay       = 15 * time.Second
	sshDownloadAttempts = 3
)

//go:embed restart.sh
var restartScript string

type productionDeployer interface {
	deploy(ctx context.Context, jar artifact, stageID, downloadURL string, logger *slog.Logger) error
	deployWithOptions(ctx context.Context, jar artifact, stageID, downloadURL string, opts dbSyncOptions, logger *slog.Logger) error
	isLocal() bool
}

type productionServer struct {
	address  string
	user     string
	password string
	hostKey  ssh.PublicKey
	dir      string
}

func (p productionServer) isLocal() bool { return false }

func (p productionServer) deployDir() string {
	if p.dir != "" {
		return p.dir
	}
	return productionDir
}

type localProductionServer struct {
	dir     string
	useSudo bool
	runner  func(ctx context.Context, timeout time.Duration, command string, stdin io.Reader) (string, error)
}

func (p localProductionServer) isLocal() bool { return true }

func (p localProductionServer) deployDir() string {
	if p.dir != "" {
		return p.dir
	}
	return productionDir
}

func (p localProductionServer) deploy(ctx context.Context, jar artifact, stageID, downloadURL string, logger *slog.Logger) error {
	return p.deployWithOptions(ctx, jar, stageID, downloadURL, dbSyncOptions{}, logger)
}

func (p localProductionServer) deployWithOptions(ctx context.Context, jar artifact, stageID, downloadURL string, opts dbSyncOptions, logger *slog.Logger) error {
	return deployThroughExecutor(ctx, p.deployDir(), jar, stageID, downloadURL, opts, logger, p.run)
}

func (p localProductionServer) run(ctx context.Context, timeout time.Duration, command string, stdin io.Reader) (string, error) {
	if p.runner != nil {
		return p.runner(ctx, timeout, command, stdin)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if p.useSudo {
		cmd = exec.CommandContext(ctx, "sudo", "-n", "--", "bash", "-c", command)
	} else {
		cmd = exec.CommandContext(ctx, "bash", "-c", command)
	}
	cmd.Stdin = stdin
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(output), ctx.Err()
	}
	return string(output), err
}

type dbSyncOptions struct {
	snapshotUploadURL       string
	restoreFrom             string
	restoreDownloadURL      string
	beforeRollbackUploadURL string
}

func (o dbSyncOptions) hasAny() bool {
	return o.snapshotUploadURL != "" || o.restoreFrom != "" || o.restoreDownloadURL != "" || o.beforeRollbackUploadURL != ""
}

func validatePresignedTransferURL(raw string) error {
	if raw == "" {
		return nil
	}
	if _, err := parseHTTPSEndpoint(raw); err != nil {
		return err
	}
	if strings.ContainsAny(raw, "'\"\\\r\n\x00") {
		return errors.New("presigned URL contains unsafe characters")
	}
	return nil
}

func buildRestartScript(opts dbSyncOptions) (string, error) {
	base := strings.ReplaceAll(restartScript, "\r\n", "\n")
	if opts.snapshotUploadURL == "" && opts.restoreDownloadURL == "" && opts.beforeRollbackUploadURL == "" {
		return base, nil
	}
	var prefix strings.Builder
	for _, entry := range []struct {
		name  string
		value string
	}{
		{"DB_SNAPSHOT_UPLOAD_URL", opts.snapshotUploadURL},
		{"DB_RESTORE_URL", opts.restoreDownloadURL},
		{"DB_BEFORE_ROLLBACK_UPLOAD_URL", opts.beforeRollbackUploadURL},
	} {
		if entry.value == "" {
			continue
		}
		if err := validatePresignedTransferURL(entry.value); err != nil {
			return "", fmt.Errorf("invalid %s: %w", entry.name, err)
		}
		// Keep presigned URLs on SSH stdin rather than in remote command arguments.
		fmt.Fprintf(&prefix, "%s='%s'\n", entry.name, entry.value)
	}
	prefix.WriteString(base)
	return prefix.String(), nil
}

func (p productionServer) deploy(ctx context.Context, jar artifact, stageID, downloadURL string, logger *slog.Logger) error {
	return p.deployWithOptions(ctx, jar, stageID, downloadURL, dbSyncOptions{}, logger)
}

func (p productionServer) deployWithOptions(ctx context.Context, jar artifact, stageID, downloadURL string, opts dbSyncOptions, logger *slog.Logger) error {
	return deployThroughExecutor(ctx, p.deployDir(), jar, stageID, downloadURL, opts, logger, p.run)
}

func deployThroughExecutor(
	ctx context.Context,
	deployDir string,
	jar artifact,
	stageID, downloadURL string,
	opts dbSyncOptions,
	logger *slog.Logger,
	execCmd func(ctx context.Context, timeout time.Duration, command string, stdin io.Reader) (string, error),
) error {
	// The presigned URL is sent over stdin, outside the command, curl arguments, and logs.
	curlConfig := fmt.Sprintf("url = %q\n", downloadURL)
	script, err := buildRestartScript(opts)
	if err != nil {
		return err
	}
	format := jar.effectiveFormat()
	stagedExt := ".jar"
	if format == artifactFormatNative {
		stagedExt = ".tar.gz"
	}
	for attempt := 1; ; attempt++ {
		// An earlier attempt may still be terminating on the server after a timeout.
		// Each attempt uses its own path so that it cannot overwrite the next one.
		runID := fmt.Sprintf("%s-%d", stageID, attempt)
		stagedPath := fmt.Sprintf("%s/.upload-%s%s", deployDir, runID, stagedExt)
		command := fmt.Sprintf(`curl -q --silent --fail --proto '=https' --connect-timeout 20 --max-time 660 --config - --output '%s' || { echo 'OSS download failed' >&2; exit 1; }`,
			stagedPath)
		var input io.Reader = strings.NewReader(curlConfig)
		if jar.file != nil {
			if _, err := jar.file.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("rewind staged artifact: %w", err)
			}
			command, input = "cat > '"+stagedPath+"'", jar.file
		}
		command = fmt.Sprintf(`set -eu; umask 077; %s; printf '%%s  %%s\n' '%s' '%s' | sha256sum --check --status`,
			command, jar.sha256, stagedPath)
		output, err := execCmd(ctx, sshTransferTimeout, command, input)
		if err == nil {
			logger.Info("production artifact transferred and verified", "attempt", attempt, "format", format)
			command := fmt.Sprintf("DEPLOY_DIR='%s' ARTIFACT_FORMAT='%s' ARTIFACT_NAME='%s' JAR_NAME='%s' RUN_ID='%s' bash -s",
				deployDir, format, jar.name, jar.name, runID)
			if opts.restoreFrom != "" {
				command = fmt.Sprintf("DEPLOY_DIR='%s' ARTIFACT_FORMAT='%s' ARTIFACT_NAME='%s' JAR_NAME='%s' RUN_ID='%s' RESTORE_DB_FROM='%s' bash -s",
					deployDir, format, jar.name, jar.name, runID, opts.restoreFrom)
			}
			output, err := execCmd(ctx, sshRestartTimeout, command, strings.NewReader(script))
			if err != nil {
				return fmt.Errorf("switch artifact and restart photolib: %w; output: %s", err, output)
			}
			logger.Info("production restart completed", "output", output, "format", format)
			return nil
		}
		logger.Warn("production artifact transfer or verification failed", "attempt", attempt, "format", format, "error", err, "output", output)
		if _, err := execCmd(ctx, sshConnectTimeout, "rm -f -- '"+stagedPath+"'", nil); err != nil {
			logger.Warn("remove incomplete production artifact", "path", stagedPath, "error", err)
		}
		if attempt == sshDownloadAttempts {
			return fmt.Errorf("transfer and verify artifact after %d attempts: %w", attempt, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sshRetryDelay):
		}
	}
}

func (p productionServer) run(ctx context.Context, timeout time.Duration, command string, stdin io.Reader) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	handshake, cancelHandshake := context.WithTimeout(ctx, sshConnectTimeout)
	defer cancelHandshake()
	conn, err := (&net.Dialer{}).DialContext(handshake, "tcp", p.address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := handshake.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return "", err
	}
	algorithms := []string{p.hostKey.Type()}
	if p.hostKey.Type() == ssh.KeyAlgoRSA {
		algorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	clientConfig := &ssh.ClientConfig{
		User:              p.user,
		Auth:              []ssh.AuthMethod{ssh.Password(p.password), ssh.KeyboardInteractive(p.answerPasswordPrompt)},
		HostKeyCallback:   ssh.FixedHostKey(p.hostKey),
		HostKeyAlgorithms: algorithms,
	}
	sshConn, channels, requests, err := ssh.NewClientConn(conn, p.address, clientConfig)
	if err != nil {
		return "", err
	}
	client := ssh.NewClient(sshConn, channels, requests)
	defer client.Close()
	cancelHandshake()
	deadline, _ = ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return "", err
	}
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	session.Stdin = stdin
	output, err := session.CombinedOutput(command)
	if ctx.Err() != nil {
		return string(output), ctx.Err()
	}
	return string(output), err
}

func (p productionServer) answerPasswordPrompt(_, _ string, questions []string, echo []bool) ([]string, error) {
	if len(questions) == 0 {
		return nil, nil
	}
	if len(questions) != 1 || echo[0] {
		return nil, errors.New("unexpected SSH authentication prompts")
	}
	return []string{p.password}, nil
}
