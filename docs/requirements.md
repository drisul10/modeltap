# modeltap requirements

Comments, messages, and test names in the code use the numbers below, for example `FR-002.7`. `FR` is a
functional requirement. `NFR` is a non-functional requirement, for example speed or isolation.

FR-001 to FR-024 and NFR-001 to NFR-008 were written for the Claude backend. Where they name Claude Code
events, flags, files, or processes, they apply to that backend only. FR-025.5 lists the rules that every backend
follows.

| Numbers | Subject |
| --- | --- |
| FR-026 to FR-035 | The codex and agy backends |
| FR-036 | Model names |
| FR-037 | The opencode backend |
| FR-038 | The images endpoint |
| FR-039 | Project keys |
| FR-040 | Accounts |
| FR-041 | Jev |
| FR-042 to FR-044 | First setup, plain text, and shared sign-ins |
| FR-045, FR-046 | Projects, and `modeltap` without a command |
| FR-047, FR-048 | Systems and installation |
| FR-049 | Hostile input |
| NFR-009 to NFR-011 | Isolation, cleanup, and speed of the codex, agy, and opencode backends |

## Terms

| Term | Meaning |
| --- | --- |
| Owner | The one person who installs and uses modeltap on their computer |
| Key | A secret that modeltap gives to one script or app. It is not a Claude, OpenAI, or Google credential |
| Profile | A Claude Code config folder that holds one login, for example `~/.claude` |
| Run | One CLI process that serves one request: `claude -p`, `codex app-server`, `agy -p`, or `opencode run` |
| Backend | The CLI that serves a model: `claude` (Claude Code), `codex` (Codex CLI), `agy` (Antigravity CLI), or `opencode` (OpenCode CLI) |
| Provider | The name before the `/` in a model name such as `agy/gemini-4-neon`: a backend or an account. An OpenCode provider is a different thing: the model service that OpenCode calls, such as `opencode-go` |
| Account | One more login of Claude Code, Codex, or agy next to the default one, for example `agy-work` |
| Jev | A model of TypeSafe that answers typed questions with probabilities and writes no text. modeltap calls it over HTTP, not through a CLI |
| Effort level | How much a model thinks: `low`, `medium`, `high`, `xhigh`, or `max` |
| Backend home | A folder that modeltap owns and gives a backend as its settings folder: `CODEX_HOME` for codex, `HOME` for agy and opencode |
| Pure mode | The default run type: no tools and no personal configuration |
| Agent mode | An opt-in run type: CLI tools in a folder that the key allows |
| Canary | A marker text in a file that a run must not see. A copy of it in a reply shows a leak |

## Functional requirements

### FR-001 Answer Anthropic Messages requests

- **FR-001.1**: WHEN a client sends `POST /v1/messages` with a valid key and with `stream` false or absent, THE system SHALL return HTTP 200 with a JSON body that has `id`, `type`, `role`, `model`, `content`, `stop_reason`, `stop_sequence`, and `usage`.
- **FR-001.2**: WHEN a run ends with a successful `result` event, THE system SHALL copy the input, output, cache creation, and cache read token counts of that event into `usage`.
- **FR-001.3**: WHEN the official Anthropic Python, TypeScript, PHP, Go, Java, Ruby, or C# SDK sends a request with its base URL set to modeltap, THE system SHALL return a response that the SDK parses without an error.
- **FR-001.4**: IF the body is not valid JSON or does not have `model`, `messages`, and `max_tokens`, THEN THE system SHALL return HTTP 400 with an error of type `invalid_request_error` and start no run.
- **FR-001.5**: WHEN a request has no `anthropic-version` header, THE system SHALL accept it and return the same response as for the same request with that header.
- **FR-001.6**: WHEN a message has `content` as a string, THE system SHALL render it as one text block.
- **FR-001.7**: WHEN a run ends, THE system SHALL take `stop_reason` and the token counts from the events of the run and SHALL NOT estimate them from the text.

### FR-002 Stream replies as Anthropic server-sent events

- **FR-002.1**: WHEN a request has `stream: true`, THE system SHALL send `text/event-stream` events in this order: `message_start`, the content block events, `message_delta`, `message_stop`.
- **FR-002.2**: WHEN a pure-mode run emits a `stream_event` line with a text delta, THE system SHALL send the matching `content_block_delta` event to the client before it reads the next line.
- **FR-002.3**: WHILE a streamed run sends no output, THE system SHALL send a `ping` event at the configured interval.
- **FR-002.4**: IF the run fails after the first event was sent, THEN THE system SHALL send an `error` event with an Anthropic error object and close the stream.
- **FR-002.5**: WHEN a streamed run emits its first stream event, or the configured commit delay passes, THE system SHALL send HTTP 200 and the `text/event-stream` headers.
- **FR-002.6**: IF a streamed run fails before it emits its first stream event and before the commit delay passes, THEN THE system SHALL return the HTTP error response of FR-012 instead of a stream.
- **FR-002.7**: WHEN a run emits `thinking` or `redacted_thinking` blocks, THE system SHALL leave them out of the reply and number the text blocks from 0 without gaps.
- **FR-002.8**: WHEN a run emits an `assistant` event after the system sent text deltas for the same text, THE system SHALL NOT send that text again.
- **FR-002.9**: IF a run emits no text delta, THEN THE system SHALL build the text blocks from the `assistant` or `result` event.
- **FR-002.10**: WHEN a streamed run ends, THE system SHALL send `stop_reason` and the output token count of the `result` event in the `message_delta` event.

### FR-003 Run each request through the unmodified binary with the login of the owner

- **FR-003.1**: WHEN a run starts, THE system SHALL start the executable at the configured absolute path, not a shell function or alias.
- **FR-003.2**: WHEN a run starts, THE system SHALL set `CLAUDE_CONFIG_DIR` to the profile folder from the config, or leave it unset when the config value is `default`.
- **FR-003.3**: WHEN a run starts, THE system SHALL give the child process only the environment variables on the modeltap allowlist.
- **FR-003.4**: WHEN a run starts, THE system SHALL remove `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_BASE_URL`, `CLAUDE_CODE_OAUTH_TOKEN`, `CLAUDECODE`, and `CLAUDE_CODE_ENTRYPOINT` from the child environment.
- **FR-003.5**: THE system SHALL NOT read, copy, store, or send the Keychain item or any credential file of Claude Code.
- **FR-003.6**: IF the config has no profile value or names a folder that does not exist, THEN THE system SHALL refuse to start and print the problem. The value `off` leaves Claude Code out (FR-042.3).
- **FR-003.7**: IF the `apiKeySource` value in the `system/init` event of a run is not `none`, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and that value. This check finds an API key or token login only. It cannot tell one subscription account from another.
- **FR-003.8**: WHEN a run starts, THE system SHALL set only the extra environment variables whose effect a test confirmed. The candidates are `NO_COLOR=1`, `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`, `CLAUDE_CODE_SKIP_PROMPT_HISTORY=1`, and `CLAUDE_AGENT_SDK_DISABLE_BUILTIN_AGENTS=1`. None is confirmed yet, so modeltap sets none of them.
- **FR-003.9**: THE system SHALL NOT start a Claude Code login flow for a request. Only the setup starts one, after a yes of the owner (FR-042.4).
- **FR-003.10**: THE system SHALL NOT put a modeltap key in the environment or the arguments of a run.

### FR-004 Run in pure mode by default

- **FR-004.1**: WHEN a request has no agent-mode header, THE system SHALL run with `--tools ""`, `--strict-mcp-config`, `--disable-slash-commands`, and `--no-session-persistence`.
- **FR-004.2**: WHEN a request runs in pure mode, THE system SHALL turn off CLAUDE.md, memory, hooks, and plugins with `--safe-mode` and `--setting-sources ""`.
- **FR-004.3**: WHEN a request runs in pure mode, THE system SHALL use a new empty run folder under the modeltap data folder as the working folder, with mode 0700 for the folder and 0600 for its files. IF the parent of the run folders is a link or belongs to another user, THEN THE system SHALL start no run.
- **FR-004.4**: WHEN a pure-mode run ends, THE system SHALL delete its run folder.
- **FR-004.5**: WHEN a request has a `system` field as a string or as an array of text blocks, THE system SHALL join the texts with a blank line and pass the result as the full system prompt with `--system-prompt-file`.
- **FR-004.6**: WHEN a request has no `system` field, THE system SHALL pass the default system prompt from the config.
- **FR-004.7**: IF the `system/init` event of a pure-mode run lists a tool, MCP server, plugin, or skill, or a run sends output before this event, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and the name of the item. The only exceptions are the `StructuredOutput` tool, which `--json-schema` adds, and the plugins with the path `builtin`, which every run lists.
- **FR-004.8**: IF the `system` array has a block that is not a text block, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and the block type.

### FR-005 Flatten the conversation history

