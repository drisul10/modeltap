package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// The tool gate. Each run writes a policy file. agy starts `modeltap hook agy` before each
// tool call, and the hook answers from that policy. The runner checks each tool that ran against
// the same policy (FR-029.3), because agy runs a tool when its hook fails.

// PolicyEnv names the policy file of a run in the agy environment, which hook commands get.
const PolicyEnv = "MODELTAP_AGY_POLICY"

// HookTimeout is the hook timeout in seconds that hooks.json gives agy.
const HookTimeout = 10

const (
	policyFile = "modeltap-policy.json"
	hookName   = "modeltap"
)

// Policy modes.
const (
	ModePure  = "pure"
	ModeAgent = "agent"
)

// Policy is the tool policy of one run. Paths are real paths.
type Policy struct {
	Mode   string   `json:"mode"`
	Root   string   `json:"root"`             // the working folder, for relative paths
	Finish bool     `json:"finish,omitempty"` // a reply schema: the finish tool is allowed (FR-031.4)
	Files  []string `json:"files,omitempty"`  // attachment files (FR-032.4)
	Folder string   `json:"folder,omitempty"` // agent mode: the allowed folder (FR-033.3)
	Tools  []string `json:"tools,omitempty"`  // agent mode: the key's agy tools (FR-033.3)
	Image  bool     `json:"image,omitempty"`  // an image run: the only sub-agent is the image generator (FR-038.7)
}

// imageTools are the tools of an image run. agy gives the work to a sub-agent, which makes the image.
var imageTools = []string{"generate_image", "invoke_subagent"}

// imageAgent is the agy sub-agent that makes images.
const imageAgent = "image-generator"

// readTools read one file. pathTools also hold the tools that search folders. All of them need a path that the policy
// allows, so a call that names its path in an unknown argument is a deny.
var (
	readTools = map[string]bool{"read_file": true, "view_file": true}
	pathTools = map[string]bool{"read_file": true, "view_file": true, "grep_search": true, "find_by_name": true, "list_dir": true}
)

// Decide answers one tool call: allowed, or the reason for the deny.
func (p *Policy) Decide(name string, args map[string]any) (bool, string) {
	if p == nil {
		return false, "modeltap found no policy for this agy run"
	}
	if name == "finish" {
		if p.Finish {
			return true, ""
		}
		return false, "modeltap allows finish only for a reply schema"
	}
	paths, ok := pathArgs(args, p.Root)
	if !ok {
		return false, "modeltap allows only plain paths, without .., ~, or a link that leads nowhere"
	}
	switch p.Mode {
	case ModePure: // FR-029.2
		if readTools[name] && len(paths) > 0 && all(paths, p.isFile) {
			return true, ""
		}
		if readTools[name] && len(p.Files) > 0 {
			return false, "modeltap pure mode allows reading the attached files only"
		}
		return false, "modeltap pure mode allows no tools"
	case ModeAgent: // FR-033.3
		if !slices.Contains(p.Tools, name) {
			return false, fmt.Sprintf("this modeltap key does not allow the agy tool %s", name)
		}
		if p.Image && name == "invoke_subagent" && args["TypeName"] != imageAgent {
			return false, "modeltap allows only the image generator in an image run"
		}
		if pathTools[name] && len(paths) == 0 {
			return false, "modeltap allows file reads and searches with a path only"
		}
		for _, x := range paths {
			if !p.isFile(x) && !inside(x, p.Folder) {
				return false, fmt.Sprintf("modeltap allows only paths inside %s", p.Folder)
			}
		}
		return true, ""
	}
	return false, "the modeltap policy of this agy run has no valid mode"
}

func (p *Policy) isFile(x string) bool { return slices.Contains(p.Files, x) }

func all(xs []string, f func(string) bool) bool {
	for _, x := range xs {
		if !f(x) {
			return false
		}
	}
	return true
}

// pathKey reports whether a tool argument names a path, such as Path, AbsolutePath, SearchPath,
// DirectoryPath, TargetFile, or Cwd.
func pathKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range []string{"path", "file", "dir", "cwd", "uri"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// pathArgs returns the real paths of the path arguments, also of those inside other arguments. ok is false when one
// of them is a path that modeltap and agy can read in two ways.
func pathArgs(args map[string]any, root string) (paths []string, ok bool) {
	ok = true
	var walk func(v any, isPath bool)
	walk = func(v any, isPath bool) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				walk(e, isPath || pathKey(k))
			}
		case []any:
			for _, e := range x {
				walk(e, isPath)
			}
		case string:
			if !isPath || x == "" {
				return
			}
			p, good := plainPath(x, root)
			if !good {
				ok = false
				return
			}
			paths = append(paths, p)
		}
	}
	walk(args, false)
	return paths, ok
}

