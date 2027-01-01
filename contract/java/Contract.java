// SDK contract suite for the official Anthropic Java SDK (FR-001.3, NFR-006.1).
// The Go test internal/contract runs it in Docker, through host.docker.internal.
// The fake CLI picks its fixture by the "case:" text.

import com.anthropic.client.AnthropicClient;
import com.anthropic.client.okhttp.AnthropicOkHttpClient;
import com.anthropic.core.JsonValue;
import com.anthropic.core.http.StreamResponse;
import com.anthropic.errors.AnthropicServiceException;
import com.anthropic.errors.NotFoundException;
import com.anthropic.errors.RateLimitException;
import com.anthropic.errors.UnauthorizedException;
import com.anthropic.helpers.MessageAccumulator;
import com.anthropic.models.messages.Base64ImageSource;
import com.anthropic.models.messages.ContentBlock;
import com.anthropic.models.messages.ContentBlockParam;
import com.anthropic.models.messages.ImageBlockParam;
import com.anthropic.models.messages.JsonOutputFormat;
import com.anthropic.models.messages.Message;
import com.anthropic.models.messages.MessageCountTokensParams;
import com.anthropic.models.messages.MessageCreateParams;
import com.anthropic.models.messages.OutputConfig;
import com.anthropic.models.messages.RawMessageStreamEvent;
import com.anthropic.models.messages.StopReason;
import com.anthropic.models.messages.TextBlockParam;
import com.anthropic.models.messages.Tool;
import com.anthropic.models.messages.ToolUseBlock;
import com.anthropic.models.messages.UserMessageParam;
import com.fasterxml.jackson.databind.ObjectMapper;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

public class Contract {
    // The model and the reply text of the "case:plain" fixture of the backend under test.
    static final String M = System.getenv().getOrDefault("MODELTAP_MODEL", "claude-haiku-5-5");
    static final String OK = System.getenv().getOrDefault("MODELTAP_TEXT", "OK");
    static final String PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
    static final Tool WEATHER = Tool.builder()
            .name("get_weather")
            .description("Current weather for a city.")
            .inputSchema(Tool.InputSchema.builder()
                    .properties(Tool.InputSchema.Properties.builder()
                            .putAdditionalProperty("city", JsonValue.from(Map.of("type", "string"))).build())
                    .addRequired("city").build())
            .build();
    static final AnthropicClient C = AnthropicOkHttpClient.fromEnv();

    interface Case {
        void run() throws Exception;
    }

    record Reply(String text, Message message) {}

    static MessageCreateParams.Builder params(long maxTokens, String text) {
        return MessageCreateParams.builder().model(M).maxTokens(maxTokens).addUserMessage(text);
    }

    static void check(boolean cond, Object msg) {
        if (!cond) {
            throw new IllegalStateException(String.valueOf(msg));
        }
    }

    static Reply stream(MessageCreateParams p) {
        MessageAccumulator acc = MessageAccumulator.create();
        StringBuilder text = new StringBuilder();
        try (StreamResponse<RawMessageStreamEvent> s = C.messages().createStreaming(p)) {
            s.stream().forEach(ev -> {
                acc.accumulate(ev);
                ev.contentBlockDelta().flatMap(d -> d.delta().text()).ifPresent(d -> text.append(d.text()));
            });
        }
        return new Reply(text.toString(), acc.message());
    }

    static List<ToolUseBlock> toolUses(Message m) {
        return m.content().stream().flatMap(b -> b.toolUse().stream()).toList();
    }

    static boolean isParis(ToolUseBlock b) {
        return b._input().equals(JsonValue.from(Map.of("city", "Paris")));
    }

    static boolean stopped(Message m, StopReason want) {
        return m.stopReason().filter(want::equals).isPresent();
    }

    static <E extends AnthropicServiceException> E expectError(Class<E> cls, int status, Case f) throws Exception {
        try {
            f.run();
        } catch (AnthropicServiceException e) {
            check(cls.isInstance(e) && e.statusCode() == status, e);
            return cls.cast(e);
        }
        throw new IllegalStateException("no " + cls.getSimpleName());
    }

    static void textReply() {
        Message r = C.messages().create(params(50, "case:plain Hi").build());
        check(r.content().get(0).asText().text().equals(OK) && stopped(r, StopReason.END_TURN) && r.usage().outputTokens() > 0, r);
    }

    static void streamReply() {
        Reply r = stream(params(50, "case:plain Hi").build());
        check(r.text().equals(OK) && r.message().content().get(0).asText().text().equals(OK) && stopped(r.message(), StopReason.END_TURN), r);
    }

    static void thinkingFirstStream() {
        Reply r = stream(params(50, "case:thinking Hi").build());
        check(!r.text().isEmpty() && r.message().content().stream().allMatch(ContentBlock::isText), r);
    }

