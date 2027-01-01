// Starts one web page per provider. Usage: node start.mjs [claude] [codex] [agy] [opencode] [jev]
import { createServer } from "node:http";
import { existsSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { parseEnv } from "node:util";
import * as modeltap from "./modeltap.mjs";

const PROVIDERS = ["claude", "codex", "agy", "opencode", "jev"];
const TEXT_ENV = ["ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "MODELTAP_MODEL"];
const JEV_ENV = ["TYPESAFE_BASE_URL", "TYPESAFE_API_KEY", "TYPESAFE_DEFAULT_MODEL"];
const MAX_BODY = 1_000_000;
const file = (path) => fileURLToPath(new URL(path, import.meta.url));

const wanted = process.argv.slice(2);
const unknown = wanted.filter((p) => !PROVIDERS.includes(p));
if (unknown.length) {
  console.error(`Unknown provider: ${unknown.join(", ")}. Use ${PROVIDERS.join(", ")}.`);
  process.exit(2);
}

function loadEnv(provider) {
  const path = file(`${provider}/.env`);
  if (!existsSync(path)) return { error: `no ${provider}/.env. README.md has the commands that make it` };
  const env = parseEnv(readFileSync(path, "utf8"));
  const names = provider === "jev" ? JEV_ENV : TEXT_ENV;
  const missing = [...names, "PORT"].filter((k) => !env[k]);
  if (missing.length) return { error: `${provider}/.env has no ${missing.join(", ")}` };
  return { env: { ...env, [names[0]]: env[names[0]].replace(/\/$/, "") } };
}

async function readJSON(req) {
  req.setEncoding("utf8"); // a character can arrive in two parts
  let body = "";
  for await (const chunk of req) {
    body += chunk;
    if (body.length > MAX_BODY) throw new Error("The input is too long.");
  }
  return JSON.parse(body);
}

// The earlier turns of a chat: user, assistant, user, assistant, and so on.
const isHistory = (turns) => Array.isArray(turns) && turns.length % 2 === 0 &&
  turns.every((t, i) => t?.role === (i % 2 ? "assistant" : "user") && typeof t.content === "string" && t.content.trim());

function serve(provider, env) {
  // The key stays in this process. The page gets only these values.
  const isJev = provider === "jev";
  const settings = isJev
    ? { provider, model: env.TYPESAFE_DEFAULT_MODEL }
    : { provider, model: env.MODELTAP_MODEL, imageModel: env.MODELTAP_IMAGE_MODEL || env.MODELTAP_MODEL };
  const page = isJev ? "public/jev.html" : "public/index.html";
  const origin = `http://127.0.0.1:${env.PORT}`;
  const hosts = [`127.0.0.1:${env.PORT}`, `localhost:${env.PORT}`];

  const server = createServer(async (req, res) => {
    const json = (status, value) => {
      res.writeHead(status, { "content-type": "application/json", "cache-control": "no-store" });
      res.end(JSON.stringify(value));
    };
    // Another web page must not be able to use the key through this server.
    const from = req.headers.origin;
    if (!hosts.includes(req.headers.host) || (from && !hosts.includes(from.replace("http://", "")))) {
      return json(403, { error: "This page answers only its own address." });
    }
    if (req.method === "GET" && req.url === "/") {
      res.writeHead(200, { "content-type": "text/html; charset=utf-8", "cache-control": "no-store" });
      return res.end(readFileSync(file(page)));
    }
    if (req.method === "GET" && req.url === "/style.css") {
      res.writeHead(200, { "content-type": "text/css; charset=utf-8", "cache-control": "no-store" });
      return res.end(readFileSync(file("public/style.css")));
    }
    if (req.method === "GET" && req.url === "/settings") return json(200, settings);
    if (req.method === "POST" && req.url === "/generate") {
      const start = Date.now();
      try {
        const { input, output, question, history = [] } = await readJSON(req);
        if (typeof input !== "string" || !input.trim()) return json(400, { error: "Write an input first." });
        if (isJev) {
          if (!question?.instructions?.trim()) return json(400, { error: "Write a question first." });
          return json(200, { ...(await modeltap.jev(env, input, question)), ms: Date.now() - start });
        }
        if (output !== "text" && output !== "image") return json(400, { error: "The output must be text or image." });
        if (!isHistory(history)) return json(400, { error: "The history must have user and assistant turns with text." });
        const result = await modeltap[output](env, input, history);
        return json(200, { ...result, ms: Date.now() - start });
      } catch (err) {
        return json(502, { error: err.message, ms: Date.now() - start });
      }
    }
    json(404, { error: "Not found." });
  });
  server.on("error", (err) => {
    console.error(`${provider}: ${err.code === "EADDRINUSE" ? `port ${env.PORT} is in use. Change PORT in ${provider}/.env` : err.message}`);
    process.exitCode = 1;
  });
  server.listen(Number(env.PORT), "127.0.0.1", () => console.log(`${provider.padEnd(9)} ${origin}  ${settings.model}`));
}

for (const provider of wanted.length ? wanted : PROVIDERS) {
  const { env, error } = loadEnv(provider);
  if (error) {
    console.error(`${provider}: ${error}`);
    process.exitCode = 1;
  } else {
    serve(provider, env);
  }
}
