package project_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lenulus/dits/internal/project"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func TestLocate(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(top, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "sub"), 0o755))
	git(t, repo, "init", "-q")
	proj, err := project.Init(repo, "TEST")
	require.NoError(t, err)
	defer proj.DB.Close()
	assert.Empty(t, git(t, repo, "status", "--short"), "the private key could be committed")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "x")
	git(t, repo, "worktree", "add", "-q", "-b", "fix", filepath.Join(top, "fix login!"))
	git(t, repo, "worktree", "add", "-q", filepath.Join(repo, "inside"))
	git(t, repo, "worktree", "add", "-q", filepath.Join(top, "me"))
	require.NoError(t, os.Mkdir(filepath.Join(top, "fix login!", "deep"), 0o755))

	for dir, worktree := range map[string]string{
		repo: "", filepath.Join(repo, "sub"): "",
		filepath.Join(top, "fix login!"):         "fix-login",
		filepath.Join(top, "fix login!", "deep"): "fix-login",
		filepath.Join(repo, "inside"):            "inside",
		filepath.Join(top, "me"):                 "wt-me",
	} {
		root, name, err := project.Locate(dir)
		require.NoError(t, err, dir)
		assert.Equal(t, repo, root, dir)
		assert.Equal(t, worktree, name, dir)
	}
	_, _, err = project.Locate(top)
	assert.Error(t, err)
}

func TestUseAgent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	proj, err := project.Init(root, "TEST")
	require.NoError(t, err)
	defer proj.DB.Close()
	main := proj.Config.ActorID

	assert.Error(t, proj.UseAgent(ctx, "../evil"))
	require.NoError(t, proj.UseAgent(ctx, "w1"))
	w1 := proj.Config.ActorID
	assert.NotEqual(t, main, w1)
	require.NoError(t, proj.UseAgent(ctx, "W1"))
	assert.Equal(t, w1, proj.Config.ActorID)
	require.NoError(t, proj.UseAgent(ctx, "w2"))
	assert.NotEqual(t, w1, proj.Config.ActorID)

	// Saving the settings while acting as an agent must not change who the
	// project belongs to.
	proj.Config.ServerURL = "http://x"
	require.NoError(t, proj.SaveConfig())
	again, err := project.Load(root)
	require.NoError(t, err)
	defer again.DB.Close()
	assert.Equal(t, main, again.Config.ActorID)
	assert.Equal(t, "http://x", again.Config.ServerURL)
}
