package sandbox

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mikomiel/subagent-guard/internal/config"
)

type stagedRole struct {
	Role      string   `json:"role"`
	Backend   string   `json:"backend"`
	Binary    string   `json:"binary,omitempty"`
	Provider  string   `json:"provider"`
	Model     string   `json:"model"`
	APIFamily string   `json:"api_family,omitempty"`
	BaseURL   string   `json:"base_url,omitempty"`
	APIKeyEnv string   `json:"api_key_env,omitempty"`
	MaxTurns  int      `json:"max_turns,omitempty"`
	Effort    string   `json:"effort"`
	Readonly  bool     `json:"readonly"`
	Tools     []string `json:"tools"`
	MaxHeapMB int      `json:"max_heap_mb"`
	TimeoutS  int      `json:"timeout_s"`
}

// StageRoleConfig creates a private 0700 staging directory under parentDir
// containing only the resolved role configuration in 0600 role.json.
func StageRoleConfig(parentDir, roleName string, role config.RoleConfig) (string, func() error, error) {
	return StageRoleConfigWithModels(parentDir, roleName, role, "")
}

// StageRoleConfigWithModels creates a private 0700 staging directory under
// parentDir containing 0600 role.json and, when piModelsPath is set for a pi
// role, a validated 0600 copy at models.json.
func StageRoleConfigWithModels(parentDir, roleName string, role config.RoleConfig, piModelsPath string) (string, func() error, error) {
	stageDir := filepath.Join(parentDir, "stage")
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		return "", nil, fmt.Errorf("create stage directory: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return "", nil, fmt.Errorf("chmod stage directory: %w", err)
	}

	tools := role.Tools
	if tools == nil {
		tools = []string{}
	}
	payload, err := jsonv2.Marshal(stagedRole{
		Role:      roleName,
		Backend:   role.Backend,
		Binary:    role.Binary,
		Provider:  role.Provider,
		Model:     role.Model,
		APIFamily: role.APIFamily,
		BaseURL:   role.BaseURL,
		APIKeyEnv: role.APIKeyEnv,
		MaxTurns:  role.MaxTurns,
		Effort:    role.Effort,
		Readonly:  role.Readonly,
		Tools:     tools,
		MaxHeapMB: role.MaxHeapMB,
		TimeoutS:  role.TimeoutS,
	})
	if err != nil {
		return "", nil, fmt.Errorf("encode staged role: %w", err)
	}
	payload = append(payload, '\n')

	if err := writeStagedFile(stageDir, "role-*.tmp", "role.json", payload); err != nil {
		return "", nil, fmt.Errorf("stage role.json: %w", err)
	}
	if piModelsPath != "" && role.Backend == "pi" {
		if err := stageModelsFile(stageDir, piModelsPath); err != nil {
			return "", nil, err
		}
	}
	ok = true
	return stageDir, func() error { return os.RemoveAll(stageDir) }, nil
}

func stageModelsFile(stageDir, piModelsPath string) (err error) {
	cleanPath := filepath.Clean(piModelsPath)
	if !filepath.IsAbs(cleanPath) || cleanPath == "/" {
		return errors.New("pi_models_path must be an absolute non-root path")
	}
	linfo, err := os.Lstat(cleanPath)
	if err != nil {
		return fmt.Errorf("lstat pi_models_path: %w", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("pi_models_path must not be a symlink")
	}
	if !linfo.Mode().IsRegular() {
		return errors.New("pi_models_path must be a regular file")
	}
	parentDir, err := filepath.EvalSymlinks(filepath.Dir(cleanPath))
	if err != nil {
		return fmt.Errorf("resolve pi_models_path directory: %w", err)
	}
	f, err := os.OpenInRoot(parentDir, filepath.Base(cleanPath))
	if err != nil {
		return fmt.Errorf("open pi_models_path: %w", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close pi_models_path: %w", cerr)
		}
	}()
	stat, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat pi_models_path: %w", err)
	}
	if !stat.Mode().IsRegular() {
		return errors.New("pi_models_path must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, config.MaxConfigBytes+1))
	if err != nil {
		return fmt.Errorf("read pi_models_path: %w", err)
	}
	if len(data) > config.MaxConfigBytes {
		return fmt.Errorf("pi_models_path exceeds maximum size of %d bytes", config.MaxConfigBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("pi_models_path must contain a JSON object")
	}
	var obj map[string]jsontext.Value
	if err := jsonv2.Unmarshal(trimmed, &obj); err != nil {
		return fmt.Errorf("decode pi_models_path: %w", err)
	}
	if err := writeStagedFile(stageDir, "models-*.tmp", "models.json", data); err != nil {
		return fmt.Errorf("stage models.json: %w", err)
	}
	return nil
}

func writeStagedFile(stageDir, pattern, destName string, payload []byte) error {
	tmp, err := os.CreateTemp(stageDir, pattern)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(stageDir, destName)); err != nil {
		return fmt.Errorf("rename staged file: %w", err)
	}
	keepTmp = true
	return nil
}
