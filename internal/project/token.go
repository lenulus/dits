package project

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// TokenEnv overrides the stored access token, for any server.
const TokenEnv = "DITS_TOKEN"

// storedToken is kept apart from config.json, which is world-readable. It names
// the server it is for, so that it is never sent to another one.
type storedToken struct {
	ServerURL string `json:"server_url"`
	Token     string `json:"token"`
}

func (p *Project) tokenPath() string {
	return filepath.Join(p.Root, DitsDir, "remote-token.json")
}

// RemoteToken returns the access token to present to a server, or "" if there
// is none for it.
func (p *Project) RemoteToken(serverURL string) (string, error) {
	if t := os.Getenv(TokenEnv); t != "" {
		return t, nil
	}
	data, err := os.ReadFile(p.tokenPath())
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading access token: %w", err)
	}
	var st storedToken
	if err := json.Unmarshal(data, &st); err != nil {
		return "", fmt.Errorf("parsing %s: %w", p.tokenPath(), err)
	}
	if st.ServerURL != serverURL {
		return "", nil
	}
	return st.Token, nil
}

// SaveRemoteToken stores the access token for a server, readable only by the
// current user. An empty token removes the stored one.
func (p *Project) SaveRemoteToken(serverURL, token string) error {
	// Remove first: writing to an existing file would keep its permissions.
	if err := os.Remove(p.tokenPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	if token == "" {
		return nil
	}
	data, err := json.MarshalIndent(storedToken{ServerURL: serverURL, Token: token}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p.tokenPath(), data, 0o600)
}
