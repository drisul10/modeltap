# Guide for AI agents

Read this file when you connect a project to modeltap, or when you try modeltap for the owner. [README.md](README.md)
has the details. For work on modeltap itself, see "Development" there.

modeltap is a local HTTP server on `http://127.0.0.1:8723`. It sends each request to an AI command line tool that the
owner has signed in to: Claude Code, Codex, `agy`, or OpenCode.

## Rules

1. Never show or commit a key. A key starts with `mt-` and stays in the `.env` file of the project.
2. Each text or image request uses the plan of the owner, and each Jev request costs money. Test with one short request.
   Ask the owner before you run a loop, a batch, an image, or `modeltap doctor --live`.
3. Do not change to another provider or account to get around a plan limit. Tell the owner about the limit.
4. Use modeltap only for local work. An app that other people use needs its own provider key.

## Connect a project

1. Check that modeltap runs. If it does not answer, ask the owner to run `modeltap` in a terminal. The first run asks
   questions that only the owner can answer.

   ```bash
   curl -s http://127.0.0.1:8723/healthz
   ```

2. Run this command in the folder of the project. It creates a key, writes the settings to the `.env` file, and does not
   show the key. It also adds `.env` to `.gitignore` when git would publish the file:

   ```bash
   modeltap connect --model opencode/deepseek-v4.1-flash:low
   ```

3. If the command stops because the file already has Anthropic settings, ask the owner before you add `--replace`. The
   old lines stay in the file as comments.

4. Load the settings and send one short request. Do not use `source .env`, because the shell would run each command that
   someone put into the file:

   ```bash
   while IFS='=' read -r name value; do
     case "$name" in ANTHROPIC_BASE_URL | ANTHROPIC_API_KEY | MODELTAP_MODEL) export "$name=${value%$'\r'}" ;; esac
   done < .env
   printf 'x-api-key: %s' "$ANTHROPIC_API_KEY" | curl -s "$ANTHROPIC_BASE_URL/v1/messages" -H @- \
     -H "content-type: application/json" \
     -d "{\"model\": \"$MODELTAP_MODEL\", \"max_tokens\": 100, \"messages\": [{\"role\": \"user\", \"content\": \"Say OK\"}]}"
   ```

To see which projects use modeltap, run `modeltap projects`. To change the model of a connected project, run
`modeltap connect --model <model>` again.

In code, use an official Anthropic SDK. It reads `ANTHROPIC_BASE_URL` and `ANTHROPIC_API_KEY` from the environment. Read
the model from `MODELTAP_MODEL`, so that the owner can change the provider without a code change.

## Pick the endpoint

| Task | Endpoint | Format | Providers |
| --- | --- | --- | --- |
| Text, chat, tools, structured output, reading images | `POST /v1/messages` | Anthropic Messages | `claude`, `codex`, `agy`, `opencode` |
| Make an image | `POST /v1/images/generations` | OpenAI Images, returns `b64_json` | `codex`, `agy` |
| Typed answers with probabilities | `POST /v1/systemone` | TypeSafe | `jev` |
| List the models of the config | `GET /v1/models` | Anthropic Models | all except `jev` |

- A model name is `<provider>/<model>` or `<provider>/<model>:<effort>`. The levels are `low`, `medium`, `high`,
  `xhigh`, and `max`. Take the name from the model list or from the owner, and do not guess it.
- One project can use several models with the same key, for example one for text and one for images.
- modeltap keeps no session. A chat sends its full history with each request.
- Send a PDF as a `document` block with a base64 source. An image can also have a URL source.
- A file name in a prompt, such as `@notes.txt`, does not send the file. Put the content of the file in the prompt.
- modeltap accepts `max_tokens` and `temperature` but does not apply them. The response header `x-modeltap-ignored`
  names such fields. Ask for a short reply in the prompt.

## When a request fails

The error message says what is wrong.

| Status | Meaning | What to do |
| --- | --- | --- |
| 400 | The request has a field, model, or content that does not work here | Correct the request |
| 401 | The key is missing, wrong, or revoked | Check that the `.env` file is loaded |
| 403 | Agent mode or the calling address is not allowed | Ask the owner |
| 404 | modeltap does not know the model or the endpoint | Read the supported names in the message |
| 429 | The queue is full, or a plan limit is reached | Wait for the `retry-after` seconds, or tell the owner |
| 500 | The tool failed, or its sign-in ended | Show the message to the owner |
| 504 | The run took too long | Send a smaller request |
| 529 | The provider is overloaded, or modeltap stops | Try again later |

## Working code

[samples/](samples/README.md) has one small web page per provider, with no packages to install. `samples/modeltap.mjs`
holds the calls for text, images, and Jev, and you can copy it into a JavaScript project.
