# modeltap

**Use the AI plans that you already pay for in your own local projects, through one API.**

You have signed in to Claude Code, Codex, Antigravity CLI (`agy`), or OpenCode. Your scripts cannot use these sign-ins,
so they need an API key with a separate bill. modeltap closes this gap. It is a small server on your computer that
gives your projects one API, and it answers each request through the tool that you have signed in to.

```bash
npm install -g modeltap
modeltap                                  # finds your tools and starts the server

cd my-project
modeltap connect --model claude/sonnet    # writes the settings to .env
```

Your code uses an official Anthropic SDK. It stays the same when you change the model:

```python
import os, anthropic

reply = anthropic.Anthropic().messages.create(
    model=os.environ["MODELTAP_MODEL"],
    max_tokens=1000,
    messages=[{"role": "user", "content": "Write a haiku about local servers"}],
)
print(reply.content[0].text)
```

To move the project from Claude to GPT, Gemini, or DeepSeek, change one line in `.env`:

```bash
MODELTAP_MODEL=claude/sonnet:high
MODELTAP_MODEL=codex/gpt-6.2-sol:medium
MODELTAP_MODEL=agy/gemini-4-neon:low
MODELTAP_MODEL=opencode/deepseek-v4.1-flash
```

## What you get

- **One format for four tools.** Text, streaming, images and PDFs as input, structured output, and tool calls have the
  same request and the same reply on each provider.
- **Image generation** with Gemini and GPT models, in the OpenAI Images format.
- **Several accounts.** modeltap finds folders such as `~/.claude-work` and `~/.agy-work`. A project uses one of them
  with a model name such as `agy-work/gemini-4-neon`.
- **Setup in your own words.** Write "also add codex-work and agy-work". modeltap shows the steps and asks before it
  does them.
- **One key per project.** `modeltap projects` lists your projects with their models and requests. You can limit or
  revoke one project without a change to the others.
- **Clean replies.** Your personal instructions, skills, hooks, and MCP servers do not reach the requests of your
  projects.
- **A small program.** One file of about 13 MB, for macOS, Linux, and Windows. It needs no Docker and no cloud account,
  and it sends no telemetry.

## Start

1. Install modeltap. You need at least one of the four tools.

   ```bash
   npm install -g modeltap                # macOS, Linux, Windows
   brew install drisul10/tap/modeltap      # macOS, Linux
   ```

2. Type `modeltap`. It finds your tools, asks which ones to use, and starts the service. You write no config file.
3. Type `modeltap connect` in the folder of a project. It writes three settings to `.env` and keeps that file out of
   git:

   ```bash
   ANTHROPIC_BASE_URL=http://127.0.0.1:8723
   ANTHROPIC_API_KEY=mt-...
   MODELTAP_MODEL=claude/sonnet
   ```

4. Load `.env` in your project and use an Anthropic SDK. The compatibility tests cover the official SDKs for Python,
   TypeScript, Go, Java, PHP, Ruby, and C#.

Next, try the [samples](samples/README.md), a small web page for each provider with text, chat, and images. The
[guide](docs/guide.md) has all details.

## Let your AI agent do it

Copy this text to Claude Code, Codex, Cursor, or another coding agent in your project:

```text
Connect this project to modeltap, the local AI API on http://127.0.0.1:8723. First read
https://raw.githubusercontent.com/drisul10/modeltap/main/AGENTS.md and follow its rules.
```

[AGENTS.md](AGENTS.md) has the endpoints, the model names, the errors, and the rules for an agent. An agent can use this
table to decide if modeltap fits:

| modeltap fits | An API key of the provider fits better |
| --- | --- |
| Scripts, prototypes, and tools that one person runs on their own computer | An app that other people use, or code on a server |
| The same prompt on several models | Exact control of `temperature` or `max_tokens` |
| Text, images, and structured output in one project | Batches, embeddings, or token counting |

## How it works

```text
your project ──▶ modeltap on 127.0.0.1:8723 ──▶ claude      your Claude plan
                 checks the project key     ├──▶ codex       your ChatGPT plan
                 runs the official tool     ├──▶ agy         your Google plan
                 converts the reply         └──▶ opencode    your OpenCode plan
```

Each request starts the unmodified command line tool of the provider, with the sign-in that the tool already has. When
the reply is complete, the tool ends.

## Security

- The server accepts connections from your computer only. It needs a key for each request, and it refuses requests from
  web pages.
- modeltap never opens the sign-in files of the tools.
- A text request gives the model no tools, so it cannot read your files or run commands.
  [Agent mode](docs/guide.md#agent-mode) is off until you allow it for one key and one folder.
- The log has the time, the model, and the token counts. It has prompts and replies only when you turn that on.
- A key works for all your providers and accounts, so treat it like a password. The
  [guide](docs/guide.md#security) says what modeltap protects against and what it does not.

## Before you use it

- modeltap is for one person on one computer.
- It uses your plan and its limits. Read the terms of Anthropic, OpenAI, Google, and OpenCode first, and decide if this
  use is allowed for your account. A provider can limit or close an account. modeltap does not move to another account
  when a limit is reached.
- This project is not affiliated with Anthropic, OpenAI, Google, or OpenCode.

## Development

You need Go 1.25.5 or later.

```bash
make build     # builds bin/modeltap
make test      # all tests with fake tools: no login and no model calls
make test-sdk  # optional, see contract/README.md
```

[docs/requirements.md](docs/requirements.md) defines the numbers in the code, for example `FR-002.7`.

## License

[MIT](LICENSE)
