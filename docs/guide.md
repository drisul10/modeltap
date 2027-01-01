# Guide

This guide has the details of each part of modeltap. For the installation and the first project, see the
[README](../README.md).

- [Projects and keys](#projects-and-keys)
- [Choose the provider, the model, and the effort level](#choose-the-provider-the-model-and-the-effort-level)
- [Use more than one account](#use-more-than-one-account)
- [Use more than one model in a project](#use-more-than-one-model-in-a-project)
- [Make images](#make-images)
- [Ask Jev typed questions](#ask-jev-typed-questions)
- [Differences from the Anthropic API](#differences-from-the-anthropic-api)
- [Agent mode](#agent-mode)
- [Security](#security)
- [Sign-ins](#sign-ins)
- [Settings](#settings)
- [Commands](#commands)

## Projects and keys

`modeltap connect` creates a key for the project in the current folder and adds three settings to its `.env` file:

```bash
modeltap connect --model claude/sonnet:high
```

```bash
ANTHROPIC_BASE_URL=http://127.0.0.1:8723
ANTHROPIC_API_KEY=mt-...
MODELTAP_MODEL=claude/sonnet:high
```

- The command does not show the key. The database of modeltap has only a hash of it.
- When git would publish the `.env` file, modeltap adds it to `.gitignore` first.
- When the file already has other Anthropic settings, modeltap changes nothing until you add `--replace`. The old lines
  stay in the file as comments.
- Run the command again with another `--model` to change only the model.
- `modeltap projects` lists the projects with the folder, the models, and the last use of each one.
- `modeltap keys revoke <name>` ends the access of one project.

The Anthropic SDKs read the first two variables on their own, but they do not open the `.env` file. Load it first,
for example with `python-dotenv`, with `node --env-file=.env`, or in the shell:

```bash
while IFS='=' read -r name value; do
  case "$name" in
    ANTHROPIC_BASE_URL | ANTHROPIC_API_KEY | MODELTAP_MODEL | MODELTAP_IMAGE_MODEL) export "$name=${value%$'\r'}" ;;
  esac
done < .env
```

These lines take only the four settings. `source .env` would also run each command that someone put into the file. For
Jev, use the names `TYPESAFE_BASE_URL`, `TYPESAFE_API_KEY`, and `TYPESAFE_DEFAULT_MODEL`.

The project sends `MODELTAP_MODEL` as the model. In Python:

```python
import os
import anthropic

client = anthropic.Anthropic()
reply = client.messages.create(
    model=os.environ["MODELTAP_MODEL"],
    max_tokens=1000,
    messages=[{"role": "user", "content": "Hi"}],
)
print(reply.content[0].text)
```

In JavaScript, with `@anthropic-ai/sdk`:

```js
import Anthropic from "@anthropic-ai/sdk";

const client = new Anthropic();
const reply = await client.messages.create({
  model: process.env.MODELTAP_MODEL,
  max_tokens: 1000,
  messages: [{ role: "user", content: "Hi" }],
});
console.log(reply.content[0].text);
```

Without an SDK (`-H @-` keeps the key out of the process list, which every user of the computer can read):

```bash
printf 'x-api-key: %s' "$ANTHROPIC_API_KEY" | curl "$ANTHROPIC_BASE_URL/v1/messages" -H @- \
  -H "content-type: application/json" \
  -d "{\"model\": \"$MODELTAP_MODEL\", \"max_tokens\": 1000, \"messages\": [{\"role\": \"user\", \"content\": \"Hi\"}]}"
```

## Choose the provider, the model, and the effort level

The value is `<provider>/<model>` or `<provider>/<model>:<effort>`. To change the provider, change this value. The
code of the project stays the same.

| Provider | Tool | Example |
| --- | --- | --- |
| `claude` | Claude Code | `claude/opus:high` |
| `codex` | Codex CLI | `codex/gpt-6.2-sol:medium` |
| `agy` | Antigravity CLI | `agy/gemini-4-neon:low` |
| `opencode` | OpenCode | `opencode/deepseek-v4.1-flash:high` |

- `opencode/<model>` uses the OpenCode Go provider. `opencode/<OpenCode provider>/<model>` uses another one.
- The effort levels are `low`, `medium`, `high`, `xhigh`, and `max`. Without a level, the tool uses its default.
- `agy` and OpenCode tell modeltap when a model does not have the level. modeltap then uses the nearest one and names
  it in the response header `x-modeltap-effort`.
- `output_config.effort` in a request wins over the level in the model name.
- The short names of the model list, such as `sonnet`, work without a provider.

## Use more than one account

`claude`, `codex`, and `agy` are your default accounts. modeltap also finds your other Claude Code, Codex, and
`agy` accounts on its own, without a config entry and without a restart. Put the account name in place of the provider:

```bash
MODELTAP_MODEL=agy-work/gemini-4-neon:low
```

| Folder in your home folder | Provider name | Sign in once with |
| --- | --- | --- |
| `~/.claude-<name>` | `claude-<name>` | `CLAUDE_CONFIG_DIR=~/.claude-<name> claude auth login` |
| `~/.codex-<name>` | `codex-<name>` | `CODEX_HOME=~/.codex-<name> codex login` |
| `~/.agy-<name>/gemini` | `agy-<name>` | `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 agy --gemini_dir=$HOME/.agy-<name>/gemini` |

- `modeltap setup "add agy-work"` creates the folder and opens the sign-in for you.
- An account in another folder needs one line in the config: `account_folders = { codex-work = "~/work/codex" }`.
- `modeltap doctor` lists the accounts that it found and shows if each one is signed in.
- A run uses only the sign-in of the account. Your personal instructions, skills, hooks, and MCP servers in that
  folder do not reach the replies.
- Each account has its own plan limit in modeltap. A project stays on its account when the limit is reached. modeltap
  does not change to another account.
- Every modeltap key can use every account. To turn this off, set `discover_accounts = false` in the config.

## Use more than one model in a project

modeltap reads the provider from the `model` of each request, so one project can use several models with the same key.
Add one variable per task to the `.env` file. This example uses OpenCode for text and Codex for images:

```bash
MODELTAP_MODEL=opencode/deepseek-v4.1-flash:low
MODELTAP_IMAGE_MODEL=codex/gpt-6-luna:low
```

Then send the matching variable in each request. In JavaScript:

```js
import Anthropic from "@anthropic-ai/sdk";

const client = new Anthropic();
const reply = await client.messages.create({
  model: process.env.MODELTAP_MODEL,
  max_tokens: 1000,
  messages: [{ role: "user", content: "Describe a red circle in one sentence" }],
});
console.log(reply.content[0].text);

const res = await fetch(`${process.env.ANTHROPIC_BASE_URL}/v1/images/generations`, {
  method: "POST",
  headers: { "x-api-key": process.env.ANTHROPIC_API_KEY, "content-type": "application/json" },
  body: JSON.stringify({ model: process.env.MODELTAP_IMAGE_MODEL, prompt: "A red circle on a white background" }),
});
if (!res.ok) throw new Error(await res.text());
const image = Buffer.from((await res.json()).data[0].b64_json, "base64");
```

Only your project reads these variables, so you can choose other names and add more of them. Each provider has its own
plan limit. When Codex reaches its limit, requests to OpenCode continue to work.

## Make images

`POST /v1/images/generations` takes the OpenAI Images format and returns the image as `b64_json`:

```bash
printf 'x-api-key: %s' "$ANTHROPIC_API_KEY" | curl "$ANTHROPIC_BASE_URL/v1/images/generations" -H @- \
  -H "content-type: application/json" \
  -d '{"model": "agy/gemini-4-neon:low", "prompt": "A red circle on a white background"}'
```

This works on `agy` and `codex`, because their models have an image generator. On the other providers the request
gets HTTP 400. On codex, name a normal model such as `codex/gpt-6.2-sol:low`. It calls the image generator itself.
Codex refuses the name `gpt-image-2` with a ChatGPT account.

## Ask Jev typed questions

Jev is a model of TypeSafe. It writes no text. It answers typed questions about your data with probabilities, so it
has its own endpoint, `POST /v1/systemone`, in the format of the
[TypeSafe API](https://docs.typesafe.ai). TypeSafe bills your TypeSafe account for each request.

Save your TypeSafe key once, in a file that only you can read. Run this command in a terminal first. Then copy the
key, paste it into the terminal, and press Return. The terminal does not show the key:

```bash
(umask 077; read -rs k; echo "$k" > ~/.config/modeltap/jev.key)
```

`modeltap doctor` shows if the file holds a key.

Then connect the project. The TypeSafe SDKs read these three variables on their own:

```bash
modeltap connect --model jev
```

```bash
TYPESAFE_BASE_URL=http://127.0.0.1:8723
TYPESAFE_API_KEY=mt-...
TYPESAFE_DEFAULT_MODEL=jev-latest
```

Without an SDK:

```bash
printf 'Authorization: Bearer %s' "$TYPESAFE_API_KEY" | curl "$TYPESAFE_BASE_URL/v1/systemone" -H @- \
  -H "content-type: application/json" \
  -d '{"model": "jev-latest", "state": "I was charged twice.", "questions": {"billing": {"type": "noul", "instructions": "Is this message about billing?"}}}'
```

modeltap sends the request to TypeSafe unchanged and returns the reply unchanged. The project never gets your TypeSafe
key. The model list call of the TypeSafe SDKs does not work, because `GET /v1/models` is the list of modeltap.

## Differences from the Anthropic API

- modeltap accepts `max_tokens`, `temperature`, `top_p`, `top_k`, and some other fields but does not apply them.
  The response header `x-modeltap-ignored` names them.
- There is no token counting, batches, or files endpoint.
- On OpenCode, a stream sends each text block in one piece, because the tool prints a block when it is complete.
- The full message history goes to the CLI on each request. modeltap keeps no session.

## Agent mode

By default, a request acts as a plain model with no tools. Agent mode lets a request use the CLI's own tools in
a folder. It is off until you allow it for a key in the config:

```toml
[keys.my-script]
agent = true
agent_folders = ["~/dev/project"]
```

Restart modeltap, then send the headers `x-modeltap-mode: agent` and `x-modeltap-workdir: <folder>`. The default tools
can only read.

- On codex and `agy`, agent mode stays off until the installed version of the CLI passes
  [scripts/canary.py](../scripts/canary.py). An update of the CLI turns it off again. `modeltap doctor` shows the state.
- OpenCode has no agent mode in modeltap.
- modeltap checks the folder when the request arrives and again when the run starts. It refuses a folder with settings
  of the CLI that it cannot turn off, for example `.codex/` for codex or `AGENTS.md` for `agy`.
- Allow only folders that you trust. A model can follow instructions that it reads in a file.

## Security

What modeltap does:

- It listens on `127.0.0.1` only, asks for a key on each request, and refuses requests that a web page sends. The
  database has a hash of each key.
- A text request gives the model no tools. The text can name a file as `@notes.txt`, and the tool does not open it.
- PDF files and JSON schemas of a request are read in a separate process with limits for time and memory. A schema
  cannot load a file or a URL.
- An image URL that leads to your computer or your local network gets HTTP 400.
- A client that sends or reads too slowly loses its connection, so that it cannot block the other projects.
- modeltap does not open the sign-in files of the tools, and a tool never sees a modeltap key.

What you must know:

- A key gives access to every provider and account in modeltap, and to Jev when you saved a TypeSafe key. TypeSafe
  bills each Jev request. Keep a key in the `.env` file of its project, and revoke it when you do not need it. The
  limits of a key are in `[keys.<name>]` of the config.
- A program that runs under your user account can read your files, and so also the `.env` files with the keys. modeltap
  does not protect against such a program.
- A model can follow instructions in the text that you send to it, for example in a web page. Check a reply before
  your code runs it or puts it into a page.

## Sign-ins

Codex, `agy`, and OpenCode each get a settings folder of modeltap, so that your personal instructions and skills do not
reach the replies. The setup puts a link to your sign-in into that folder. modeltap never opens a sign-in file.

`agy` can need one more sign-in for modeltap. This happens on macOS when your home folder has rules or skills in
`~/.agents`, because `agy` would load them into each reply. The setup asks for it.

To sign in by hand, use the folder of modeltap:

```bash
CODEX_HOME=~/.local/share/modeltap/codex-home codex login
HOME=~/.local/share/modeltap/agy-home agy login
HOME=~/.local/share/modeltap/opencode-home opencode auth login opencode --method device --standalone
```

## Settings

The settings are in `~/.config/modeltap/config.toml`, with a comment on each one. `modeltap config show` prints the
values in use. Run `modeltap restart` after a change.

- At most 3 requests run at the same time, and 20 more wait for up to 30 seconds each. A request can run for 5
  minutes, or 15 minutes in agent mode. Change this in `[limits]`.
- The request log keeps the time, key name, model, status, and token counts of each request for 90 days. It keeps
  prompts and replies only if you set `log_content = true`.
- A `[keys.<name>]` section changes the settings of one key, for example `requests_per_minute`, `max_parallel`,
  and `log_content`.

## Commands

| Command | What it does |
| --- | --- |
| `modeltap` | Set modeltap up the first time. After that, start the service and show a short state |
| `modeltap setup` | Add tools and accounts. A sentence can follow, for example `"also add agy-work"` |
| `modeltap connect` | Connect the project in this folder, or change its model with `--model` |
| `modeltap projects` | List the projects that use modeltap |
| `modeltap status`, `ps`, `kill` | Show the state, list requests, and end a request |
| `modeltap logs`, `stats` | Show the request log and the usage per key, model, and day |
| `modeltap keys create`, `list`, `revoke` | Manage the keys without a project folder. `create` takes `--model` and `--env` |
| `modeltap doctor` | Check the setup and the accounts. `--live` also sends one small request to each default CLI |
| `modeltap config init`, `show` | Write the config file, and print the values in use |
| `modeltap install`, `uninstall` | Add or remove the service that starts at login |
| `modeltap start`, `stop`, `restart` | Control the service |
| `modeltap serve` | Run modeltap in the terminal |

Run `modeltap doctor --live` after each update of a CLI, because an update can change its output format.
