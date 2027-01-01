# SDK contract suite for the official Anthropic Ruby SDK (FR-001.3, NFR-006.1).
# The Go test internal/contract runs it in Docker, through host.docker.internal.
# The fake CLI picks its fixture by the "case:" text.
require "json"
require "anthropic"

# The model and the reply text of the "case:plain" fixture of the backend under test.
M = ENV.fetch("MODELTAP_MODEL", "claude-haiku-5-5")
OK = ENV.fetch("MODELTAP_TEXT", "OK")
PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
WEATHER = {
  name: "get_weather",
  description: "Current weather for a city.",
  input_schema: {type: "object", properties: {city: {type: "string"}}, required: ["city"]}
}
C = Anthropic::Client.new

def user(text) = [{role: "user", content: text}]

def check(cond, msg)
  raise "#{msg}" unless cond
end

def expect_error(cls, status)
  yield
rescue cls => e
  check(e.status == status, e.message)
  e
else
  raise "no #{cls}"
end

def paris?(input) = JSON.parse(JSON.generate(input)) == {"city" => "Paris"}

CASES = {
  text_reply: lambda {
    r = C.messages.create(model: M, max_tokens: 50, messages: user("case:plain Hi"))
    check(r.type == :message && r.role == :assistant && r.content[0].type == :text && r.content[0].text == OK, r)
    check(r.stop_reason == :end_turn && r.usage.output_tokens > 0, r)
  },
  stream_reply: lambda {
    s = C.messages.stream(model: M, max_tokens: 50, messages: user("case:plain Hi"))
    text = s.text.to_a.join
    final = s.accumulated_message
    check(text == OK && final.content[0].text == OK && final.stop_reason == :end_turn, [text, final])
  },
  thinking_first_stream: lambda {
    s = C.messages.stream(model: M, max_tokens: 50, messages: user("case:thinking Hi"))
    text = s.text.to_a.join
    final = s.accumulated_message
    check(!text.empty? && final.content.all? { |b| b.type == :text }, final)
  },
  structured_output: lambda {
    schema = {type: "object", properties: {answer: {type: "string"}}, required: ["answer"], additionalProperties: false}
    r = C.messages.create(model: M, max_tokens: 100, messages: user("case:structured Answer"),
                          output_config: {format: {type: "json_schema", schema: schema}})
    check(JSON.parse(r.content[0].text).is_a?(Hash) && r.stop_reason == :end_turn, r)
  },
  tool_use: lambda {
    r = C.messages.create(model: M, max_tokens: 200, tools: [WEATHER], messages: user("case:tool What is the weather in Paris?"))
    tu = r.content.select { |b| b.type == :tool_use }
    check(r.stop_reason == :tool_use && tu.length == 1 && tu[0].name == "get_weather" && paris?(tu[0].input), r)
    check(tu[0].id.start_with?("toolu_"), tu[0].id)
  },
  tool_use_stream: lambda {
    final = C.messages.stream(model: M, max_tokens: 200, tools: [WEATHER],
                              messages: user("case:tool What is the weather in Paris?")).accumulated_message
    tu = final.content.select { |b| b.type == :tool_use }
    check(final.stop_reason == :tool_use && tu.length == 1 && paris?(tu[0].input), final)
  },
  image_input: lambda {
    content = [{type: "image", source: {type: "base64", media_type: "image/png", data: PNG}},
               {type: "text", text: "case:media What is in the image?"}]
    r = C.messages.create(model: M, max_tokens: 100, messages: [{role: "user", content: content}])
    check(r.content[0].type == :text && !r.content[0].text.empty?, r)
  },
  models_list: lambda {
    ids = []
    C.models.list.auto_paging_each { |m| ids << m.id }
    check(ids.include?(M) && ids.include?("claude-sonnet-5-5"), ids)
    check(C.models.retrieve("haiku").id == "claude-haiku-5-5", "alias lookup")
  },
  auth_error: lambda {
    bad = Anthropic::Client.new(api_key: "mt-not-a-key")
    expect_error(Anthropic::Errors::AuthenticationError, 401) do
      bad.messages.create(model: M, max_tokens: 10, messages: user("case:plain Hi"))
    end
  },
  not_found: lambda {
    e = expect_error(Anthropic::Errors::NotFoundError, 404) do
      C.messages.create(model: "no-such-model", max_tokens: 10, messages: user("case:plain Hi"))
    end
    check(e.body.dig(:error, :type) == "not_found_error", e.body)
  },
  unsupported_endpoint: lambda {
    e = expect_error(Anthropic::Errors::NotFoundError, 404) { C.messages.count_tokens(model: M, messages: user("Hi")) }
    check(e.message.include?("Supported endpoints"), e.message)
  },
  plan_limit: lambda {
    e = expect_error(Anthropic::Errors::RateLimitError, 429) do
      C.messages.create(model: M, max_tokens: 10, messages: user("case:planlimit Hi"), request_options: {max_retries: 0})
    end
    check(e.headers["retry-after"], "no retry-after header")
  }
}

failed = false
CASES.each do |name, run|
  run.call
  puts "PASS #{name}"
rescue StandardError => e # report every case, then fail
  failed = true
  puts "FAIL #{name} #{e.class} #{e.message[0, 300]}"
end
puts "anthropic #{Anthropic::VERSION}"
exit(failed ? 1 : 0)
