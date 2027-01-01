# modeltap samples

One small web page per modeltap provider: `claude`, `codex`, `agy`, and `opencode`. Write an input, choose text or
image, and click Submit. The page shows the response.

Each of these pages has two modes:

- **Simple** (default): one input, one response. The model does not remember the last input.
- **Chat**: the model remembers the earlier messages. modeltap keeps no session, so the page sends the whole chat with
  each message, and a long chat uses more tokens. The chat is text only. It ends when you reload the page or click
  New chat.

These four pages run the same code. Only the `.env` file of the provider folder differs.

The fifth page is for `jev`. Jev writes no text. It answers a typed question about your text with probabilities, so
its page has a question in place of the output choice, and no chat.

## Start

You need Node.js 20.12 or later and a running modeltap. There is nothing to install.

Run these commands in this folder.

1. Create a key and the `.env` file of each provider that you want. This does not show the key, and only you can read
   the file:

   ```bash
   umask 077
   modeltap keys create example-claude --model claude/sonnet:medium --env >> claude/.env
   echo "PORT=4101" >> claude/.env
   ```

   The table below has the port of each provider, and `<provider>/.env.example` has the command and all settings.

   For Jev, use the model name `jev`. The new key is a modeltap key, not your TypeSafe key:

   ```bash
   umask 077
   modeltap keys create example-jev --model jev --env >> jev/.env
   echo "PORT=4105" >> jev/.env
   ```

2. Start all pages, or only one:

   ```bash
   npm start
   npm run claude
   ```

| Provider | Settings | Page |
| --- | --- | --- |
| `claude` | `claude/.env` | http://127.0.0.1:4101 |
| `codex` | `codex/.env` | http://127.0.0.1:4102 |
| `agy` | `agy/.env` | http://127.0.0.1:4103 |
| `opencode` | `opencode/.env` | http://127.0.0.1:4104 |
| `jev` | `jev/.env` | http://127.0.0.1:4105 |

## Settings

| Variable | What it does |
| --- | --- |
| `ANTHROPIC_BASE_URL` | Address of modeltap |
| `ANTHROPIC_API_KEY` | modeltap key of this client |
| `MODELTAP_MODEL` | `<provider>/<model>` or `<provider>/<model>:<effort>` for text |
| `MODELTAP_IMAGE_MODEL` | The same for images. Empty: `MODELTAP_MODEL` |
| `PORT` | Port of the page |
| `TYPESAFE_BASE_URL`, `TYPESAFE_API_KEY`, `TYPESAFE_DEFAULT_MODEL` | Only for `jev`: the address of modeltap, the modeltap key, and the model |

While a page runs, every program and every user of this computer can send requests to its port, and these requests use
your plan. The page answers only its own address, so another web page cannot use it. Stop the pages with Ctrl+C when
you do not need them.

git ignores the `.env` files, because they hold keys. Start the pages again after a change. Images work on `agy` and
`codex`. The other providers answer with an error, because their models make no images.

## Files

- `modeltap.mjs`: the three modeltap calls, for text, for images, and for Jev questions
- `start.mjs`: the web server. It keeps the key, so the browser never gets it
- `public/index.html`: the page for text and images
- `public/jev.html`: the page for Jev
- `public/style.css`: the styles of both pages
