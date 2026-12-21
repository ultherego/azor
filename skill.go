package main

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed claude/azor/SKILL.md
var skillText []byte

//go:embed DOCS.md
var docsText []byte

const managedSkill = "<!-- Managed by azor install-skill. -->"

func cmdInstallSkill(w io.Writer, args []string) error {
	var agents []string
	switch {
	case len(args) == 0:
		for _, agent := range []string{"claude", "codex"} {
			if _, err := exec.LookPath(agent); err == nil {
				agents = append(agents, agent)
			}
		}
		if len(agents) == 0 {
			fmt.Fprintln(w, "Claude Code and Codex were not found on PATH. Use azor install-skill claude or codex to select one explicitly.")
			return nil
		}
	case len(args) == 1 && (args[0] == "claude" || args[0] == "codex"):
		agents = args
	default:
		return fmt.Errorf("usage: azor install-skill [claude|codex]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	var failures []error
	for _, agent := range agents {
		base := filepath.Join(home, ".agents")
		if agent == "claude" {
			base = os.Getenv("CLAUDE_CONFIG_DIR")
			if base == "" {
				base = filepath.Join(home, ".claude")
			}
		}
		if err := installSkill(w, filepath.Join(base, "skills", "azor"), agent == "claude"); err != nil {
			failures = append(failures, fmt.Errorf("%s skill: %w", agent, err))
		}
	}
	return errors.Join(failures...)
}

// The original Claude installer also updates legacy Azor skills and replaces
// its old directory link. Codex installs preserve independently managed skills.
func installSkill(w io.Writer, dir string, claude bool) error {
	p := filepath.Join(dir, "SKILL.md")
	if i, err := os.Lstat(dir); err == nil && i.Mode()&os.ModeSymlink != 0 {
		if !claude {
			return fmt.Errorf("%s is a link; manage it at its target", short(dir))
		}
		if err := os.Remove(dir); err != nil { // the link only
			return err
		}
		fmt.Fprintln(w, "removed the old link", short(dir))
	} else if err == nil && !i.IsDir() {
		return fmt.Errorf("%s is not a directory; nothing was changed", short(dir))
	}
	if i, err := os.Lstat(p); err == nil {
		if !i.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file; nothing was changed", short(p))
		}
		old, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Equal(old, skillText) {
			fmt.Fprintln(w, short(p), "is up to date")
			if claude {
				printHook(w)
			}
			return nil
		}
		if !isAzorSkill(old) || (!claude && !bytes.Contains(old, []byte(managedSkill))) {
			return fmt.Errorf("%s is managed separately; nothing was changed", short(p))
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".SKILL-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(skillText)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return err
	}
	fmt.Fprintln(w, "installed", short(p))
	if claude {
		printHook(w)
	}
	return nil
}

// isAzorSkill reads only the front matter: "name: azor".
func isAzorSkill(b []byte) bool {
	s := string(b)
	if !strings.HasPrefix(s, "---\n") {
		return false
	}
	head, _, ok := strings.Cut(s[4:], "\n---")
	if !ok {
		return false
	}
	for _, l := range strings.Split(head, "\n") {
		if strings.TrimSpace(l) == "name: azor" {
			return true
		}
	}
	return false
}

// printHook shows the hook to add by hand: settings.json is the user's file
// and is never edited here.
func printHook(w io.Writer) {
	bin, err := os.Executable()
	if err != nil {
		bin = "azor"
	} else if r, err := filepath.EvalSymlinks(bin); err == nil {
		bin = r
	}
	fmt.Fprintf(w, `
For one line of the current state when a session starts, add this hook to
~/.claude/settings.json yourself (Azor does not edit it):

  "hooks": { "SessionStart": [ { "matcher": "startup|resume",
    "hooks": [ { "type": "command", "command": %q, "timeout": 3 } ] } ] }
`, fmt.Sprintf("%q brief 2>/dev/null || true", bin))
}