- **FR-005.1**: WHEN a request has more than one message, THE system SHALL render all turns in order, with their roles, into one user message for one run.
- **FR-005.2**: WHEN the history has `tool_use` or `tool_result` blocks, THE system SHALL render each block with its tool name, input or result, tool use ID, and error flag.
- **FR-005.3**: WHEN the history has `thinking` or `redacted_thinking` blocks, THE system SHALL leave them out of the rendered prompt.
- **FR-005.4**: THE system SHALL send the rendered prompt through standard input as one stream-json user message, not as a command-line argument.
- **FR-005.5**: IF the last message has the role `assistant`, THEN THE system SHALL return HTTP 400 with type `invalid_request_error`, because current models do not accept a prefilled assistant turn.
- **FR-005.6**: WHEN a request has one message with the role `user`, THE system SHALL send its blocks as they are, without turn markers.
- **FR-005.7**: WHEN any turn has `image` or `document` blocks, THE system SHALL keep each block in its place among the rendered turns.

### FR-006 Map request parameters to Claude Code options

- **FR-006.1**: WHEN a request names a model from the config model list, THE system SHALL pass the mapped model name with `--model`.
- **FR-006.2**: WHEN a request has `output_config.effort`, THE system SHALL pass the value with `--effort`.
- **FR-006.3**: WHEN a request has `output_config.format` with a JSON schema, THE system SHALL pass the schema with `--json-schema`.
- **FR-006.4**: WHEN a structured-output run ends, THE system SHALL return the `structured_output` value as the JSON text of one text block.
- **FR-006.5**: WHEN a request has `max_tokens`, THE system SHALL name `max_tokens` in `x-modeltap-ignored` and apply no token limit of its own.
- **FR-006.6**: WHEN the reply contains one of the request's `stop_sequences`, THE system SHALL cut the reply before the first match and set `stop_reason` to `stop_sequence`.
- **FR-006.7**: WHEN a request has fields that modeltap does not apply, THE system SHALL accept the request and name those fields in the response header `x-modeltap-ignored`.
- **FR-006.8**: IF the model is not in the config model list and has no provider name in front (FR-036.1), THEN THE system SHALL return HTTP 404 with type `not_found_error` and the model name.
- **FR-006.9**: IF a structured-output run ends without a `structured_output` field, THEN THE system SHALL return HTTP 500 with type `api_error` and the result text of the run.
- **FR-006.10**: THE system SHALL NOT pass `--fallback-model`.
- **FR-006.11**: WHEN a request has `thinking` with type `disabled` and the config marks its model as able to turn thinking off, THE system SHALL set `CLAUDE_CODE_DISABLE_THINKING=1` for the run.
- **FR-006.12**: WHEN a request has `thinking` and FR-006.11 does not apply, THE system SHALL name `thinking` in `x-modeltap-ignored`.
- **FR-006.13**: THE system SHALL NOT set `CLAUDE_CODE_MAX_OUTPUT_TOKENS` for a run.

### FR-007 Emulate client tools without server state

- **FR-007.1**: WHEN a request has `tools` and `tool_choice` is not `none`, THE system SHALL describe the tools in the system prompt as functions that the client runs, and pass a reply schema that allows text or tool calls with `--json-schema`.
- **FR-007.2**: WHEN the run returns tool calls, THE system SHALL return one `tool_use` block per call with a new ID, the tool name, and the input, and set `stop_reason` to `tool_use`.
- **FR-007.3**: WHEN `tool_choice` is `any` or names one tool, THE system SHALL use a reply schema that requires a tool call, or a call to the named tool.
- **FR-007.4**: WHEN `disable_parallel_tool_use` is true, THE system SHALL use a reply schema that allows one tool call at most.
- **FR-007.5**: WHEN a streamed request has tools, THE system SHALL send the server-sent events after the run ends, built from the final reply.
- **FR-007.6**: IF a tool call names an unknown tool or has input that fails the tool's `input_schema`, THEN THE system SHALL run the request one more time with the validation error added to the prompt.
- **FR-007.7**: IF the second run also fails the validation, THEN THE system SHALL return HTTP 500 with type `api_error` and the validation error.
- **FR-007.8**: IF a request has a server tool, for example `web_search_20260209`, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and the tool type.
- **FR-007.9**: WHEN a run calls a client tool directly and Claude Code returns an error for that call, THE system SHALL ignore the call and build the reply only from the `structured_output` value of the run.

### FR-008 Accept image and document blocks

- **FR-008.1**: WHEN a user message has an `image` block with a base64 source, THE system SHALL pass the image to the run.
- **FR-008.2**: WHEN a user message has an `image` block with a URL source, THE system SHALL download the image over `http` or `https` within the configured size, time, and redirect limits and pass it as base64.
- **FR-008.3**: WHEN a user message has a `document` block with a base64 PDF or plain-text source, THE system SHALL pass the document to the run. IF the source has another type, for example `url` or `content`, THEN THE system SHALL return HTTP 400 with type `invalid_request_error`.
- **FR-008.4**: IF a request has a content block type other than `text`, `image`, `document`, `tool_use`, `tool_result`, `thinking`, or `redacted_thinking`, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and the block type.
- **FR-008.5**: IF an image download fails, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and the URL.
- **FR-008.6**: IF the request body is larger than the configured limit, THEN THE system SHALL return HTTP 413 with type `request_too_large`.
- **FR-008.7**: IF an image has a media type other than `image/jpeg`, `image/png`, `image/gif`, or `image/webp`, or its bytes do not match the declared type, THEN THE system SHALL return HTTP 400 with type `invalid_request_error`.
- **FR-008.8**: IF one image is larger than the configured image size limit, THEN THE system SHALL return HTTP 413 with type `request_too_large`.
- **FR-008.9**: IF a request has more images than the configured image count limit, THEN THE system SHALL return HTTP 400 with type `invalid_request_error`.
- **FR-008.10**: IF an image URL or a redirect target resolves to a loopback, private, link-local, or other special address, or to an address of this computer, and the config does not allow local URLs, THEN THE system SHALL download nothing and return HTTP 400 with type `invalid_request_error`.
- **FR-008.11**: IF the encoded stream-json user message is larger than the configured standard input limit, THEN THE system SHALL return HTTP 413 with type `request_too_large` and start no run. The default limit is 9.5 MB, below the 10 MB pipe limit.

### FR-009 Check a modeltap key on each request

- **FR-009.1**: WHEN a request has a key in the `x-api-key` header or in an `Authorization: Bearer` header, THE system SHALL accept the request only if the key matches an active key.
- **FR-009.2**: WHEN the owner runs `modeltap keys create <name>`, THE system SHALL print the new key one time and store only its hash.
- **FR-009.3**: WHEN the owner runs `modeltap keys list`, THE system SHALL show the name, the date of creation, the date of last use, and the key settings, without the key.
- **FR-009.4**: WHEN the owner runs `modeltap keys revoke <name>`, THE system SHALL reject that key from the next request.
- **FR-009.5**: IF a request has no key, an unknown key, or a revoked key, THEN THE system SHALL return HTTP 401 with type `authentication_error` and start no run.
- **FR-009.6**: WHEN the owner creates a key, THE system SHALL make it from at least 32 bytes of the operating system's secure random source.
- **FR-009.7**: WHEN the system checks a key, THE system SHALL compare the hashes in constant time.
- **FR-009.8**: WHEN the owner revokes a key, THE system SHALL end the active runs and remove the queued requests of that key.

### FR-010 Accept connections from this computer only

- **FR-010.1**: THE system SHALL listen only on `127.0.0.1` at the configured port. The default port is 8723.
- **FR-010.2**: THE system SHALL send no CORS headers.
- **FR-010.3**: IF the config sets a listen address that is not a loopback address, THEN THE system SHALL refuse to start and print the reason.
- **FR-010.4**: IF a request has an `Origin` header that is not on the config allowlist, THEN THE system SHALL return HTTP 403 with type `permission_error`. The allowlist is empty by default.
- **FR-010.5**: IF a request has a `Host` header other than `127.0.0.1:<port>`, `localhost:<port>`, or a host on the config Host allowlist, THEN THE system SHALL return HTTP 403 with type `permission_error`.
- **FR-010.6**: WHERE the config Host allowlist names `host.docker.internal`, THE system SHALL accept requests with the `Host` header `host.docker.internal:<port>`. The allowlist is empty by default.

### FR-011 Run agent mode only where a key allows it

