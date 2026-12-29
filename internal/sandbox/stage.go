package sandbox

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mikomiel/subagent-guard/internal/config"
)

type stagedRole struct {
	Role      string   `json:"role"`
	Backend   string   `json:"backend"`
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

	tmp, err := os.CreateTemp(stageDir, "role-*.tmp")
	if err != nil {
		return "", nil, fmt.Errorf("create temp role file: %w", err)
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
		return "", nil, fmt.Errorf("chmod temp role file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return "", nil, fmt.Errorf("write temp role file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", nil, fmt.Errorf("close temp role file: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(stageDir, "role.json")); err != nil {
		return "", nil, fmt.Errorf("rename staged role file: %w", err)
	}
	keepTmp = true
	ok = true
	return stageDir, func() error { return os.RemoveAll(stageDir) }, nil
}
