// SDK contract suite for the official Anthropic C# SDK (FR-001.3, NFR-006.1).
// The Go test internal/contract runs it in Docker, through host.docker.internal.
// The fake CLI picks its fixture by the "case:" text.
using System.Net;
using System.Text;
using System.Text.Json;
using Anthropic;
using Anthropic.Exceptions;
using Anthropic.Models.Messages;

const string Png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";

// The model and the reply text of the "case:plain" fixture of the backend under test.
string model = Environment.GetEnvironmentVariable("MODELTAP_MODEL") ?? "claude-haiku-5-5";
string ok = Environment.GetEnvironmentVariable("MODELTAP_TEXT") ?? "OK";
AnthropicClient client = new();
Tool weather = new()
{
    Name = "get_weather",
    Description = "Current weather for a city.",
    InputSchema = new()
    {
        Properties = new Dictionary<string, JsonElement> { ["city"] = Json(new { type = "string" }) },
        Required = ["city"],
    },
};

static JsonElement Json(object value) => JsonSerializer.SerializeToElement(value);

static void Check(bool cond, object msg)
{
    if (!cond) throw new InvalidOperationException(msg.ToString());
}

static string TextOf(ContentBlock b) => b.TryPickText(out var t) ? t.Text : "";

static bool IsParis(ToolUseBlock b) => b.Input.Count == 1 && b.Input["city"].GetString() == "Paris";

static List<ToolUseBlock> ToolUses(Message m)
{
    List<ToolUseBlock> found = [];
    foreach (var b in m.Content)
        if (b.TryPickToolUse(out var tu)) found.Add(tu);
    return found;
}

static async Task<T> ExpectError<T>(HttpStatusCode status, Func<Task> run) where T : AnthropicApiException
{
    try
    {
        await run();
    }
    catch (AnthropicApiException e)
    {
        Check(e is T && e.StatusCode == status, e);
        return (T)e;
    }
    throw new InvalidOperationException("no " + typeof(T).Name);
}

MessageCreateParams Params(long maxTokens, string text) => new()
{
    Model = model,
    MaxTokens = maxTokens,
    Messages = [new UserMessageParam(text)],
};

// Reads a streamed reply into the text of the deltas and the final message.
async Task<(string Text, Message Final)> Stream(MessageCreateParams p)
{
    StringBuilder text = new();
    async IAsyncEnumerable<RawMessageStreamEvent> Events()
    {
        await foreach (var ev in client.Messages.CreateStreaming(p))
        {
            if (ev.TryPickContentBlockDelta(out var d) && d.Delta.TryPickText(out var t)) text.Append(t.Text);
            yield return ev;
        }
    }
    var final = await Events().Aggregate();
    return (text.ToString(), final);
}