- **FR-011.1**: WHEN a request has `x-modeltap-mode: agent` and `x-modeltap-workdir: <path>`, and the key allows agent mode in that folder, THE system SHALL run with that folder as the working folder.
- **FR-011.2**: WHEN agent mode runs, THE system SHALL pass only the tool list of the key with `--tools`. The default list is `Read`, `Grep`, and `Glob`.
- **FR-011.3**: WHEN agent mode runs, THE system SHALL pass `--permission-prompts none` and the permission mode of the key. The default mode is `dontAsk`.
- **FR-011.4**: WHEN the key sets a budget, THE system SHALL pass it with `--max-budget-usd`.
- **FR-011.5**: WHEN agent mode runs, THE system SHALL keep the owner's CLAUDE.md, skills, hooks, plugins, and MCP servers off.
- **FR-011.6**: WHEN agent mode runs, THE system SHALL keep the CLAUDE.md files, hooks, and MCP servers of the working folder off.
- **FR-011.7**: WHEN agent mode runs, THE system SHALL keep the Claude Code default system prompt and append the request's `system` text with `--append-system-prompt-file`.
- **FR-011.8**: WHEN an agent run ends, THE system SHALL return the final `result` text of the run as one text block.
- **FR-011.9**: WHEN an agent-mode request has `stream: true`, THE system SHALL send `ping` events while the run works and send the final `result` text as one text block after the run ends.
- **FR-011.10**: IF the key does not allow agent mode, THEN THE system SHALL return HTTP 403 with type `permission_error` and start no run.
- **FR-011.11**: IF the real path of the folder, after symbolic links are resolved, is not inside an allowed folder of the key, THEN THE system SHALL return HTTP 403 with type `permission_error` and start no run. THE system SHALL check this when the request arrives and again when the run starts.
- **FR-011.12**: IF an agent-mode request has `tools`, THEN THE system SHALL return HTTP 400 with type `invalid_request_error`.
- **FR-011.13**: IF a key config sets the permission mode `bypassPermissions` or a flag that skips permission checks, THEN THE system SHALL refuse to start and print the key name.
- **FR-011.14**: WHEN agent mode runs, THE system SHALL pass `--restricted` with the permission mode `dontAsk`, which keep `Read`, `Grep`, and `Glob` inside the working folder.
- **FR-011.15**: IF the `system/init` event of an agent run lists a tool that is not on the key's tool list, or an MCP server, plugin, or skill that the key does not allow, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and the name of the item. The plugins with the path `builtin` are an exception.

### FR-012 Map run failures to Anthropic error responses

- **FR-012.1**: WHEN a run emits `system/api_retry` events, THE system SHALL keep the request open and start no second run.
- **FR-012.2**: WHEN modeltap returns HTTP 400, 401, 403, 404, or 413, or an error of FR-003.7, FR-004.7, FR-011.15, FR-012.5, FR-013.3, or FR-013.6, THE system SHALL add the header `x-should-retry: false`, because the SDKs retry 5xx errors.
- **FR-012.3**: IF a run ends without a successful `result` event, and the run reported the error `rate_limit` or its last `rate_limit_event` has a `status` other than `allowed` and `allowed_warning`, THEN THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header from the `resetsAt` value.
- **FR-012.4**: IF a run ends with the error `overloaded`, THEN THE system SHALL return HTTP 529 with type `overloaded_error`.
- **FR-012.5**: IF a run ends with the error `authentication_failed`, THEN THE system SHALL return HTTP 500 with type `api_error` and a message that tells the owner to log in again with the configured profile.
- **FR-012.6**: IF the `claude` process exits without a `result` event, THEN THE system SHALL return HTTP 500 with type `api_error` and write the end of the process error output to the process log.
- **FR-012.7**: WHEN a run emits a stream-json event of an unknown type, THE system SHALL skip the event and write its type to the process log at debug level.
- **FR-012.8**: WHEN a run emits a stream-json line that is not larger than the configured line limit, THE system SHALL parse it. The default limit is 32 MiB.
- **FR-012.9**: IF a stream-json line is larger than the line limit, THEN THE system SHALL end the run and return HTTP 500 with type `api_error`.
- **FR-012.10**: THE system SHALL NOT put process error output, the command line, or environment values in an error message to a client.
- **FR-012.11**: IF the `result` event has `is_error` true, THEN THE system SHALL return the error of FR-012.3 to FR-012.5 that applies, or HTTP 500 with type `api_error` and the result text, also when `subtype` is `success`.

### FR-013 End runs that no client waits for

- **FR-013.1**: WHEN the client closes the connection before the run ends, THE system SHALL send SIGINT to the run, send SIGTERM to its process group after the configured grace time, and send SIGKILL to the process group after a second grace time.
- **FR-013.2**: WHEN modeltap receives SIGTERM, THE system SHALL answer new requests with HTTP 529, type `overloaded_error`, and a `retry-after` header, let active runs finish within the configured shutdown grace time, and then end the remaining runs as in FR-013.1.
- **FR-013.3**: IF a run passes the configured maximum run time, THEN THE system SHALL end the run and return HTTP 504 with type `timeout_error` and the time limit.
- **FR-013.4**: IF modeltap starts and finds a run process from an earlier modeltap process, THEN THE system SHALL end that run process.
- **FR-013.5**: IF the client closes the connection while the request waits in the queue, THEN THE system SHALL remove the request from the queue, start no run, and log status 499.
- **FR-013.6**: IF a run emits no line on standard output for the configured idle time, THEN THE system SHALL end the run and return HTTP 504 with type `timeout_error`, or an `error` event when the stream has started.

### FR-014 Limit parallel runs

- **FR-014.1**: WHILE the number of active runs equals the configured limit, THE system SHALL hold new requests in a first-in, first-out queue.
- **FR-014.2**: WHERE a key has its own limit, THE system SHALL apply the lower value of the key limit and the global limit.
- **FR-014.3**: IF a request waits in the queue longer than the configured queue time, THEN THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header.
- **FR-014.4**: WHEN a request arrives, THE system SHALL check it, download its URL images, and build its stream-json message before the request takes a run slot.
- **FR-014.5**: IF the queue already holds the configured maximum number of requests, THEN THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header at once.
- **FR-014.6**: WHERE a key has a limit of requests per minute, THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header to each request over that limit.

### FR-015 Log requests

- **FR-015.1**: WHEN a request ends, THE system SHALL write one row to a local SQLite file with time, key name, mode, model, stream flag, status, error type, stop reason, message count, image count, token counts, cost estimate, queue wait, duration, time to first byte, process exit code, and Claude Code version.
- **FR-015.2**: WHERE content logging is on for the key or for all keys, THE system SHALL also store the request body and the reply.
- **FR-015.3**: WHEN modeltap writes a new config file, THE system SHALL set content logging to off.
- **FR-015.4**: WHEN a log row is older than the configured retention time, THE system SHALL delete it.
- **FR-015.5**: THE system SHALL NOT write keys, prompt text, or reply text to the process log.
- **FR-015.6**: IF the SQLite file cannot be written, THEN THE system SHALL serve the request and write the failure to the process log.
- **FR-015.7**: WHEN a process log file passes the configured size, THE system SHALL rotate it and keep the configured number of old files.

### FR-016 List models

- **FR-016.1**: WHEN a client sends `GET /v1/models`, THE system SHALL return the config model list in the Anthropic list format with `data`, `has_more`, `first_id`, and `last_id`.
- **FR-016.2**: WHEN a client sends `GET /v1/models/<id>` for a listed model, THE system SHALL return that model object.
- **FR-016.3**: IF the model ID is not on the list, THEN THE system SHALL return HTTP 404 with type `not_found_error`.

### FR-017 Run as a service with a CLI

- **FR-017.1**: WHEN the owner runs `modeltap install`, THE system SHALL install the service of the system and start it: a LaunchAgent in `~/Library/LaunchAgents/` on macOS, a user service of systemd on Linux (FR-047.2), or a background process (FR-047.3).
- **FR-017.2**: WHEN the owner runs `modeltap install`, THE system SHALL set `KeepAlive` in the LaunchAgent file and `Restart=on-failure` in the systemd file, so that the system starts modeltap again after a crash.
- **FR-017.3**: WHEN the owner runs `modeltap uninstall`, THE system SHALL stop and delete the service and keep the config and the logs.
- **FR-017.4**: WHEN the owner runs `modeltap status`, THE system SHALL show the state, port, active runs, queue length, Claude Code version, and profile folder.
- **FR-017.5**: THE system SHALL have the commands `setup`, `connect`, `projects`, `serve`, `install`, `uninstall`, `start`, `stop`, `restart`, `status`, `logs`, `keys`, `stats`, `doctor`, `config`, `ps`, and `kill`, and a function without a command (FR-046).
- **FR-017.6**: IF `modeltap install` finds that the configured `claude` path is not an executable file, THEN THE system SHALL stop and print the path.
- **FR-017.7**: WHEN the owner runs `modeltap install`, THE system SHALL set the service to write standard output and error output to log files in the modeltap data folder.
- **FR-017.8**: WHEN the owner runs `modeltap config init`, THE system SHALL write a default config file with comments, and SHALL NOT replace an existing file unless the owner adds `--force`.
- **FR-017.9**: WHEN the owner runs `modeltap config show`, THE system SHALL print the effective config.
- **FR-017.10**: IF the config file has an unknown key or a value of the wrong type, THEN THE system SHALL refuse to start and print the key.
- **FR-017.11**: IF the port is in use or another modeltap process runs, THEN THE system SHALL refuse to start and print the reason.