    static void structuredOutput() throws Exception {
        JsonOutputFormat.Schema schema = JsonOutputFormat.Schema.builder()
                .putAdditionalProperty("type", JsonValue.from("object"))
                .putAdditionalProperty("properties", JsonValue.from(Map.of("answer", Map.of("type", "string"))))
                .putAdditionalProperty("required", JsonValue.from(List.of("answer")))
                .putAdditionalProperty("additionalProperties", JsonValue.from(false))
                .build();
        Message r = C.messages().create(params(100, "case:structured Answer")
                .outputConfig(OutputConfig.builder().format(JsonOutputFormat.builder().schema(schema).build()).build()).build());
        check(new ObjectMapper().readTree(r.content().get(0).asText().text()).isObject() && stopped(r, StopReason.END_TURN), r);
    }

    static void toolUse() {
        Message r = C.messages().create(params(200, "case:tool What is the weather in Paris?").addTool(WEATHER).build());
        List<ToolUseBlock> tu = toolUses(r);
        check(stopped(r, StopReason.TOOL_USE) && tu.size() == 1 && tu.get(0).name().equals("get_weather") && isParis(tu.get(0))
                && tu.get(0).id().startsWith("toolu_"), r);
    }

    static void toolUseStream() {
        Message r = stream(params(200, "case:tool What is the weather in Paris?").addTool(WEATHER).build()).message();
        List<ToolUseBlock> tu = toolUses(r);
        check(stopped(r, StopReason.TOOL_USE) && tu.size() == 1 && isParis(tu.get(0)), r);
    }

    static void imageInput() {
        List<ContentBlockParam> content = List.of(
                ContentBlockParam.ofImage(ImageBlockParam.builder()
                        .source(Base64ImageSource.builder().mediaType(Base64ImageSource.MediaType.IMAGE_PNG).data(PNG).build()).build()),
                ContentBlockParam.ofText(TextBlockParam.builder().text("case:media What is in the image?").build()));
        Message r = C.messages().create(MessageCreateParams.builder().model(M).maxTokens(100)
                .addMessage(UserMessageParam.builder().contentOfContentBlockParams(content).build()).build());
        check(!r.content().get(0).asText().text().isEmpty(), r);
    }

    static void modelsList() {
        List<String> ids = new ArrayList<>();
        C.models().list().autoPager().forEach(m -> ids.add(m.id()));
        check(ids.contains(M) && ids.contains("claude-sonnet-5-5"), ids);
        check(C.models().retrieve("haiku").id().equals("claude-haiku-5-5"), "alias lookup");
    }

    static void authError() throws Exception {
        AnthropicClient bad = AnthropicOkHttpClient.builder().fromEnv().apiKey("mt-not-a-key").build();
        expectError(UnauthorizedException.class, 401, () -> bad.messages().create(params(10, "case:plain Hi").build()));
    }

    static void notFound() throws Exception {
        NotFoundException e = expectError(NotFoundException.class, 404,
                () -> C.messages().create(params(10, "case:plain Hi").model("no-such-model").build()));
        check(e.body().toString().contains("not_found_error"), e.body());
    }

    static void unsupportedEndpoint() throws Exception {
        NotFoundException e = expectError(NotFoundException.class, 404,
                () -> C.messages().countTokens(MessageCountTokensParams.builder().model(M).addUserMessage("Hi").build()));
        check(String.valueOf(e.getMessage()).contains("Supported endpoints"), e);
    }

    static void planLimit() throws Exception {
        AnthropicClient once = C.withOptions(o -> o.maxRetries(0));
        RateLimitException e = expectError(RateLimitException.class, 429,
                () -> once.messages().create(params(10, "case:planlimit Hi").build()));
        check(!e.headers().values("retry-after").isEmpty(), "no retry-after header");
    }

    public static void main(String[] args) {
        Map<String, Case> cases = new LinkedHashMap<>();
        cases.put("text_reply", Contract::textReply);
        cases.put("stream_reply", Contract::streamReply);
        cases.put("thinking_first_stream", Contract::thinkingFirstStream);
        cases.put("structured_output", Contract::structuredOutput);
        cases.put("tool_use", Contract::toolUse);
        cases.put("tool_use_stream", Contract::toolUseStream);
        cases.put("image_input", Contract::imageInput);
        cases.put("models_list", Contract::modelsList);
        cases.put("auth_error", Contract::authError);
        cases.put("not_found", Contract::notFound);
        cases.put("unsupported_endpoint", Contract::unsupportedEndpoint);
        cases.put("plan_limit", Contract::planLimit);
        boolean failed = false;
        for (Map.Entry<String, Case> c : cases.entrySet()) {
            try {
                c.getValue().run();
                System.out.println("PASS " + c.getKey());
            } catch (Throwable e) { // report every case, then fail
                failed = true;
                String msg = e.toString();
                System.out.println("FAIL " + c.getKey() + " " + msg.substring(0, Math.min(300, msg.length())));
            }
        }
        System.out.println("anthropic-java " + AnthropicClient.class.getPackage().getImplementationVersion());
        System.exit(failed ? 1 : 0);
    }
}
