package project

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lenulus/dits/internal/crypto"
	"github.com/lenulus/dits/internal/domain"
)

// AgentEnv names the agent that acts, where several share a project.
const AgentEnv = "DITS_AGENT"

// HasAgent says if an agent of that name has acted in this project before.
func (p *Project) HasAgent(name string) bool {
	if domain.ValidateActorName(name) != nil {
		return false
	}
	id, _ := crypto.LoadIdentity(p.agentDir(name))
	return id != nil
}

func (p *Project) agentDir(name string) string {
	return filepath.Join(p.Root, DitsDir, "agents", strings.ToLower(name))
}

// UseAgent makes the project act as one of several agents that share it. Each
// has an identity of its own, made the first time it is used, so that leases
// keep them apart and the history shows who did what.
func (p *Project) UseAgent(ctx context.Context, name string) error {
	if err := domain.ValidateActorName(name); err != nil {
		return err
	}
	dir := p.agentDir(name)
	id, err := crypto.LoadIdentity(dir)
	if err != nil {
		return fmt.Errorf("loading the identity of agent %s: %w", name, err)
	}
	if id == nil {
		if id, err = p.newAgent(ctx, dir); err != nil {
			return fmt.Errorf("making an identity for agent %s: %w", name, err)
		}
	}
	p.Agent, p.Identity, p.Config.ActorID = name, id, id.ActorID
	return nil
}

func (p *Project) newAgent(ctx context.Context, dir string) (*crypto.Identity, error) {
	unlock, err := p.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if id, err := crypto.LoadIdentity(dir); id != nil || err != nil {
		return id, err // someone else just made it
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := ignoreInGit(filepath.Dir(dir)); err != nil {
		return nil, err
	}
	id, err := crypto.GenerateIdentity()
	if err != nil {
		return nil, err
	}
	return id, crypto.SaveIdentity(dir, id)
}

// ignoreInGit keeps a directory out of the repository it may be in: it holds
// private keys.
func ignoreInGit(dir string) error {
	return os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0o644)
}
