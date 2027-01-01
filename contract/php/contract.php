<?php
// SDK contract suite for the official Anthropic PHP SDK (FR-001.3, NFR-006.1).
// The Go test internal/contract runs it in Docker, through host.docker.internal.

require __DIR__.'/vendor/autoload.php';

use Anthropic\Client;
use Anthropic\Core\Exceptions\AuthenticationException;
use Anthropic\Core\Exceptions\NotFoundException;
use Anthropic\Core\Exceptions\RateLimitException;
use Anthropic\Messages\InputJSONDelta;
use Anthropic\Messages\RawContentBlockDeltaEvent;
use Anthropic\Messages\RawContentBlockStartEvent;
use Anthropic\Messages\RawMessageDeltaEvent;
use Anthropic\Messages\TextDelta;

// The model and the reply text of the "case:plain" fixture of the backend under test.
define('M', getenv('MODELTAP_MODEL') ?: 'claude-haiku-5-5');
define('OK', getenv('MODELTAP_TEXT') !== false ? getenv('MODELTAP_TEXT') : 'OK');
const PNG = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==';
$weather = [
    'name' => 'get_weather',
    'description' => 'Current weather for a city.',
    'input_schema' => ['type' => 'object', 'properties' => ['city' => ['type' => 'string']], 'required' => ['city']],
];
$c = new Client(baseUrl: getenv('ANTHROPIC_BASE_URL'));

function user(string $t): array { return [['role' => 'user', 'content' => $t]]; }
function check(bool $cond, mixed $msg): void { if (!$cond) { throw new RuntimeException(is_string($msg) ? $msg : json_encode($msg)); } }
function sv(mixed $v): ?string { return $v instanceof BackedEnum ? (string) $v->value : $v; }
function expectError(string $cls, int $status, callable $f): Throwable {
    try { $f(); } catch (Throwable $e) {
        check($e instanceof $cls && ($e->status ?? 0) === $status, get_class($e).' '.($e->status ?? '').' '.$e->getMessage());
        return $e;
    }
    throw new RuntimeException("no $cls");
}
/** Reads a stream into text, tool inputs, and the stop reason. */
function readStream(iterable $stream): array {
    $text = ''; $json = []; $types = []; $stop = null;
    foreach ($stream as $ev) {
        if ($ev instanceof RawContentBlockStartEvent) { $types[] = sv($ev->contentBlock->type); }
        if ($ev instanceof RawContentBlockDeltaEvent && $ev->delta instanceof TextDelta) { $text .= $ev->delta->text; }
        if ($ev instanceof RawContentBlockDeltaEvent && $ev->delta instanceof InputJSONDelta) { $json[$ev->index] = ($json[$ev->index] ?? '').$ev->delta->partialJSON; }
        if ($ev instanceof RawMessageDeltaEvent) { $stop = sv($ev->delta->stopReason); }
    }
    return [$text, $json, $types, $stop];
}

$cases = [
    'text_reply' => function () use ($c) {
        $r = $c->messages->create(maxTokens: 50, messages: user('case:plain Hi'), model: M);
        check($r->content[0]->text === OK && sv($r->stopReason) === 'end_turn' && $r->usage->outputTokens > 0, $r->toProperties());
    },
    'stream_reply' => function () use ($c) {
        [$text, , , $stop] = readStream($c->messages->createStream(maxTokens: 50, messages: user('case:plain Hi'), model: M));
        check($text === OK && $stop === 'end_turn', [$text, $stop]);
    },
    'thinking_first_stream' => function () use ($c) {
        [$text, , $types] = readStream($c->messages->createStream(maxTokens: 50, messages: user('case:thinking Hi'), model: M));
        check($text !== '' && array_unique($types) === ['text'], [$text, $types]);
    },
    'structured_output' => function () use ($c) {
        $schema = ['type' => 'object', 'properties' => ['answer' => ['type' => 'string']], 'required' => ['answer'], 'additionalProperties' => false];
        $r = $c->messages->create(maxTokens: 100, messages: user('case:structured Answer'), model: M,
            outputConfig: ['format' => ['type' => 'json_schema', 'schema' => $schema]]);
        check(is_array(json_decode($r->content[0]->text, true)) && sv($r->stopReason) === 'end_turn', $r->toProperties());
    },
    'tool_use' => function () use ($c, $weather) {
        $r = $c->messages->create(maxTokens: 200, messages: user('case:tool What is the weather in Paris?'), model: M, tools: [$weather]);
        $tu = array_values(array_filter($r->content, fn ($b) => sv($b->type) === 'tool_use'));
        check(sv($r->stopReason) === 'tool_use' && count($tu) === 1 && $tu[0]->name === 'get_weather' && $tu[0]->input === ['city' => 'Paris'] && str_starts_with($tu[0]->id, 'toolu_'), $r->toProperties());
    },
    'tool_use_stream' => function () use ($c, $weather) {
        [, $json, , $stop] = readStream($c->messages->createStream(maxTokens: 200, messages: user('case:tool What is the weather in Paris?'), model: M, tools: [$weather]));
        check($stop === 'tool_use' && count($json) === 1 && json_decode(array_values($json)[0], true) === ['city' => 'Paris'], [$json, $stop]);
    },
    'image_input' => function () use ($c) {
        $r = $c->messages->create(maxTokens: 100, model: M, messages: [['role' => 'user', 'content' => [
            ['type' => 'image', 'source' => ['type' => 'base64', 'media_type' => 'image/png', 'data' => PNG]],
            ['type' => 'text', 'text' => 'case:media What is in the image?'],
        ]]]);
        check(sv($r->content[0]->type) === 'text' && $r->content[0]->text !== '', $r->toProperties());
    },
    'models_list' => function () use ($c) {
        $ids = array_map(fn ($m) => $m->id, $c->models->list()->getItems());
        check(in_array(M, $ids, true) && in_array('claude-sonnet-5-5', $ids, true), $ids);
        check($c->models->retrieve('haiku')->id === 'claude-haiku-5-5', 'alias lookup');
    },
    'auth_error' => function () {
        $bad = new Client(apiKey: 'mt-not-a-key', baseUrl: getenv('ANTHROPIC_BASE_URL'));
        expectError(AuthenticationException::class, 401, fn () => $bad->messages->create(maxTokens: 10, messages: user('case:plain Hi'), model: M));
    },
    'not_found' => function () use ($c) {
        expectError(NotFoundException::class, 404, fn () => $c->messages->create(maxTokens: 10, messages: user('case:plain Hi'), model: 'no-such-model'));
    },
    'unsupported_endpoint' => function () use ($c) {
        $e = expectError(NotFoundException::class, 404, fn () => $c->messages->countTokens(messages: user('Hi'), model: M));
        check(str_contains($e->getMessage(), 'Supported endpoints'), $e->getMessage());
    },
    'plan_limit' => function () use ($c) {
        expectError(RateLimitException::class, 429, fn () => $c->messages->create(maxTokens: 10, messages: user('case:planlimit Hi'), model: M,
            requestOptions: ['maxRetries' => 0]));
    },
];

$failed = 0;
foreach ($cases as $name => $f) {
    try { $f(); echo "PASS $name\n"; }
    catch (Throwable $e) { $failed++; echo "FAIL $name ".get_class($e).' '.substr($e->getMessage(), 0, 300)."\n"; }
}
echo 'anthropic-ai/sdk '.Anthropic\VERSION."\n";
exit($failed ? 1 : 0);