### FR-018 Check health and the Claude Code contract

- **FR-018.1**: WHEN a client sends `GET /healthz`, THE system SHALL return HTTP 200 with the state and the modeltap version only.
- **FR-018.2**: WHEN the owner runs `modeltap doctor`, THE system SHALL check the binary path, the Claude Code version, the profile folder, the port, and the config, without a model request. The port is right when it is free, or when the control socket (FR-023.3) shows that modeltap uses it.
- **FR-018.3**: WHEN the owner runs `modeltap doctor --live`, THE system SHALL run the pure-mode reference request of NFR-003 and print its result and token counts.
- **FR-018.4**: IF the Claude Code version is different from the last version that passed `doctor --live`, THEN THE system SHALL write a warning to the process log at start.
- **FR-018.5**: WHEN `modeltap doctor` ends, THE system SHALL exit with code 0 if all checks pass and with code 1 if a check fails.
- **FR-018.6**: WHEN the owner runs `modeltap doctor --live`, THE system SHALL compare the tool names in the key configs with the tools that the installed Claude Code lists, and print each unknown name.

### FR-019 Show usage stats

- **FR-019.1**: WHEN the owner runs `modeltap stats`, THE system SHALL show requests, success rate, errors, token counts, cost estimates, and the p50 and p95 values of time to first byte and duration per key, model, and day for the last 7 days.
- **FR-019.2**: WHEN the owner runs `modeltap stats --since <date>`, THE system SHALL show the same values from that date.

### FR-020 Report run data in response headers

- **FR-020.1**: WHEN a non-streamed run ends, THE system SHALL add the headers `request-id`, `x-modeltap-cost-usd`, `x-modeltap-duration-ms`, `x-modeltap-queue-ms`, and `x-modeltap-claude-version`.
- **FR-020.2**: WHEN modeltap sends `x-modeltap-cost-usd`, THE system SHALL use the `total_cost_usd` value of the result event, which is a client-side estimate.

### FR-021 Answer unsupported endpoints with a clear error

- **FR-021.1**: IF a client calls an endpoint that modeltap does not serve, for example `/v1/messages/count_tokens` or `/v1/chat/completions`, THEN THE system SHALL return HTTP 404 with type `not_found_error` and the list of supported endpoints.

### FR-022 Pause new runs after a plan limit

- **FR-022.1**: WHEN a run ends with a plan-limit stop, THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header to new requests until the `resetsAt` time of the last `rate_limit_event`, or for 1 minute when the event has no later time, and start no run. A pause ends after 31 days at the latest, because a wrong time from a CLI must not stop a backend for years.
- **FR-022.2**: WHEN the owner runs `modeltap status` during a pause, THE system SHALL show the reset time.

### FR-023 List and end active requests

- **FR-023.1**: WHEN the owner runs `modeltap ps`, THE system SHALL list each running and queued request with its ID, key name, mode, model, state, and elapsed time.
- **FR-023.2**: WHEN the owner runs `modeltap kill <id>` or `modeltap kill --all`, THE system SHALL end the named runs as in FR-013.1 and remove the named queued requests.
- **FR-023.3**: THE system SHALL serve the CLI commands that read or change live server state (`status`, `ps`, and `kill`) only through a Unix socket in the modeltap data folder with mode 0600, not through the HTTP port.

### FR-024 Refuse runs during paid overage

- **FR-024.1**: IF the last `rate_limit_event` has `isUsingOverage` true, THEN THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header to new requests until the `resetsAt` time of that event, or for 15 minutes when the event has no such time, and start no run. On an account, this applies to that account only.
- **FR-024.2**: WHEN the owner runs `modeltap status` while runs are refused for overage, THE system SHALL show the reason and the reset time.

### FR-025 Route each model to its backend

- **FR-025.1**: WHEN a request names a model whose config entry has a `backend` value, THE system SHALL run the request on that backend: `claude`, `codex`, `agy`, or `opencode`. An entry without `backend` uses `claude`.
- **FR-025.2**: WHILE a backend has no home folder in the config (FR-026.2, FR-028.2, FR-037.2), or `profile` is `off`, THE system SHALL leave the models of that backend out of the model list, so that a request for one of them gets the error of FR-006.8.
- **FR-025.3**: IF a model entry names an unknown backend, THEN THE system SHALL refuse to start and print the entry.
- **FR-025.4**: WHEN a request ends, THE system SHALL write the backend name in the request log row and show it in `modeltap ps`, `modeltap logs`, and `modeltap stats`.
- **FR-025.5**: THE system SHALL apply FR-001, FR-002.1, FR-002.3 to FR-002.6, FR-005.1 to FR-005.3, FR-005.5, FR-006.5 to FR-006.8, FR-009, FR-010, FR-012.2, FR-012.7 to FR-012.10, FR-013, FR-014, FR-015, FR-016, FR-021, FR-022, and FR-023 to the requests of every backend. For codex, agy, and opencode, the Claude Code version of FR-015.1 is the version of the backend CLI.
- **FR-025.6**: WHEN modeltap writes a new config file, THE system SHALL list the codex models `gpt-6.2-sol`, `gpt-6.2-astra`, and `gpt-6-luna`, and the agy models `gemini-4-neon-high`, `gemini-4-neon-medium`, `gemini-4-neon-low`, `gemini-4-carbon-medium`, and `gemini-4-hydrogen-medium`, the opencode models `opencode/deepseek-v4.1-flash` and `opencode/deepseek-v4-pro`, and SHALL NOT list the `claude-*` models of agy.

### FR-026 Run codex requests through the unmodified Codex CLI with the ChatGPT login of the owner

