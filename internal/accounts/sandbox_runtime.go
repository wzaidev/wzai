package accounts

import (
	"encoding/json"
	"strings"

	"github.com/maibot/maibot/internal/db"
)

// RuntimeSandboxTarget is the decrypted, in-memory shape of an enabled SSH
// sandbox target used by the agent tool runtime. Secrets are never serialized.
type RuntimeSandboxTarget struct {
	ID                 uint
	AgentID            uint
	Name               string
	Host               string
	Port               int
	User               string
	AuthType           string
	PrivateKey         string `json:"-"`
	Password           string `json:"-"`
	WorkingDir         string
	HostKeyFingerprint string
	KnownHostsPath     string
	AllowNetwork       bool
	AllowedTools       []string
	Enabled            bool
}

// RuntimeSandboxTargets returns all enabled sandbox targets of an agent with
// credentials decrypted into memory. Callers must not log the returned secrets.
func (s *Service) RuntimeSandboxTargets(agentID uint) ([]RuntimeSandboxTarget, error) {
	if agentID == 0 {
		return nil, nil
	}
	var rows []db.SandboxTarget
	if err := s.db.Where("agent_id = ? AND enabled = ?", agentID, true).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]RuntimeSandboxTarget, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		t := RuntimeSandboxTarget{
			ID: row.ID, AgentID: row.AgentID, Name: row.Name, Host: row.Host, Port: row.Port,
			User: row.User, AuthType: row.AuthType, WorkingDir: row.WorkingDir,
			HostKeyFingerprint: row.HostKeyFingerprint, KnownHostsPath: row.KnownHostsPath,
			AllowNetwork: row.AllowNetwork, Enabled: row.Enabled,
		}
		if row.PrivateKeyEnc != "" {
			dec, err := s.decrypt(row.PrivateKeyEnc)
			if err != nil {
				return nil, err
			}
			t.PrivateKey = dec
		}
		if row.PasswordEnc != "" {
			dec, err := s.decrypt(row.PasswordEnc)
			if err != nil {
				return nil, err
			}
			t.Password = dec
		}
		if strings.TrimSpace(row.AllowedTools) != "" {
			_ = json.Unmarshal([]byte(row.AllowedTools), &t.AllowedTools)
		}
		out = append(out, t)
	}
	return out, nil
}
