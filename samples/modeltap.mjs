// The modeltap client. Text and images are the same for every provider: only the values of the .env file differ.

async function call(base, key, path, body) {
  let res;
  try {
    res = await fetch(base + path, {
      method: "POST",
      headers: { "content-type": "application/json", "x-api-key": key },
      body: JSON.stringify(body),
    });
  } catch {
    throw new Error(`modeltap does not answer at ${base}. Start it with "modeltap start".`);
  }
  const data = await res.json();
  if (!res.ok) throw new Error(data.error?.message ?? detail(data.detail) ?? `HTTP ${res.status}`);
  return { data, effort: res.headers.get("x-modeltap-effort") };
}

// Text: the Anthropic Messages API. modeltap keeps no session, so a chat sends its earlier turns each time.
// history: [{ role: "user", content }, { role: "assistant", content }, ...], oldest first.
export async function text(env, input, history = []) {
  const { data, effort } = await call(env.ANTHROPIC_BASE_URL, env.ANTHROPIC_API_KEY, "/v1/messages", {
    model: env.MODELTAP_MODEL,
    max_tokens: 4000,
    messages: [...history, { role: "user", content: input }],
  });
  const reply = data.content.filter((b) => b.type === "text").map((b) => b.text).join("");
  return { type: "text", text: reply, model: env.MODELTAP_MODEL, effort, usage: data.usage };
}

// Image: the OpenAI Images API.
export async function image(env, input) {
  const model = env.MODELTAP_IMAGE_MODEL || env.MODELTAP_MODEL;
  const { data, effort } = await call(env.ANTHROPIC_BASE_URL, env.ANTHROPIC_API_KEY, "/v1/images/generations", { model, prompt: input });
  const src = `data:image/${data.output_format};base64,${data.data[0].b64_json}`;
  return { type: "image", src, model, effort, usage: data.usage };
}

// Jev: one typed question about a text, in the format of the TypeSafe API. Jev writes no text.
//   noul    yes or no
//   choice  one of the options. An option is "name" or "name: description"
//   score   a level on a scale. The options are the levels, lowest first
export async function jev(env, input, { type, instructions, options = [] }) {
  const question = { type, instructions };
  if (type === "score") question.criteria = options;
  if (type === "choice") {
    question.criteria = Object.fromEntries(options.map((line) => {
      const [name, ...description] = line.split(":");
      return [name.trim(), description.join(":").trim() || null];
    }));
  }
  const { data } = await call(env.TYPESAFE_BASE_URL, env.TYPESAFE_API_KEY, "/v1/systemone", {
    model: env.TYPESAFE_DEFAULT_MODEL,
    state: input,
    questions: { answer: question }, // one request can hold many questions
  });
  return { type: "jev", answer: data.answers.answer, model: data.model, usage: data.usage };
}

// The error text of TypeSafe: a string, an object, or a list of wrong fields.
function detail(d) {
  if (d === undefined || typeof d === "string") return d;
  if (Array.isArray(d)) return d.map((e) => `${e.loc?.join(".")}: ${e.msg}`).join(". ");
  return d.message ?? JSON.stringify(d);
}