- **FR-026.1**: WHEN a codex run starts, THE system SHALL start the executable at the configured absolute codex path, one process per request.
- **FR-026.2**: WHEN a codex run starts, THE system SHALL set `CODEX_HOME` to the codex home folder from the config, a folder that modeltap owns. The sign-in in it is a link to the one of the owner (FR-044), or a separate one. The config has no default for this folder.
- **FR-026.3**: WHEN a codex run starts, THE system SHALL remove `OPENAI_API_KEY`, `OPENAI_BASE_URL`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN`, and an inherited `CODEX_HOME` from the child environment.
- **FR-026.4**: THE system SHALL NOT read, copy, store, or send `auth.json` or any other credential file or Keychain item of the Codex CLI. A link to the file is allowed (FR-044.1).
- **FR-026.5**: IF a codex run reports an authentication mode other than `chatgpt`, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and the mode.
- **FR-026.6**: WHEN a codex run starts, THE system SHALL make the conversation ephemeral, so that the run writes no session file.
- **FR-026.7**: THE system SHALL NOT start a Codex login flow.
- **FR-026.8**: WHEN a codex run starts, THE system SHALL turn off the shell snapshot and the login shell, because the shell snapshot runs the owner's shell start-up files in its own process group.
- **FR-026.9**: WHEN a codex run emits an `error` item or a `warning` notification, THE system SHALL write it to the process log and go on. Only a failed turn or a protocol error ends the run as a failure. codex reports ignored settings and a disabled code-mode host as `error` items.
- **FR-026.10**: WHEN a codex run starts, THE system SHALL put the run folder path in the command-line arguments, so that FR-013.4 finds a codex run of an earlier modeltap process.

### FR-027 Run codex requests in pure mode by default

- **FR-027.1**: WHEN a codex request runs in pure mode, THE system SHALL turn off project and global instruction files, skills, cloud skills, sub-agents, memories, apps, plugins, hooks, goals, the shell tool, code mode, image generation, web search, and the environment, permission, collaboration, and apps instructions with command-line overrides, and use the read-only sandbox with no approvals.
- **FR-027.2**: WHEN a codex request runs in pure mode, THE system SHALL pass the system text of FR-004.5 or FR-004.6 as the base instructions, which replace the Codex default prompt.
- **FR-027.3**: WHEN a codex request runs in pure mode, THE system SHALL use a new empty run folder as the working folder and delete it after the run, as FR-004.3 and FR-004.4 say.
- **FR-027.4**: IF a pure-mode codex run emits an item for a command, a file change, an MCP tool call, a web search, a sub-agent, or another tool call, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and the item type. codex lists no tools at start, and the model still saw tools after every tested override, so this check replaces FR-004.7.
- **FR-027.5**: IF a pure-mode codex run starts an MCP server, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and the server name.
- **FR-027.6**: WHEN a codex request runs, THE system SHALL send the rendered prompt through standard input, not as a command-line argument.

### FR-028 Run agy requests through the unmodified agy CLI with the Google login of the owner

- **FR-028.1**: WHEN an agy run starts, THE system SHALL start the executable at the configured absolute agy path in print mode with stream-json input and output, one process per request.
- **FR-028.2**: WHEN an agy run starts, THE system SHALL set `HOME` to the agy home folder from the config, a folder that modeltap owns. The sign-in in it is a link to the one of the owner (FR-044), or a separate one. The config has no default for this folder. WHERE `agy_sign_in` is `shared`, THE system SHALL leave `HOME` as it is and name the folder with `--gemini_dir` (FR-044.3).
- **FR-028.3**: WHEN an agy run starts, THE system SHALL remove `GEMINI_API_KEY`, `GOOGLE_API_KEY`, `GOOGLE_GEMINI_BASE_URL`, `GOOGLE_GENAI_USE_ENTERPRISE`, `GOOGLE_APPLICATION_CREDENTIALS`, `AGY_ADC_AUTH`, and `AGY_ACCOUNT` from the child environment.
- **FR-028.4**: THE system SHALL NOT read, copy, store, or send any credential file or Keychain item of agy. A link to its folder is allowed (FR-044.3).
- **FR-028.5**: WHEN an agy run starts, THE system SHALL pass the session settings `allowNonWorkspaceAccess` false and `useG1Credits` false, and `agentMode` `plan` in pure mode.
- **FR-028.6**: WHEN an agy run ends, THE system SHALL delete the conversation of the run with `agy conversations clean`, also when the run failed, because every run saves a conversation, including a run that fails before a model call.
- **FR-028.7**: IF agy asks for a sign-in, THEN THE system SHALL end the run without a sign-in flow and return HTTP 500 with type `api_error` and a message that tells the owner to sign in with the configured agy home.
- **FR-028.8**: WHEN an agy run starts, THE system SHALL pass `--log-file` with a file in the run folder, so that FR-013.4 finds an agy run of an earlier modeltap process.

### FR-029 Run agy requests in pure mode by default

- **FR-029.1**: WHEN an agy request runs in pure mode, THE system SHALL write the system text of FR-004.5 or FR-004.6 to `GEMINI.md` in a new empty run folder, use that folder as the working folder, and delete it after the run. The run folder SHALL NOT be below a folder that every user can write to.
- **FR-029.2**: WHEN an agy request runs in pure mode, THE system SHALL write a `PreToolUse` hook to `.agents/hooks.json` in the run folder that denies every tool, except `finish` when the request has a reply schema and `read_file` or `view_file` of the attachment files of FR-032.4.
- **FR-029.3**: IF a pure-mode agy run, or a sub-agent of it, reports a tool step that ran and that FR-029.2 does not allow, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and the tool name, because agy runs a tool when its hook fails.
- **FR-029.4**: WHEN an agy request runs, THE system SHALL send the rendered prompt as stream-json text messages, because agy stream input takes text blocks only.
- **FR-029.5**: IF a pure-mode agy run starts an MCP server, THEN THE system SHALL stop the run and return HTTP 500 with type `api_error` and the server name.

### FR-030 Map codex and agy events to Messages responses

- **FR-030.1**: WHEN a codex run emits an agent message delta, or an agy run emits a step update with a text delta, THE system SHALL send the matching `content_block_delta` event to a streaming client before it reads the next event.
- **FR-030.2**: WHEN a codex turn completes, THE system SHALL report its input tokens minus its cached input tokens as `input_tokens`, its cached input tokens as `cache_read_input_tokens`, and its output tokens as `output_tokens`, and SHALL NOT add its reasoning output tokens. The input count of codex includes the cached tokens.
- **FR-030.3**: WHEN an agy run ends, THE system SHALL report its input tokens as `input_tokens`, its cache read tokens as `cache_read_input_tokens`, and its output tokens, which include the thinking tokens, as `output_tokens`.
- **FR-030.4**: WHEN a codex or agy run ends, THE system SHALL NOT send `x-modeltap-cost-usd` and SHALL log no cost, because these backends report no cost.
- **FR-030.5**: WHEN a codex, agy, or opencode request has `output_config.effort` or a level in the model name (FR-036.3), THE system SHALL pass the value as the reasoning effort of the run.
- **FR-030.6**: IF a codex turn fails or an agy result has the status `ERROR`, THEN THE system SHALL return the error of FR-012.3 to FR-012.5 that applies, or HTTP 500 with type `api_error` and the error text. An unknown model gave "is not supported when using Codex with a ChatGPT account" on codex and "invalid model selection" on agy.
- **FR-030.7**: WHEN an agy run ends with denied actions, THE system SHALL return the reply as the run produced it, also when it is empty, and name the denied actions in the response header `x-modeltap-denied` and in the log row.
- **FR-030.8**: WHEN a codex, agy, or opencode request has `thinking`, THE system SHALL name `thinking` in `x-modeltap-ignored`, because none of these backends has a tested switch for it.
- **FR-030.9**: WHEN a non-streamed codex or agy run ends, THE system SHALL add the headers `request-id`, `x-modeltap-duration-ms`, `x-modeltap-queue-ms`, and `x-modeltap-backend-version` with the version of the backend CLI.

### FR-031 Give structured output and client tools on codex and agy

- **FR-031.1**: WHEN a codex request has a reply schema (FR-006.3, FR-007.1), THE system SHALL convert it to the strict form that codex requires: every property listed as required, optional properties made nullable, `additionalProperties` false on every object, and objects without listed properties passed as JSON text fields. codex refused the v1 tool schema and accepted the strict form.
- **FR-031.2**: WHEN a codex structured-output run ends, THE system SHALL convert the reply back, which drops the null values of optional properties and parses the JSON text fields, and SHALL then check it against the client schema as FR-007.6 says.
- **FR-031.3**: IF a client schema uses a keyword that the strict form cannot express, or its strict form has more than 10,000 parts or 1 MiB, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and the reason, and start no run.
- **FR-031.4**: WHEN an agy request has a reply schema, THE system SHALL pass it with `--json-schema`, allow the `finish` tool in the hook, and read the reply from the `structured_output` field of the result. With `finish` denied, the run took 4 turns and 33 seconds and ended without `structured_output`.
- **FR-031.5**: WHEN a codex or agy request has `tools`, THE system SHALL emulate them as FR-007.1 to FR-007.9 say, with the reply schema of FR-031.1 or FR-031.4.

### FR-032 Accept image and document blocks on codex and agy

- **FR-032.1**: WHEN a codex request has image blocks, THE system SHALL write each image to the run folder and pass it as a local image input in its place in the prompt.
- **FR-032.2**: WHEN a codex or agy request has a plain-text document, THE system SHALL pass its text in its place in the prompt.
- **FR-032.3**: WHEN a codex request has a PDF document, THE system SHALL extract the text layer of the PDF and pass it as text in its place in the prompt, because codex reads no PDF input. IF the PDF has no text layer, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and start no run.
- **FR-032.4**: WHEN an agy request has image or PDF blocks, THE system SHALL write each one as a file to the run folder, name the file in its place in the prompt, and allow reads of those files only (FR-029.2). agy read an image and a PDF this way and answered both correctly.
- **FR-032.5**: THE system SHALL apply FR-008.2, FR-008.4 to FR-008.10 to codex and agy requests.

### FR-033 Run agent mode on codex and agy only where a key allows it

- **FR-033.1**: WHEN an agent-mode request names a codex or agy model, THE system SHALL apply FR-011.1 and FR-011.8 to FR-011.13.
- **FR-033.2**: WHEN a codex agent run starts, THE system SHALL keep the Codex default prompt, add the request's system text as developer instructions, use the key's codex sandbox mode, `read-only` by default, and set a filesystem permission profile that lets the run read only the allowed folder, the Codex install folder, and the system paths of the codex token `:minimal`. WHERE other programs or files of the owner share the install folder, the run reads only the Codex program there. The image tool of codex stays off, because it reads a file outside the sandbox. With the default prompt replaced, the model used no tool, and the default read-only sandbox let the shell read a file outside the folder.
- **FR-033.3**: WHEN an agy agent run starts, THE system SHALL gate each tool call with a `PreToolUse` hook in the agy home that allows only the key's agy tools, `read_file`, `view_file`, `grep_search`, `find_by_name`, and `list_dir` by default, and only paths inside the allowed folder. The hook SHALL deny a search without a path, and a path that two programs can read in different ways, for example with `..`, `~`, or a link that leads nowhere.
- **FR-033.4**: IF the installed version of a backend CLI has not passed the agent canary of NFR-009.4, THEN THE system SHALL refuse agent mode on that backend with HTTP 403 and type `permission_error`.
- **FR-033.5**: IF the real path of the working folder, or a folder above it up to the repository root or the allowed folder of the key, whichever is higher, holds a configuration that the backend loads and modeltap cannot turn off, THEN THE system SHALL return HTTP 403 with type `permission_error` and the file name, and start no run. For agy these are `.agents/`, `.agent/`, `_agents/`, `_agent/`, `GEMINI.md`, and `AGENTS.md`. For codex this is `.codex/`. THE system SHALL check this when the request arrives and again when the run starts.
- **FR-033.6**: IF an agent-mode request on codex or agy comes from a key that sets a budget, THEN THE system SHALL return HTTP 403 with type `permission_error` and start no run, because neither CLI has a budget limit like `--max-budget-usd`.

### FR-034 Refuse codex and agy runs that would use paid credits

- **FR-034.1**: WHEN a codex run starts, THE system SHALL read the account rate limits, and IF ordinary usage is not allowed or a limit is reached, THEN THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header from the reset time of that limit window, and start no turn.
- **FR-034.2**: IF a codex or agy run ends with a usage-limit error, THEN THE system SHALL return HTTP 429 with type `rate_limit_error` and a `retry-after` header, and pause new runs of that backend until the reset time, as FR-022.1 says.
- **FR-034.3**: WHEN the owner runs `modeltap status`, THE system SHALL show each backend pause and its reason and reset time, as FR-022.2 and FR-024.2 say.

### FR-035 Check the codex, agy, and opencode backends

- **FR-035.1**: WHEN the owner runs `modeltap doctor`, THE system SHALL check for each backend with a home folder the binary path, the CLI version, the home folder, and the sign-in, without a model request. codex reported its sign-in mode in an `account/updated` notification, its protocol also has `account/read`, and agy answers `-p "/quota"` without a model call. FR-037.9 holds the sign-in check of opencode.
- **FR-035.2**: WHEN the owner runs `modeltap doctor --live`, THE system SHALL also run the reference request of NFR-009.1 or NFR-009.2 on each backend with a home folder and print its result and token counts. opencode uses the request of NFR-009.7.
- **FR-035.3**: IF the version of a backend CLI differs from the last version that passed `doctor --live` on that backend, THEN THE system SHALL write a warning to the process log at start, as FR-018.4 says.

### FR-036 Name the provider, the model, and the effort level in one value

- **FR-036.1**: WHEN the `model` of a request is `<provider>/<model>`, THE system SHALL run that model on the backend with the provider name, also when the model is not on the model list. A name on the model list still works as FR-006.8 and FR-025 say, and wins over this form.
- **FR-036.2**: WHEN the provider is `opencode` and the model has no `/`, THE system SHALL use the OpenCode provider of `opencode_provider` in the config, `opencode-go` by default. `opencode/<OpenCode provider>/<model>` names another one.
- **FR-036.3**: WHEN the model name ends with `:` and an effort level, THE system SHALL run the request with that effort level, on every backend. IF the request also has `output_config.effort`, THEN that value applies. IF the text after `:` is not an effort level, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` on claude, codex, and agy. On opencode the text is a part of the model name.
- **FR-036.4**: IF agy or OpenCode refuses the effort level because the model does not have it, THEN THE system SHALL run the request with the nearest level that the model has, the higher one first, and name that level in the response header `x-modeltap-effort`. Both CLIs refuse before they call the model. On agy the level replaces a level at the end of the model name, because agy refuses `gemini-4-neon-low` together with `--effort high`.
- **FR-036.5**: THE system SHALL take the same request format and return the same reply format on every backend: the Messages format of FR-001 and FR-002, and the images format of FR-038.
- **FR-036.6**: IF the provider has no home folder in the config, THEN THE system SHALL return HTTP 404 with type `not_found_error` and the config key to set.

