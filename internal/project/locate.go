package project

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lenulus/dits/internal/domain"
)

// Locate finds the project for a directory: in it or above it or, in a linked
// git worktree, in the same place in the main one. Worktrees of a repository
// thus share one project. It also returns the worktree's name, or "" elsewhere.
func Locate(dir string) (root, worktree string, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	top, mainTop := linkedWorktree(dir)
	if top != "" {
		worktree = agentNameFor(filepath.Base(top))
	}
	if root := findUp(dir); root != "" {
		return root, worktree, nil
	}
	if top != "" {
		if rel, err := filepath.Rel(top, dir); err == nil {
			if root := findUp(filepath.Join(mainTop, rel)); root != "" {
				return root, worktree, nil
			}
		}
	}
	return "", "", fmt.Errorf("not a DITS project (no .dits directory here or above); run 'dits init --project <KEY>' to create one")
}

func findUp(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, DitsDir, "config.json")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// linkedWorktree returns the top of the linked git worktree that holds dir, and
// of the repository's main one. Both are "" if dir is not in a linked worktree.
func linkedWorktree(dir string) (top, mainTop string) {
	for {
		dotGit := filepath.Join(dir, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			if info.IsDir() {
				return "", ""
			}
			data, err := os.ReadFile(dotGit)
			if err != nil {
				return "", ""
			}
			gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
			if !ok {
				return "", ""
			}
			gitDir = from(dir, gitDir)
			// Only a worktree's directory has this file; a submodule's has not.
			data, err = os.ReadFile(filepath.Join(gitDir, "commondir"))
			if err != nil {
				return "", ""
			}
			return dir, filepath.Dir(from(gitDir, strings.TrimSpace(string(data))))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

func from(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

var notInNames = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// agentNameFor turns a directory's name into one that an agent can have.
func agentNameFor(dir string) string {
	name := strings.Trim(notInNames.ReplaceAllString(dir, "-"), "-._")
	if domain.ValidateActorName(name[:min(len(name), 36)]) != nil {
		name = "wt-" + name // such as "me"
	}
	if len(name) > 36 { // leaves room for a number if the name is taken
		name = name[:36]
	}
	return strings.TrimRight(name, "-._")
}