// scheme is the start of a URL.
var scheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// plainPath returns the real path of a path argument. A relative path counts from root. ok is false for a path that
// agy can resolve to another file than modeltap: .. behind a link, ~, white space at an end, a URL other than
// file:///, and a link whose target does not exist yet.
func plainPath(s, root string) (path string, ok bool) {
	if rest, found := strings.CutPrefix(s, "file://"); found {
		if !strings.HasPrefix(rest, "/") || strings.ContainsAny(rest, "%?#") {
			return "", false
		}
		s = rest
	}
	if s != strings.TrimSpace(s) || strings.HasPrefix(s, "~") || scheme.MatchString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return "", false
	}
	if slices.Contains(strings.Split(filepath.ToSlash(s), "/"), "..") {
		return "", false
	}
	if !filepath.IsAbs(s) {
		s = filepath.Join(root, s)
	}
	return realPath(s)
}

// realPath resolves the symbolic links of p. For a path that does not exist yet, it resolves the
// nearest folder above it that exists. ok is false when a part of the path exists and cannot be resolved.
func realPath(p string) (path string, ok bool) {
	p = filepath.Clean(p)
	rest := ""
	for d := p; ; {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(r, rest), true
		}
		if _, err := os.Lstat(d); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		up := filepath.Dir(d)
		if up == d {
			return p, true
		}
		rest = filepath.Join(filepath.Base(d), rest)
		d = up
	}
}

// inside reports whether the real path p is the folder or inside it.
func inside(p, folder string) bool {
	if folder == "" {
		return false
	}
	rel, err := filepath.Rel(folder, p)
	return err == nil && filepath.IsLocal(rel)
}

func writePolicy(path string, p *Policy) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func readPolicy(path string) (*Policy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p := &Policy{}
	if err := json.Unmarshal(b, p); err != nil {
		return nil, err
	}
	if p.Mode != ModePure && p.Mode != ModeAgent {
		return nil, fmt.Errorf("the policy has the mode %q", p.Mode)
	}
	return p, nil
}

// hooksJSON is a hooks.json with one PreToolUse hook for every tool.
func hooksJSON(command string) []byte {
	m := map[string]any{hookName: map[string]any{"PreToolUse": []any{map[string]any{"matcher": "*",
		"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": HookTimeout}}}}}}
	b, _ := json.MarshalIndent(m, "", "  ")
	return append(b, '\n')
}

// hookCommand is the shell command of the hook, which agy runs with sh -c.
func hookCommand(exe, policy string) string {
	c := shellQuote(exe) + " hook agy"
	if policy != "" {
		c += " --policy " + shellQuote(policy)
	}
	return c
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// writeWorkspaceHook writes .agents/hooks.json in the run folder of a pure-mode run (FR-029.2). The
// command names the policy file, so the hook needs no environment.
func writeWorkspaceHook(dir, exe, policy string) error {
	if err := os.Mkdir(filepath.Join(dir, ".agents"), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".agents", "hooks.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(hooksJSON(hookCommand(exe, policy))); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// GlobalHookPath is the hooks.json of the global customization root of agy in the agy home.
func GlobalHookPath(home string) string {
	return filepath.Join(home, ".gemini", "config", "hooks.json")
}

// writeGlobalHook writes the hook of agent mode to the agy home (FR-033.3). One file serves every
// run: the hook finds the policy of its run through PolicyEnv. The file changes only when its
// content changes, and the new content replaces the old in one rename.
func writeGlobalHook(home, exe string) error {
	path := GlobalHookPath(home)
	want := hooksJSON(hookCommand(exe, ""))
	if b, err := os.ReadFile(path); err == nil && bytes.Equal(b, want) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".hooks-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(want); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Hook answers one PreToolUse call of agy: `modeltap hook agy [--policy <file>]`. It reads the
// hook input from stdin and writes a decision to stdout. It always returns 0, because agy runs the
// tool when a hook exits with another code or writes no valid decision. Every problem is a deny.
// It reads no modeltap config: in the hook, HOME is the agy home.
func Hook(args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string) (code int) {
	decision := map[string]string{"decision": "deny", "reason": "modeltap could not check this tool call"}
	defer func() {
		if recover() != nil {
			decision = map[string]string{"decision": "deny", "reason": "modeltap could not check this tool call"}
		}
		b, _ := json.Marshal(decision)
		stdout.Write(append(b, '\n'))
		code = 0
	}()
	path := getenv(PolicyEnv)
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--policy" && i+1 < len(args):
			path = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--policy="):
			path = strings.TrimPrefix(args[i], "--policy=")
		}
	}
	if path == "" {
		decision["reason"] = "modeltap found no policy for this agy run"
		return 0
	}
	pol, err := readPolicy(path)
	if err != nil {
		decision["reason"] = "modeltap could not read the policy of this agy run"
		return 0
	}
	var in struct {
		HookEventName string `json:"hookEventName"`
		ToolCall      struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"toolCall"`
	}
	b, err := io.ReadAll(io.LimitReader(stdin, 16<<20))
	if err != nil || json.Unmarshal(b, &in) != nil || in.ToolCall.Name == "" {
		decision["reason"] = "modeltap could not read the tool call"
		return 0
	}
	if ok, why := pol.Decide(in.ToolCall.Name, in.ToolCall.Args); ok {
		decision = map[string]string{"decision": "allow"}
	} else {
		decision["reason"] = why
	}
	return 0
}
