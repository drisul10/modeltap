package config

// Template is the file that `modeltap config init` writes (FR-017.8). Its values are the defaults.
const Template = `# modeltap config. Unknown keys and wrong value types stop modeltap (FR-017.10).

# Claude Code config folder that holds your login, for example "~/.claude".
# "default" leaves CLAUDE_CONFIG_DIR unset. "off" runs modeltap without Claude Code. modeltap does not
# start while this is empty (FR-003.6).
profile = ""

# Path of the claude executable, with ~ or absolute. Not a shell function or alias (FR-003.1).
claude_path = "~/.local/bin/claude"

# Absolute paths of the Codex CLI and the agy (Antigravity) CLI (FR-026.1, FR-028.1).
codex_path = "~/.local/bin/codex"
agy_path = "~/.local/bin/agy"
opencode_path = "~/.opencode/bin/opencode" # FR-037.1

# Backend homes: folders that modeltap owns (FR-026.2, FR-028.2, FR-037.2). ` + "`modeltap setup`" + ` fills them with a link
# to the sign-in that you have, so that your own instructions, skills, and settings do not reach a run (FR-044).
# Empty: the models of that backend are left out of the model list (FR-025.2).
# To sign in to a home without the setup:
#   CODEX_HOME=~/.local/share/modeltap/codex-home codex login
#   HOME=~/.local/share/modeltap/agy-home agy login
#   HOME=~/.local/share/modeltap/opencode-home opencode auth login opencode --method device --standalone
codex_home = ""
agy_home = ""
opencode_home = ""

# Where the sign-in of agy is: "own" is agy_home, and "shared" is the sign-in that you use with agy (FR-044.3).
agy_sign_in = "own"

# OpenCode provider of a model name without one: "opencode/deepseek-v4.1-flash" runs
# "opencode-go/deepseek-v4.1-flash". "opencode/<provider>/<model>" names another provider (FR-036.2).
opencode_provider = "opencode-go"

# Find more accounts in the home folder (FR-040): ~/.claude-<name> is the provider "claude-<name>",
# ~/.codex-<name> is "codex-<name>", and ~/.agy-<name>/gemini is "agy-<name>". false: only the default
# accounts and the ones of account_folders work.
discover_accounts = true

# Accounts in other folders, for example { codex-work = "~/work/codex" } (FR-040.6).
account_folders = {}

# Jev of TypeSafe, POST /v1/systemone (FR-041). The key file holds your TypeSafe key, and only you may
# read it (chmod 600). Without the file, Jev is off.
jev_url = "https://api.typesafe.ai"
jev_key_file = "~/.config/modeltap/jev.key"

# How modeltap drives codex: "app-server" streams text deltas and reads the rate limits before each
# turn. "exec" is the fallback without deltas and without that check, for pure mode only.
codex_driver = "app-server"

# Listen address. Only 127.0.0.1 is accepted (FR-010.1, FR-010.3).
listen = "127.0.0.1:8723"

# Data folder: SQLite file, run folders, process logs.
data_dir = "~/.local/share/modeltap"

# System prompt for a request that has no "system" field (FR-004.6).
default_system_prompt = "You are a helpful assistant."

# Extra Host header names, for example ["host.docker.internal"] for Docker Desktop (FR-010.6).
allowed_hosts = []

# Origin header values that may call modeltap. Empty: a request with an Origin header gets HTTP 403 (FR-010.4).
allowed_origins = []

# Parent environment variables that a run may get (FR-003.3).
env_allowlist = ["HOME", "USER", "LOGNAME", "PATH", "SHELL", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ"]

[limits]
max_parallel = 3            # parallel runs
max_queue = 20              # queued requests
queue_timeout = "30s"       # longest queue wait
run_timeout = "5m0s"        # pure-mode run time
agent_run_timeout = "15m0s" # agent-mode run time
idle_timeout = "3m0s"       # time with no output line
shutdown_grace = "15s"      # time for active runs at shutdown
cancel_grace = "3s"         # wait after SIGINT, and again after SIGTERM (FR-013.1)
commit_delay = "2s"         # stream: send HTTP 200 after this time at the latest
ping_interval = "10s"       # stream: ping while no output is sent (FR-002.3)
max_body_bytes = 33554432   # request body (FR-008.6)
max_stdin_bytes = 9500000   # encoded stream-json message (FR-008.11)
max_line_bytes = 33554432   # one stream-json output line (FR-012.8)

[media]
max_image_bytes = 5242880       # one image
max_images = 10                 # images per request
max_redirects = 3               # URL image redirects
download_timeout = "10s"        # URL image download time
allow_local_image_urls = false  # loopback, private, and link-local image URLs (FR-008.10)

[log]
log_content = false        # store request and reply bodies for all keys (FR-015.2, FR-015.3)
retention_days = 90        # request log rows
process_log_bytes = 10485760
process_log_files = 5
process_log_level = "info" # debug, info, warn, error

# Model list of GET /v1/models, with short names. A request can also name a model that is not listed,
# as "<provider>/<model>" or "<provider>/<model>:<effort>" (FR-036).
# backend is claude, codex, agy, or opencode, and defaults to claude (FR-025.1).
# claude_model is the --model value of the CLI and defaults to id without "<backend>/".
# thinking_off = true lets thinking {type: "disabled"} set CLAUDE_CODE_DISABLE_THINKING=1 (FR-006.11).
[[models]]
id = "claude-opus-5-5"
backend = "claude"
aliases = ["opus"]
display_name = "Claude Opus 5.5"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "claude-sonnet-5-5"
backend = "claude"
aliases = ["sonnet"]
display_name = "Claude Sonnet 5.5"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "claude-haiku-5-5"
backend = "claude"
aliases = ["haiku"]
display_name = "Claude Haiku 5.5"
created_at = "2026-01-01T00:00:00Z"

# codex models: OpenAI models on the ChatGPT plan, listed only when codex_home is set (FR-025.6).
[[models]]
id = "gpt-6.2-sol"
backend = "codex"
display_name = "GPT-6.2 Sol"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "gpt-6.2-astra"
backend = "codex"
display_name = "GPT-6.2 Astra"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "gpt-6-luna"
backend = "codex"
display_name = "GPT-6 Luna"
created_at = "2026-01-01T00:00:00Z"

# agy models: Gemini models on the Google plan, listed only when agy_home is set (FR-025.6).
# The claude-* models of agy are not listed.
[[models]]
id = "gemini-4-neon-high"
backend = "agy"
display_name = "Gemini 4 Neon (High)"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "gemini-4-neon-medium"
backend = "agy"
display_name = "Gemini 4 Neon (Medium)"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "gemini-4-neon-low"
backend = "agy"
display_name = "Gemini 4 Neon (Low)"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "gemini-4-carbon-medium"
backend = "agy"
display_name = "Gemini 4 Carbon (Medium)"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "gemini-4-hydrogen-medium"
backend = "agy"
display_name = "Gemini 4 Hydrogen (Medium)"
created_at = "2026-01-01T00:00:00Z"

# opencode models: models of the OpenCode provider, listed only when opencode_home is set.
[[models]]
id = "opencode/deepseek-v4.1-flash"
backend = "opencode"
display_name = "DeepSeek V4.1 Flash"
created_at = "2026-01-01T00:00:00Z"

[[models]]
id = "opencode/deepseek-v4-pro"
backend = "opencode"
display_name = "DeepSeek V4 Pro"
created_at = "2026-01-01T00:00:00Z"

# Key settings, by the name given to "modeltap keys create <name>". All fields are optional.
# [keys.example]
# log_content = false         # store bodies for this key (FR-015.2)
# max_parallel = 1            # lower than the global limit applies (FR-014.2)
# requests_per_minute = 30    # FR-014.6
# agent = false               # allow agent mode (FR-011)
# agent_folders = ["~/dev/project"]
# agent_tools = ["Read", "Grep", "Glob"]
# permission_mode = "dontAsk" # dontAsk, manual, acceptEdits, or plan. bypassPermissions is refused (FR-011.13)
# max_budget_usd = 0.5
# codex_sandbox = "read-only" # codex agent mode: read-only or workspace-write (FR-033.2)
# agy_agent_tools = ["read_file", "view_file", "grep_search", "find_by_name", "list_dir"] # FR-033.3
`