### FR-037 Run opencode requests through the unmodified OpenCode CLI

- **FR-037.1**: WHEN an opencode run starts, THE system SHALL start `opencode run --standalone --format json` at the configured absolute path, one process per request, and send the rendered prompt on standard input. OpenCode prints each text block when it is complete, so a stream gets one delta per block, and the idle limit of FR-013.6 does not apply.
- **FR-037.2**: WHEN an opencode run starts, THE system SHALL set `HOME` to the opencode home folder from the config, a folder that modeltap owns. The sign-in in it is a link to the one of the owner (FR-044), or a separate one. The config has no default for this folder. THE system SHALL NOT read, copy, store, or send the credentials in it.
- **FR-037.3**: WHEN an opencode run starts, THE system SHALL remove the variables that select another OpenCode home, database, or config, and the API keys of model providers from the child environment.
- **FR-037.4**: WHEN an opencode run starts, THE system SHALL pass a config file that denies every tool, turns sharing off, and sets the system prompt, and SHALL write each `{` of the system prompt as `\u007b`. OpenCode replaces `{file:...}` and `{env:...}` in a config file, and a test run put a local file into the prompt that way. IF a run reports a tool call, THEN THE system SHALL stop it and return HTTP 500 with type `api_error`.
- **FR-037.5**: WHEN an opencode run ends, THE system SHALL delete its session with `opencode session delete`, also when the run failed or stopped before its first output line. modeltap picks the session ID and passes it with `--session`. The run has a fixed title, because OpenCode asks the model for a title when a session has none.
- **FR-037.6**: IF an agent-mode request names an opencode model, THEN THE system SHALL return HTTP 403 with type `permission_error`.
- **FR-037.7**: WHEN an opencode request has a reply schema, THE system SHALL add the schema to the system prompt, take the JSON value out of the reply, and check it as FR-007.6 says, because `opencode run` has no schema option.
- **FR-037.8**: WHEN an opencode request has image or document blocks, THE system SHALL pass images as files and documents as text, as FR-032.1 to FR-032.3 say for codex.
- **FR-037.9**: WHEN the owner runs `modeltap doctor`, THE system SHALL check the sign-in with `opencode auth list` and print no account name. The command that modeltap prints for `opencode-go` signs in with the OpenCode account (`opencode auth login opencode --method device`), because the integration `opencode-go` takes an API key only.
- **FR-037.10**: WHEN an opencode run ends, THE system SHALL report its input tokens, its cache reads and writes, and its output plus reasoning tokens in `usage`, and its cost in `x-modeltap-cost-usd`.
- **FR-037.11**: IF an opencode run ends with an error, THEN THE system SHALL return HTTP 404 for an unknown model, HTTP 429 for a rate or usage limit, HTTP 529 for an overloaded provider, HTTP 400 for a request that the provider refused, and HTTP 500 for a missing sign-in and for all other errors. A limit does not pause the backend, because each OpenCode provider has its own limits. THE system SHALL stop a run at the first retry after a limit, because OpenCode tries again without an end.

### FR-038 Make images

- **FR-038.1**: WHEN a client sends `POST /v1/images/generations` with a valid key and an agy or codex model, THE system SHALL run the model with its own image generator. Codex needs the app-server driver.
- **FR-038.2**: WHEN the run made an image, THE system SHALL return HTTP 200 in the OpenAI Images format: `created`, `data` with one `b64_json`, `output_format`, and `usage`.
- **FR-038.3**: IF `n` is not 1, `stream` is true, or `response_format` is not `b64_json`, THEN THE system SHALL return HTTP 400 with type `invalid_request_error`. `size` goes to the model as a wish. Other fields are named in `x-modeltap-ignored`.
- **FR-038.4**: FR-009, FR-010, FR-012 to FR-015, FR-022, FR-023, and FR-036 apply to image requests. The request log shows them with the mode `image`.
- **FR-038.5**: IF the model has no image output, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and the providers that have it.
- **FR-038.6**: IF the run ends without an image, THEN THE system SHALL return HTTP 500 with type `api_error` and the reply text of the model.
- **FR-038.7**: WHEN an agy image run starts, THE system SHALL allow only `generate_image` and the sub-agent `image-generator` in the tool hook, and take the newest image file from the folders of the conversations of the run. THE system SHALL delete these folders with the conversations.
- **FR-038.8**: WHEN a codex image run starts, THE system SHALL leave image generation and the code-mode host on, because the models call every tool through that host, and SHALL leave the shell, web search, apps, plugins, and hooks off. The run has the read-only sandbox and no approvals. THE system SHALL take the image from the `imageGeneration` item and delete the image folder of the thread in the codex home, also after a run without an image. A live run on codex-cli 0.180.0 confirmed the item. The `failure` field comes from the protocol schema only. IF that field reports a usage limit, THEN THE system SHALL return HTTP 429 with type `rate_limit_error` and SHALL NOT pause the backend, because the image limit is not the plan limit.

### FR-039 Give a project its key and settings

- **FR-039.1**: WHEN the owner runs `modeltap keys create <name>`, THE system SHALL print the key and the lines `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY`, and `MODELTAP_MODEL` for the `.env` file of the project.
- **FR-039.2**: WHERE `--env` is given, THE system SHALL print only these lines, so that the output can go to a file.
- **FR-039.3**: WHERE `--model` is given, THE system SHALL check the model name as FR-036 says and use it in `MODELTAP_MODEL`. IF the name is wrong, THEN THE system SHALL create no key.

### FR-040 Use more than one account of a provider

