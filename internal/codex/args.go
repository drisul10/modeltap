package codex

import (
	"fmt"
	"path/filepath"
	"strconv"
)

// pureOverrides turn off the instruction files, skills, sub-agents, memories, apps, plugins, hooks,
// goals, tools, web search, and the environment, permission, collaboration, and apps instructions
// of FR-027.1.
var pureOverrides = []string{
	"-c", `approval_policy="never"`,
	"-c", "project_doc_max_bytes=0",
	"-c", "skills.include_instructions=false",
	"-c", "cloud.skills.enabled=false",
	"-c", "agents.enabled=false",
	"-c", "allow_login_shell=false", // FR-026.8
	"-c", `web_search="disabled"`,
	"-c", "include_environment_context=false",
	"-c", "include_permissions_instructions=false",
	"-c", "include_collaboration_mode_instructions=false",
	"-c", "include_apps_instructions=false",
	"-c", "tools.update_plan.enabled=false",
	"-c", "tools.experimental_request_user_input.enabled=false",
	"--disable", "shell_tool",
	"--disable", "shell_snapshot", // FR-026.8
	"--disable", "code_mode_host",
	"--disable", "unified_exec",
	"--disable", "memories",
	"--disable", "apps",
	"--disable", "plugins",
	"--disable", "hooks",
	"--disable", "goals",
	"--disable", "view_image",
	"--disable", "image_generation",
	"--disable", "standalone_web_search",
	"--disable", "tool_suggest",
	"--disable", "sleep_tool",
}

// agentOverrides keep the owner's configuration and the extras off, but leave the shell, which the
// model uses to read files, and the environment and permission instructions (FR-033.2). The shell
// snapshot and the login shell stay off (FR-026.8). The code-mode host stays on: codex 0.173.0 runs
// every tool call, the shell too, through its exec tool in that host, and with the host off the
// model reported that it had no command tool.
var agentOverrides = []string{
	"-c", `approval_policy="never"`,
	"-c", "project_doc_max_bytes=0",
	"-c", "skills.include_instructions=false",
	"-c", "cloud.skills.enabled=false",
	"-c", "agents.enabled=false",
	"-c", "allow_login_shell=false",
	"-c", `web_search="disabled"`,
	"-c", "include_collaboration_mode_instructions=false",
	"-c", "include_apps_instructions=false",
	"-c", "tools.experimental_request_user_input.enabled=false",
	"--disable", "shell_snapshot",
	"--disable", "memories",
	"--disable", "apps",
	"--disable", "plugins",
	"--disable", "hooks",
	"--disable", "goals",
	"--disable", "view_image",
	"--disable", "image_generation",
	"--disable", "standalone_web_search",
	"--disable", "tool_suggest",
	"--disable", "sleep_tool",
}

// profileName is the filesystem permission profile of an agent run (FR-033.2).
const profileName = "modeltap_agent"

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string { return strconv.Quote(s) }

// agentProfile lets the run read only the allowed folder, the Codex install folder, and the system
// paths of :minimal. workspace-write also lets it write the allowed folder.
func agentProfile(workDir, installDir, sandbox string) []string {
	access := "read"
	if sandbox == "workspace-write" {
		access = "write"
	}
	fs := fmt.Sprintf(`{":minimal"="read", %s=%s, %s="read"}`, tomlString(workDir), tomlString(access), tomlString(installDir))
	return []string{"-c", "permissions." + profileName + ".filesystem=" + fs, "-c", `default_permissions="` + profileName + `"`}
}

// appServerArgs are the arguments of `codex app-server` for one run. log_dir puts the run
// folder on the command line, so that FR-013.4 finds the run of an earlier modeltap process
// (FR-026.10), and keeps the codex logs of the run in the run folder.
func appServerArgs(dir string, agent *agentRun, image bool) []string {
	a := []string{"app-server", "-c", "log_dir=" + tomlString(filepath.Join(dir, "log"))}
	if agent == nil {
		for i := 0; i < len(pureOverrides); i += 2 {
			// FR-038.8: the models call the image generator through the code-mode host, as every tool.
			if f := pureOverrides[i+1]; image && (f == "image_generation" || f == "code_mode_host") {
				continue
			}
			a = append(a, pureOverrides[i], pureOverrides[i+1])
		}
		return a
	}
	a = append(a, agentOverrides...)
	return append(a, agentProfile(agent.workDir, agent.installDir, agent.sandbox)...)
}

// execArgs are the arguments of the `codex exec --json` fallback, as the recorded runs
// used them. Only pure mode runs on it, because developer instructions would have to go on the command
// line, where the process list shows them (FR-004.5). The prompt comes on standard input ("-"). -i
// takes several values, so the images come before -m.
func execArgs(dir, model, effort, schemaFile string, images []string) []string {
	a := []string{"exec", "--json", "--ephemeral", "--skip-git-repo-check", "-c", "log_dir=" + tomlString(filepath.Join(dir, "log")), "-s", "read-only"}
	a = append(a, pureOverrides...)
	a = append(a, "-c", "model_instructions_file="+tomlString(filepath.Join(dir, "system.txt")))
	if schemaFile != "" {
		a = append(a, "--output-schema", schemaFile)
	}
	for _, img := range images {
		a = append(a, "-i", img)
	}
	a = append(a, "-m", model)
	if effort != "" {
		a = append(a, "-c", "model_reasoning_effort="+tomlString(effort))
	}
	return append(a, "-")
}
