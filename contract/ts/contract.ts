// SDK contract suite for the official Anthropic TypeScript SDK (FR-001.3, NFR-006.1).
// The Go test internal/contract runs it with Node, which strips the types.
import Anthropic from "@anthropic-ai/sdk";

// The model and the reply text of the "case:plain" fixture of the backend under test.
const M = process.env.MODELTAP_MODEL ?? "claude-haiku-5-5";
const OK = process.env.MODELTAP_TEXT ?? "OK";
const PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
const WEATHER = {
  name: "get_weather",
  description: "Current weather for a city.",
  input_schema: { type: "object" as const, properties: { city: { type: "string" } }, required: ["city"] },
};
const c = new Anthropic();
const user = (text: string) => [{ role: "user" as const, content: text }];
function check(cond: unknown, msg: unknown): void {
  if (!cond) throw new Error(typeof msg === "string" ? msg : JSON.stringify(msg));
}
async function expectError(cls: any, status: number, f: () => Promise<unknown>): Promise<any> {
  try {
    await f();
  } catch (e: any) {
    check(e instanceof cls && e.status === status, `${e?.constructor?.name} ${e?.status} ${e?.message}`);
    return e;
  }
  throw new Error(`no ${cls.name}`);
}

const cases: Record<string, () => Promise<void>> = {
  async text_reply() {
    const r = await c.messages.create({ model: M, max_tokens: 50, messages: user("case:plain Hi") });
    const b = r.content[0];
    check(r.type === "message" && b.type === "text" && b.text === OK && r.stop_reason === "end_turn" && r.usage.output_tokens > 0, r);
  },
  async stream_reply() {
    const s = c.messages.stream({ model: M, max_tokens: 50, messages: user("case:plain Hi") });
    let text = "";
    s.on("text", (t) => (text += t));
    const final = await s.finalMessage();
    check(text === OK && final.content[0].type === "text" && final.stop_reason === "end_turn", final);
  },
  async thinking_first_stream() {
    const final = await c.messages.stream({ model: M, max_tokens: 50, messages: user("case:thinking Hi") }).finalMessage();
    check(final.content.length > 0 && final.content.every((b) => b.type === "text"), final.content);
  },
  async structured_output() {
    const schema = { type: "object", properties: { answer: { type: "string" } }, required: ["answer"], additionalProperties: false };
    const r = await c.messages.create({
      model: M, max_tokens: 100, messages: user("case:structured Answer"),
      output_config: { format: { type: "json_schema", schema } },
    } as any);
    const b = r.content[0];
    check(b.type === "text" && typeof JSON.parse(b.text) === "object" && r.stop_reason === "end_turn", r.content);
  },
  async tool_use() {
    const r = await c.messages.create({ model: M, max_tokens: 200, tools: [WEATHER], messages: user("case:tool What is the weather in Paris?") });
    const tu = r.content.filter((b) => b.type === "tool_use") as any[];
    check(r.stop_reason === "tool_use" && tu.length === 1 && tu[0].name === "get_weather" && tu[0].input.city === "Paris" && tu[0].id.startsWith("toolu_"), r.content);
  },
  async tool_use_stream() {
    const final = await c.messages.stream({ model: M, max_tokens: 200, tools: [WEATHER], messages: user("case:tool What is the weather in Paris?") }).finalMessage();
    const tu = final.content.filter((b) => b.type === "tool_use") as any[];
    check(final.stop_reason === "tool_use" && tu.length === 1 && tu[0].input.city === "Paris", final.content);
  },
  async image_input() {
    const r = await c.messages.create({
      model: M, max_tokens: 100,
      messages: [{ role: "user", content: [
        { type: "image", source: { type: "base64", media_type: "image/png", data: PNG } },
        { type: "text", text: "case:media What is in the image?" },
      ] }],
    });
    check(r.content[0]?.type === "text", r.content);
  },
  async models_list() {
    const ids: string[] = [];
    for await (const m of c.models.list()) ids.push(m.id);
    check(ids.includes(M) && ids.includes("claude-sonnet-5-5"), ids);
    check((await c.models.retrieve("haiku")).id === "claude-haiku-5-5", "alias lookup");
  },
  async auth_error() {
    const bad = new Anthropic({ apiKey: "mt-not-a-key" });
    await expectError(Anthropic.AuthenticationError, 401, () => bad.messages.create({ model: M, max_tokens: 10, messages: user("case:plain Hi") }));
  },
  async not_found() {
    const e = await expectError(Anthropic.NotFoundError, 404, () => c.messages.create({ model: "no-such-model", max_tokens: 10, messages: user("case:plain Hi") }));
    check(e.error?.error?.type === "not_found_error", e.error);
  },
  async unsupported_endpoint() {
    const e = await expectError(Anthropic.NotFoundError, 404, () => c.messages.countTokens({ model: M, messages: user("Hi") }));
    check(String(e.message).includes("Supported endpoints"), e.message);
  },
  async plan_limit() {
    const e = await expectError(Anthropic.RateLimitError, 429, () =>
      c.messages.create({ model: M, max_tokens: 10, messages: user("case:planlimit Hi") }, { maxRetries: 0 }));
    check(e.headers?.get?.("retry-after"), "retry-after");
  },
};

let failed = 0;
for (const [name, f] of Object.entries(cases)) {
  try {
    await f();
    console.log("PASS", name);
  } catch (e: any) {
    failed++;
    console.log("FAIL", name, String(e?.message ?? e).slice(0, 300));
  }
}
const { readFileSync } = await import("node:fs");
const pkgURL = new URL("./node_modules/@anthropic-ai/sdk/package.json", import.meta.url);
console.log("@anthropic-ai/sdk", JSON.parse(readFileSync(pkgURL, "utf8")).version);
process.exit(failed ? 1 : 0);