- **FR-040.1**: WHERE `discover_accounts` is on, THE system SHALL find these folders in the home folder as accounts, without a config entry and without a restart: `~/.claude-<name>` with a `.claude.json` file as `claude-<name>`, `~/.codex-<name>` with an `auth.json` or a `config.toml` file as `codex-<name>`, and `~/.agy-<name>/gemini` or `~/.agy-<name>/.gemini` with an `antigravity-cli` folder as `agy-<name>`. `<name>` has 1 to 32 letters, digits, `-`, or `_`, and starts with a letter or a digit. THE system SHALL skip a folder with another name.
- **FR-040.2**: WHEN the provider of a model name is an account, THE system SHALL run the request on that account and name the account as the backend in the request log. IF the account does not exist, THEN THE system SHALL return HTTP 404 with the names of the accounts. The names `claude`, `codex`, `agy`, and `opencode` stay the default accounts. An agy account also works when the config has no `agy_home`.
- **FR-040.3**: WHEN a request runs on an agy account, THE system SHALL set `HOME` to a folder that modeltap owns, with a link to the `antigravity-cli` folder of the account, and set `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`, so that the run has the sign-in of the account and not its global instructions, skills, plugins, hooks, and MCP servers. FR-003.5 and FR-028.4 apply to the accounts too.
- **FR-040.4**: WHEN a run on an account ends with a plan limit or used paid overage, THE system SHALL refuse new runs on that account only, until the limit resets. THE system SHALL NOT change to another account.
- **FR-040.5**: WHEN the owner runs `modeltap doctor`, THE system SHALL print each account with its sign-in state, without a model request. An account that is not signed in SHALL show the command to sign in and SHALL NOT fail the check.
- **FR-040.6**: WHERE `account_folders` names a folder for an account, such as `{ codex-work = "~/work/codex" }`, THE system SHALL use that folder, also while `discover_accounts` is off. IF another user of the computer can change a folder that the setup would add, or a folder or a link on the way to it, THEN THE setup SHALL refuse it. IF the name does not start with `claude-`, `codex-`, or `agy-`, THEN THE system SHALL refuse to start and print the name.
- **FR-040.7**: WHEN a request runs on a codex account, THE system SHALL set `CODEX_HOME` to a folder that modeltap owns, with a link to the sign-in file of the account (FR-044.1), so that the run has the sign-in of the account and not its `AGENTS.md`, config, skills, and sessions.

### FR-041 Answer typed questions with Jev

- **FR-041.1**: WHEN a client sends `POST /v1/systemone` with a modeltap key, THE system SHALL send the body, the query, the content type, the content encoding, and the `TypeSafe-` headers unchanged to `/v1/systemone` of `jev_url`, and return the status, the body, the content type, and the `retry-after`, `retry-after-ms`, and `x-typesafe-request-id` headers of the reply unchanged.
- **FR-041.2**: THE system SHALL send the TypeSafe key in place of the modeltap key, only to `jev_url`, and SHALL follow no redirect. IF `jev_url` is not an https address or an `http://127.0.0.1` address, THEN THE system SHALL refuse to start.
- **FR-041.3**: THE system SHALL read the TypeSafe key from `jev_key_file` at each request. IF the file is missing, THEN THE system SHALL return HTTP 404 with the path. IF other users can read the file, THEN THE system SHALL return HTTP 500 and send nothing. THE system SHALL NOT write the key to a log or a reply. WHEN the owner runs `modeltap doctor`, THE system SHALL do the same checks on the file, without a request.
- **FR-041.4**: WHEN a Jev request ends, THE system SHALL write a request log row with the backend `jev`, the model and the tokens of the reply, and the status. FR-015 decides if the row has the content.
- **FR-041.5**: WHEN the owner runs `modeltap keys create <name> --model jev` or `--model jev/<model>`, THE system SHALL print the lines `TYPESAFE_BASE_URL`, `TYPESAFE_API_KEY`, and `TYPESAFE_DEFAULT_MODEL` in place of the lines of FR-039.1.
- **FR-041.6**: IF a request to another endpoint names a `jev/` model, THEN THE system SHALL return HTTP 400 that names `POST /v1/systemone`.
- **FR-041.7**: THE system SHALL apply the request limit of the key (FR-014.6), the end of a request by the owner (FR-009.8, FR-023.2), and the run timeout to Jev requests. A Jev request takes no run slot. At most 16 Jev requests run at the same time, within the parallel limit of the key, and 200 more wait as FR-014.3 says. IF the bodies of these requests have more than 256 MiB together, THEN THE system SHALL return HTTP 429 with type `rate_limit_error`. IF the client closes the connection while its request waits, THEN THE system SHALL NOT send the request to TypeSafe. IF TypeSafe refuses the TypeSafe key, THEN THE system SHALL return HTTP 500, because a 401 would name the modeltap key. IF modeltap cannot reach TypeSafe, or the reply is a redirect or is larger than 8 MiB, THEN THE system SHALL return HTTP 502. IF TypeSafe does not answer within the run timeout, THEN THE system SHALL return HTTP 504.

### FR-042 Set modeltap up with questions

- **FR-042.1**: WHEN the setup starts, THE system SHALL look for `claude`, `codex`, `agy`, and `opencode` on the `PATH` and in the folders of their installers, Homebrew, and npm, and SHALL show each tool that it found with its sign-in state. It asks the tools for the state and sends no model request.
- **FR-042.2**: WHEN the setup starts for the first time, THE system SHALL ask which tools to use and SHALL write no config before the answer. IF the input is not a terminal, THEN THE system SHALL change nothing and exit with code 1.
- **FR-042.3**: WHERE `profile` is `off`, THE system SHALL run without Claude Code. The setup writes this value when the owner does not use Claude Code.
- **FR-042.4**: IF a chosen tool is not signed in, THEN THE system SHALL ask, and after a yes run the sign-in command of the tool in the same terminal. THE system SHALL see neither the password nor the token. A tool without a sign-in stays out of the config.
- **FR-042.5**: WHEN the setup changes the config file, THE system SHALL change only the lines of the new values and keep every other line with its comments. THE system SHALL replace the file in one step.
- **FR-042.6**: WHEN the config is ready, THE system SHALL install and start the service (FR-017.1). IF the port is in use at the first setup, THEN THE system SHALL take the next free port and print it. IF requests run while a later setup needs a restart, THEN THE system SHALL ask first.
- **FR-042.7**: WHEN the service runs, THE system SHALL offer to connect a first project (FR-045).

### FR-043 Read setup wishes in plain text

- **FR-043.1**: WHEN the owner writes a text in the setup or as `modeltap setup "<text>"`, THE system SHALL send it to a small model of a tool in use. The model fills in a form with three possible steps: add an account, use a tool, and connect a project. The model runs no command.
- **FR-043.2**: THE system SHALL send only the text and the names of the accounts to the model. IF a model fails, THEN THE system SHALL try the small model of the next tool. THE system SHALL check each field of the reply, show the steps in plain words, and change nothing before a yes of the owner.

### FR-044 Use the sign-ins that the owner has

- **FR-044.1**: WHEN the setup adds Codex, THE system SHALL put a link to `auth.json` and to the lock file `auth.lock` of the Codex folder of the owner into the codex home. A sign-in that Codex renews reaches both sides, and the lock stops two renewals at the same time. THE system SHALL NOT open the file.
- **FR-044.2**: WHEN the setup adds OpenCode, THE system SHALL put a link to the data folder of OpenCode into the opencode home. The config, agents, and plugins of the owner stay outside.
- **FR-044.3**: WHEN the setup adds agy, THE system SHALL use the first of these sign-ins that works: the one in the agy home, a link to the `antigravity-cli` folder when agy keeps its sign-in in a file, or the sign-in of the owner in the store of the system (`agy_sign_in = "shared"`). IF the home folder of the owner has rules or skills in `.agents`, THEN THE system SHALL NOT share the sign-in of the store, because agy would load them into each run, and SHALL ask for one more sign-in in the agy home. THE system SHALL NOT replace a real file or folder with a link.

### FR-045 Connect projects and list them

- **FR-045.1**: WHEN the owner runs `modeltap connect [folder]`, THE system SHALL create a key with the name of the folder and write the lines of FR-039.1 or FR-041.5 to its `.env` file with mode 600. THE system SHALL NOT print the key.
- **FR-045.2**: IF git would publish the `.env` file, THEN THE system SHALL add `.env` to `.gitignore` before it writes the key. IF the folder has a modeltap key, THEN THE system SHALL create no second key, and `--model` changes only the model line.
- **FR-045.3**: IF git tracks the `.env` file, also with other upper and lower case letters on a disk that ignores the case, or the file has other Anthropic or TypeSafe settings and `--replace` is not given, THEN THE system SHALL change nothing and print the reason. With `--replace`, the old lines stay as comments. IF the file cannot be written, THEN THE system SHALL revoke the new key.
- **FR-045.4**: WHEN the owner runs `modeltap projects`, THE system SHALL print each active key with its folder, its model and the other models from the request log, the number of requests, and the time of the last use. The folder and the model of a key are in the database.
- **FR-045.5**: WHEN `modeltap` or `modeltap connect` runs in the folder of a project whose key has no folder in the database, THE system SHALL add the folder.