(string Name, Func<Task> Run)[] cases =
[
    ("text_reply", async () =>
    {
        var r = await client.Messages.Create(Params(50, "case:plain Hi"));
        Check(TextOf(r.Content[0]) == ok && r.StopReason == StopReason.EndTurn && r.Usage.OutputTokens > 0, r);
    }),
    ("stream_reply", async () =>
    {
        var (text, final) = await Stream(Params(50, "case:plain Hi"));
        Check(text == ok && TextOf(final.Content[0]) == ok && final.StopReason == StopReason.EndTurn, final);
    }),
    ("thinking_first_stream", async () =>
    {
        var (text, final) = await Stream(Params(50, "case:thinking Hi"));
        Check(text != "" && final.Content.All(b => b.TryPickText(out _)), final);
    }),
    ("structured_output", async () =>
    {
        var schema = new Dictionary<string, JsonElement>
        {
            ["type"] = Json("object"),
            ["properties"] = Json(new { answer = new { type = "string" } }),
            ["required"] = Json(new[] { "answer" }),
            ["additionalProperties"] = Json(false),
        };
        var r = await client.Messages.Create(Params(100, "case:structured Answer") with
        {
            OutputConfig = new() { Format = new JsonOutputFormat { Schema = schema } },
        });
        using var doc = JsonDocument.Parse(TextOf(r.Content[0]));
        Check(doc.RootElement.ValueKind == JsonValueKind.Object && r.StopReason == StopReason.EndTurn, r);
    }),
    ("tool_use", async () =>
    {
        var r = await client.Messages.Create(Params(200, "case:tool What is the weather in Paris?") with { Tools = [weather] });
        var tu = ToolUses(r);
        Check(r.StopReason == StopReason.ToolUse && tu.Count == 1 && tu[0].Name == "get_weather" && IsParis(tu[0]) && tu[0].ID.StartsWith("toolu_"), r);
    }),
    ("tool_use_stream", async () =>
    {
        var (_, final) = await Stream(Params(200, "case:tool What is the weather in Paris?") with { Tools = [weather] });
        var tu = ToolUses(final);
        Check(final.StopReason == StopReason.ToolUse && tu.Count == 1 && IsParis(tu[0]), final);
    }),
    ("image_input", async () =>
    {
        List<ContentBlockParam> content =
        [
            new ImageBlockParam(new Base64ImageSource { MediaType = MediaType.ImagePng, Data = Png }),
            new TextBlockParam("case:media What is in the image?"),
        ];
        var r = await client.Messages.Create(Params(100, "") with { Messages = [new UserMessageParam(content)] });
        Check(TextOf(r.Content[0]) != "", r);
    }),
    ("models_list", async () =>
    {
        List<string> ids = [];
        var page = await client.Models.List();
        ids.AddRange(page.Items.Select(m => m.ID));
        while (page.HasNext())
        {
            page = await page.Next();
            ids.AddRange(page.Items.Select(m => m.ID));
        }
        Check(ids.Contains(model) && ids.Contains("claude-sonnet-5-5"), string.Join(" ", ids));
        Check((await client.Models.Retrieve("haiku")).ID == "claude-haiku-5-5", "alias lookup");
    }),
    ("auth_error", async () =>
    {
        AnthropicClient bad = new() { ApiKey = "mt-not-a-key" };
        await ExpectError<AnthropicUnauthorizedException>(HttpStatusCode.Unauthorized, () => bad.Messages.Create(Params(10, "case:plain Hi")));
    }),
    ("not_found", async () =>
    {
        var e = await ExpectError<AnthropicNotFoundException>(HttpStatusCode.NotFound,
            () => client.Messages.Create(Params(10, "case:plain Hi") with { Model = "no-such-model" }));
        Check(e.ResponseBody.Contains("not_found_error"), e.ResponseBody);
    }),
    ("unsupported_endpoint", async () =>
    {
        var e = await ExpectError<AnthropicNotFoundException>(HttpStatusCode.NotFound,
            () => client.Messages.CountTokens(new MessageCountTokensParams { Model = model, Messages = [new UserMessageParam("Hi")] }));
        Check(e.Message.Contains("Supported endpoints"), e.Message);
    }),
    ("plan_limit", async () =>
    {
        await ExpectError<AnthropicRateLimitException>(HttpStatusCode.TooManyRequests,
            () => client.WithOptions(o => o with { MaxRetries = 0 }).Messages.Create(Params(10, "case:planlimit Hi")));
    }),
];

var failed = false;
foreach (var (name, run) in cases)
{
    try
    {
        await run();
        Console.WriteLine($"PASS {name}");
    }
    catch (Exception e) // report every case, then fail
    {
        failed = true;
        var msg = $"{e.GetType().Name} {e.Message}".ReplaceLineEndings(" ");
        Console.WriteLine($"FAIL {name} {msg[..Math.Min(300, msg.Length)]}");
    }
}
Console.WriteLine($"Anthropic {typeof(AnthropicClient).Assembly.GetName().Version}");
return failed ? 1 : 0;
