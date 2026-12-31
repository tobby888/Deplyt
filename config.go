package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
	"golang.org/x/crypto/ssh"
)

const (
	deployModeLocal = "local"
	deployModeSSH   = "ssh"
)

type config struct {
	listenAddr string
	token      string
	deployMode string
	production productionDeployer
	archive    jarArchive
	manualOSS  *ossArtifact
	adminID    int64
	values     map[string]string
}

func parseDeployMode(values map[string]string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(values["PRODUCTION_DEPLOY_MODE"])); mode {
	case "":
		if strings.TrimSpace(values["PRODUCTION_SSH_HOST"]) != "" {
			return deployModeSSH, nil
		}
		return deployModeLocal, nil
	case deployModeLocal, deployModeSSH:
		return mode, nil
	default:
		return "", errors.New("PRODUCTION_DEPLOY_MODE must be local or ssh")
	}
}

func isLocalDeployConfig(values map[string]string) bool {
	mode, err := parseDeployMode(values)
	return err == nil && mode == deployModeLocal
}

func parseBoolConfig(raw, name string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false", "0", "no":
		return false, nil
	case "true", "1", "yes":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be true or false", name)
	}
}

func parseProductionDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return productionDir, nil
	}
	if strings.ContainsAny(dir, "'\"\\\r\n\x00") || !filepath.IsAbs(dir) {
		return "", errors.New("PRODUCTION_DEPLOY_DIR must be a safe absolute path")
	}
	return filepath.Clean(dir), nil
}

func loadConfig(path string) (config, error) {
	values, err := godotenv.Read(path)
	if err != nil {
		// A dotenv parse error can contain the original line, including secrets.
		return config{}, fmt.Errorf("cannot read or parse %s", path)
	}
	if values["DEPLOY_TOKEN"] == "" {
		return config{}, fmt.Errorf("DEPLOY_TOKEN is required in %s", path)
	}
	token := values["DEPLOY_TOKEN"]
	if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return config{}, errors.New("DEPLOY_TOKEN must have at least 32 characters and no whitespace")
	}
	mode, err := parseDeployMode(values)
	if err != nil {
		return config{}, err
	}
	deployDir, err := parseProductionDir(values["PRODUCTION_DEPLOY_DIR"])
	if err != nil {
		return config{}, err
	}
	var deployer productionDeployer
	if mode == deployModeLocal {
		useSudo, err := parseBoolConfig(values["PRODUCTION_USE_SUDO"], "PRODUCTION_USE_SUDO")
		if err != nil {
			return config{}, err
		}
		deployer = localProductionServer{
			dir:     deployDir,
			useSudo: useSudo,
		}
	} else {
		for _, key := range []string{"PRODUCTION_SSH_HOST", "PRODUCTION_SSH_PASSWORD", "PRODUCTION_SSH_HOST_KEY"} {
			if values[key] == "" {
				return config{}, fmt.Errorf("%s is required in %s when PRODUCTION_DEPLOY_MODE=ssh", key, path)
			}
		}
		port := values["PRODUCTION_SSH_PORT"]
		if port == "" {
			port = "22"
		}
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return config{}, errors.New("PRODUCTION_SSH_PORT must be between 1 and 65535")
		}
		hostKey, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(values["PRODUCTION_SSH_HOST_KEY"]))
		if err != nil || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
			return config{}, errors.New("PRODUCTION_SSH_HOST_KEY must contain one OpenSSH host public key")
		}
		user := values["PRODUCTION_SSH_USER"]
		if user == "" {
			user = "root"
		}
		deployer = productionServer{
			address:  net.JoinHostPort(values["PRODUCTION_SSH_HOST"], port),
			user:     user,
			password: values["PRODUCTION_SSH_PASSWORD"],
			hostKey:  hostKey,
			dir:      deployDir,
		}
	}
	addr := values["DEPLOY_LISTEN_ADDR"]
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	manual, err := loadOSSArtifact(values)
	if err != nil {
		return config{}, err
	}
	var archive jarArchive
	if manual == nil || values["OSS_ACCESS_KEY_ID"] != "" || values["OSS_ACCESS_KEY_SECRET"] != "" || values["OSS_ECS_RAM_ROLE"] != "" {
		archive, err = newArchive(values)
		if err != nil {
			return config{}, err
		}
	}
	if eciToken := values["ECI_DEPLOY_TOKEN"]; eciToken != "" {
		if len(eciToken) < 32 || strings.ContainsAny(eciToken, " \t\r\n") || eciToken == token {
			return config{}, errors.New("ECI_DEPLOY_TOKEN must be distinct from DEPLOY_TOKEN and have at least 32 characters and no whitespace")
		}
		if archive.uploadClient == nil {
			return config{}, errors.New("ECI_DEPLOY_TOKEN requires OSS archive credentials")
		}
	}
	var adminID int64
	if value := values["DEPLOY_ADMIN_PHOTOLIB_ID"]; value != "" {
		adminID, err = strconv.ParseInt(value, 10, 64)
		if err != nil || adminID <= 0 {
			return config{}, errors.New("DEPLOY_ADMIN_PHOTOLIB_ID must be a positive PhotoLib user ID")
		}
	}
	if strings.ContainsAny(values["GITHUB_ACTIONS_TOKEN"], " \t\r\n") {
		return config{}, errors.New("GITHUB_ACTIONS_TOKEN must not contain whitespace")
	}
	return config{
		archive:    archive,
		manualOSS:  manual,
		adminID:    adminID,
		values:     values,
		listenAddr: addr,
		token:      token,
		deployMode: mode,
		production: deployer,
	}, nil
}

func parseHTTPSEndpoint(value string) (*url.URL, error) {
	endpoint, err := url.Parse(value)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.Fragment != "" {
		return nil, errors.New("expected an HTTPS URL")
	}
	return endpoint, nil
}