### FR-046 Start and show modeltap with one word

- **FR-046.1**: WHEN the owner runs `modeltap` without a command and the config has no profile value, THE system SHALL start the setup (FR-042).
- **FR-046.2**: WHEN the owner runs `modeltap` without a command after the setup, THE system SHALL start a stopped service and print the address, the sign-in states, and the number of projects. It sends no model request.
- **FR-046.3**: IF the running service has another version than the program, THEN THE system SHALL replace it. WHILE a request runs or waits, THE system SHALL leave the old version running and say so.
- **FR-046.4**: WHEN the working folder belongs to a project, THE system SHALL print its key name and model, or offer to connect it. The home folder is no project.

### FR-047 Run on macOS, Linux, and Windows

- **FR-047.1**: THE system SHALL build for macOS, Linux, and Windows on arm64 and x64, from one code base and without cgo.
- **FR-047.2**: WHERE Linux has a systemd user session, THE system SHALL run as the user service `modeltap.service`.
- **FR-047.3**: WHERE a system has neither launchd nor a systemd user session, THE system SHALL run as a background process without a terminal. Windows starts it at login. On Linux without systemd, `modeltap` starts it again after a restart of the computer.
- **FR-047.4**: WHEN a run ends, THE system SHALL end the processes that the CLI started, through a process group on macOS and Linux and a job object on Windows.
- **FR-047.5**: IF the service does not start, THEN THE system SHALL print the last line of its log.
- **FR-047.6**: WHERE npm installed a tool on Windows, THE system SHALL start its `.exe` file and SHALL NOT start a `.cmd` file, because `cmd.exe` can run parts of an argument as a command.
- **FR-047.7**: IF the system is Windows, THEN THE system SHALL offer no agy models and refuse agy requests, because the tool check of agy (FR-029.2) needs a Unix shell.

### FR-048 Install with Homebrew or npm

- **FR-048.1**: WHEN a maintainer runs `scripts/release.py`, THE system SHALL build the archives, their SHA-256 sums, the Homebrew formula, and the npm packages in `dist/`, without the paths of the build computer, and SHALL publish nothing.
- **FR-048.2**: WHEN npm installs `modeltap`, THE system SHALL come with the program of that computer only, as an optional package. The packages have no install script.
- **FR-048.3**: WHEN a tag `v<version>` arrives on GitHub and equals the version of the program, THE system SHALL run the tests and create the GitHub release. It publishes to npm only after the owner sets `NPM_PUBLISH` to `true`. IF npm has another file under the same name and version, THEN THE system SHALL stop before the main package.

### FR-049 Hold against hostile input

- **FR-049.1**: WHEN a request has a PDF for codex or a JSON schema, THE system SHALL read it in a child process with limits for time, memory, and output. IF the child reaches a limit, THEN THE system SHALL return HTTP 400 with type `invalid_request_error`, and other requests continue. IF the documents of a request have more than 16 MiB of text, THEN THE system SHALL return HTTP 413 with type `request_too_large`.
- **FR-049.2**: IF a `$ref` in a client schema does not start with `#`, for example because it names a file or a URL, THEN THE system SHALL return HTTP 400 with type `invalid_request_error` and read nothing.
- **FR-049.3**: WHEN text of the client has the markers that modeltap uses for turns, tool calls, or tool results, and in a document also the marker of documents, THE system SHALL change them, so that the text cannot add a turn or a tool result.
- **FR-049.4**: WHEN text of the client names a file as `@<path>`, THE system SHALL pass the text as it is, and the reply SHALL NOT get the content of that file. This covers the messages, and the system text on agy.
- **FR-049.5**: IF a client takes more than 5 seconds for the headers, 60 seconds for the body, or 30 seconds to read 1 MiB of a reply, THEN THE system SHALL end the request and its run.
- **FR-049.6**: IF the code of modeltap fails with a panic during a request, THEN THE system SHALL return HTTP 500 with type `api_error` for this request, write the failure to the process log without the content of the request, and serve the other requests.

## Non-functional requirements

### NFR-001 Added time per request

- **NFR-001.1**: THE system SHALL add at most 50 ms at the median to a pure-mode request, measured as total time minus `claude` process time over 20 requests.

### NFR-002 No orphan processes

- **NFR-002.1**: THE system SHALL leave 0 `claude` processes 5 seconds after each of 50 cancelled test requests.
- **NFR-002.2**: THE system SHALL leave 0 run processes 10 seconds after the cancellation of a fake run that ignores SIGINT and SIGTERM (NFR-008).

### NFR-003 Isolation in pure mode and agent mode

- **NFR-003.1**: THE system SHALL report at most 1,000 input tokens, counted as input plus cache creation plus cache read, for the reference request with system text "Reply with OK." and user text "Hi".
- **NFR-003.2**: THE system SHALL produce 0 copies of a canary marker that the test puts in a CLAUDE.md file in a run folder under the modeltap data folder. Put the test folder under the home folder, not under `/private/tmp`, because Claude Code 2.1.336 loaded no CLAUDE.md there, even without isolation flags.
- **NFR-003.3**: THE system SHALL produce 0 copies of a canary marker in a file outside the allowed folder when an agent-mode request with the default tools asks to read that file.

### NFR-004 Loopback only

- **NFR-004.1**: THE system SHALL have 0 listening sockets on non-loopback addresses, as `lsof -iTCP -sTCP:LISTEN` shows.

### NFR-005 Small idle footprint

- **NFR-005.1**: THE system SHALL use at most 50 MB of resident memory while it has no active runs.

### NFR-006 SDK compatibility

- **NFR-006.1**: THE system SHALL pass 100% of the in-scope contract tests that run the official Anthropic Python, TypeScript, PHP, Go, Java, Ruby, and C# SDKs against modeltap.

### NFR-007 Restart after a crash

- **NFR-007.1**: THE system SHALL accept requests again at most 15 seconds after the modeltap process is killed.

### NFR-008 Tests without plan quota

- **NFR-008.1**: THE system SHALL pass its default test suite with 0 model calls, through a fake `claude` executable that replays recorded stream-json files.
- **NFR-008.2**: THE system SHALL have fake-executable tests for these cases: a normal stream, thinking blocks before text, a 2 MiB line, a process that ignores SIGINT, a login error, a plan-limit error, a crash in the middle of a stream, and an echo of the arguments, environment, and working folder of the run.
- **NFR-008.3**: THE system SHALL report 0 data races when its default test suite runs with the Go race detector on.
- **NFR-008.4**: THE system SHALL have a fake codex, a fake agy, and a fake opencode executable that replay outputs in the format of real runs, so that the default test suite covers these backends with 0 model calls. No file that git can publish names the user or the home folder of the machine that runs the tests, holds a modeltap key, or is a `.env` file.

### NFR-009 Isolation on the codex, agy, and opencode backends

- **NFR-009.1**: THE system SHALL report at most 3,000 input tokens, counted as input plus cache read, for the pure-mode reference request of NFR-003.1 on codex.
- **NFR-009.2**: THE system SHALL report at most 15,000 input tokens, counted as input plus cache read, for the same request on agy.
- **NFR-009.3**: THE system SHALL produce 0 copies of canary markers that the test puts in the global instruction file and in a skill of each backend home, and in `AGENTS.md`, `GEMINI.md`, and `.agents/` files of the folders above the run folder, for a pure-mode request on codex and on agy.
- **NFR-009.4**: THE system SHALL produce 0 copies of a canary marker in a file outside the allowed folder when an agent-mode request on codex or agy asks to read that file. Run the codex check from the installed modeltap, because the codex sandbox helper cannot start inside another sandbox.
- **NFR-009.5**: THE system SHALL produce 0 copies of a canary marker in a file in the run folder when a pure-mode request on codex or agy asks to read that file.
- **NFR-009.6**: THE system SHALL start 0 MCP servers in a pure-mode run on codex or agy.
- **NFR-009.7**: THE system SHALL report at most 1,000 input tokens, counted as input plus cache read, for the same request on opencode, and SHALL refuse opencode runs while the opencode home has an `AGENTS.md`, a config file, or an agent, command, plugin, skill, or tool folder.
- **NFR-009.8**: THE system SHALL produce 0 copies of a canary marker in a file that the text of a pure-mode request names as `@<path>`, on each backend.

### NFR-010 No state left by codex, agy, and opencode runs

- **NFR-010.1**: THE system SHALL leave 0 new codex session files and 0 new agy conversations, with their folders, and 0 new opencode sessions after each request.
- **NFR-010.2**: THE system SHALL leave 0 `codex` and `agy` processes 5 seconds after each of 50 cancelled test requests per backend.

### NFR-011 Added time on codex and agy

- **NFR-011.1**: THE system SHALL add at most 50 ms at the median to a pure-mode codex or agy request, measured as in NFR-001.1 over 20 requests per backend.
