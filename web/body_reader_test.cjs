// Run with node --test web/body_reader_test.cjs. No browser or live data required.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { decode } = require('./static/body-reader.js');

const json = value => JSON.stringify(value);
const sse = (...events) => events.map(e => 'data: ' + json(e) + '\r\n\r\n').join('');
const choice = (delta, index = 0, finish_reason = null) => ({ choices: [{ index, delta, finish_reason }] });

test('Anthropic system, images, tool use and results stay in order', () => {
    const body = {
        system: [{ type: 'text', text: 'instructions' }], tools: [{ name: 'lookup' }],
        messages: [
            { role: 'user', content: [{ type: 'text', text: 'hi' }, { type: 'image', source: { type: 'url', url: 'https://example.invalid' } }] },
            { role: 'assistant', content: [{ type: 'tool_use', id: 'a', name: 'lookup', input: { x: 1 } }] },
            { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'a', content: 'result' }] },
        ],
    };
    const { messages, tools } = decode(json(body), true);
    assert.deepEqual(messages.map(m => m.role), ['system', 'user', 'assistant', 'tool']);
    assert.equal(messages[1].parts[1].kind, 'image');
    assert.equal(messages[2].parts[0].name, tools[0].name);
    assert.equal(messages[3].parts[0].value, 'result');
});

test('OpenAI choices keep reasoning separate and concatenate fragmented tool arguments by index', () => {
    const call = (index, name, args) => ({ index, function: { name, arguments: args } });
    const stream = sse(
        choice({ reasoning_content: 'thinking' }), choice({ content: '你' }), choice({ content: 'other' }, 1),
        choice({ content: '好' }), choice({ tool_calls: [call(0, 'foo', '{"p":'), call(1, 'bar', '{}')] }),
        choice({ tool_calls: [call(0, '', '2}')] }, 0, 'tool_calls')
    ) + 'data: [DONE]\n\n';
    const { messages, streamCount, warning } = decode(stream);
    assert.equal(streamCount, 6);
    assert.equal(warning, '');
    assert.deepEqual(messages[0].parts.map(p => p.kind), ['thinking', 'text', 'call', 'call']);
    assert.equal(messages[0].parts[1].value, '你好');
    assert.equal(messages[0].parts[2].value, '{"p":2}');
    assert.equal(messages[1].parts[0].value, 'other');
});

test('Anthropic SSE merges content and tool inputs without leaking signatures into the answer', () => {
    const delta = (index, delta) => ({ type: 'content_block_delta', index, delta });
    const stream = ': ping\n\nevent: message_start\n' + sse(
        { type: 'message_start', message: { role: 'assistant' } },
        delta(0, { type: 'thinking_delta', thinking: 'plan' }),
        delta(0, { type: 'signature_delta', signature: 'signature' }),
        delta(1, { type: 'text_delta', text: 'Hi ' }), delta(1, { type: 'text_delta', text: 'there' }),
        { type: 'content_block_start', index: 2, content_block: { type: 'tool_use', name: 'read', input: {} } },
        delta(2, { type: 'input_json_delta', partial_json: '{"id":1}' }), { type: 'message_stop' });
    const result = decode(stream);
    assert.deepEqual(result.messages[0].parts.map(p => p.value), ['plan', 'Hi there', '{"id":1}']);
    assert.equal(result.warning, '');
});

test('Responses API handles input, output and completed snapshots without duplicate deltas', () => {
    const output = [{ type: 'message', role: 'assistant', content: [{ type: 'output_text', text: 'done' }] }];
    assert.equal(decode(json({ instructions: 'help', input: 'hello' }), true).messages[1].parts[0].value, 'hello');
    assert.equal(decode(json({ output })).messages[0].parts[0].value, 'done');
    const stream = sse({ type: 'response.output_text.delta', delta: 'done' },
        { type: 'response.completed', response: { output } });
    assert.deepEqual(decode(stream).messages[0].parts.map(p => p.value), ['done']);
});

test('errors, incomplete streams, empty logs, plain text and unfamiliar JSON remain readable', () => {
    assert.equal(decode(json({ error: { message: 'bad' } })).messages[0].role, 'error');
    assert.ok(decode(sse(choice({content: 'half'})) + 'data: {"broken"').warning);
    assert.ok(decode('[body omitted: exceeds history limit]').warning);
    assert.equal(decode('').messages.length, 0);
    assert.equal(decode('plain text').messages[0].parts[0].value, 'plain text');
    assert.deepEqual(decode('{"unusual":42}').json, {unusual: 42});
});

test('tool-only messages do not repeat a raw message object before the call', () => {
    const result = decode(json({ choices: [{ message: {
        role: 'assistant', tool_calls: [{ function: { name: 'list', arguments: '{}' } }],
    }, finish_reason: 'tool_calls' }] }));
    assert.deepEqual(result.messages[0].parts, [{ kind: 'call', name: 'list', value: '{}' }]);
    assert.equal(result.finish, 'tool_calls');
});

test('multiple unindexed tool calls and error events remain distinct', () => {
    const calls = ['read','count'].map(name => ({ function: { name, arguments: '{}' } }));
    const result = decode(sse(choice({tool_calls:calls}), { type: 'error', error: { message: 'overloaded' } }));
    assert.deepEqual(result.messages[0].parts.map(p => p.name), ['read','count']);
    assert.equal(result.messages[1].role, 'error');
});

test('a complete Responses snapshot also includes output items not sent as deltas', () => {
    const events = sse({type: 'response.output_text.delta', delta:'ok'},
        {type:'response.completed', response: {output: [
            {type:'message',role:'assistant',content:[{type:'output_text',text:'ok'}]},
            {type:'function_call',name:'fetch',arguments:'{}'}
        ]}});
    assert.deepEqual(decode(events).messages.flatMap(m => m.parts.map(p => p.kind)), ['text', 'call']);
});

const { promptText, requestInfo } = require('./static/body-reader.js');

test('agent markup is readable in prose and preserved in code, raw responses and literal examples', () => {
    const hint = '<total_tokens>14564221 tokens left</total_tokens>';
    assert.equal(promptText(hint, 'system'), '剩余 Token 14,564,221');
    assert.equal(promptText('<total_tokens>\n 123 tokens left \n</total_tokens>', 'system'), '剩余 Token 123');
    assert.equal(promptText('<system-reminder>\n注意事项\n</system-reminder>', 'user'), '系统提醒\n注意事项');
    assert.equal(promptText('文字\n' + hint + '\n后续', 'system'), '文字\n剩余 Token 14,564,221\n后续');
    const code = '```xml\n' + hint + '\n```\n`' + hint + '`\n<div>text</div>';
    assert.equal(promptText(code, 'system'), code);
    assert.equal(promptText(hint, 'assistant'), hint);
    assert.equal(promptText('举例 ' + hint, 'user'), '举例 ' + hint);
    assert.equal(promptText('2 < 5 && 4 > 3', 'system'), '2 < 5 && 4 > 3');
});

test('client detection uses supplied products and distinguishes protocol and SDK versions', () => {
    const client = headers => requestInfo(headers).client;
    assert.equal(client({ 'UsEr-AgEnT': ['claude-cli/2.1.42 (external, cli)'], 'Anthropic-Version':'2023-06-01' }), 'Claude Code CLI 2.1.42');
    assert.equal(client({ 'User-Agent': 'codex_cli_rs/0.75.0-alpha.2 (Linux; x86_64)' }), 'Codex CLI 0.75.0-alpha.2');
    assert.equal(client({ 'user-agent': ['codex_vscode/0.91.0 (Windows NT 10.0)'] }), 'Codex VS Code 0.91.0');
    assert.equal(client({ 'User-Agent':'Codex/1.2.3' }), 'Codex 1.2.3');
    assert.equal(client({ 'User-Agent':'Go-http-client/1.1', Originator:'codex_cli_rs', Version:['0.88.1'] }), 'Codex CLI 0.88.1');
    assert.equal(client({ 'X-Claude-Code-Version': '2.1.9' }), 'Claude Code 2.1.9');
    assert.equal(client({ 'Anthropic-Version':'2023-06-01', 'X-Stainless-Package-Version':'0.60.0' }), '');
    assert.equal(client({ 'User-Agent':'claude-cli', 'Anthropic-Version':'2023-06-01', 'Version':'2.0.1' }), 'Claude Code CLI');
    assert.equal(client({ 'User-Agent':'not-codex/3.4.5', 'Version':'2.0.1' }), '');
    assert.equal(client(null), '');
});

test('legacy and multi-value header rows exclude credentials and keep safe values', () => {
    const info = requestInfo({
        'Authorization':'dummy', 'X-api-KEY':'dummy', 'Cookie':'dummy', 'X-Private':'dummy',
        'User-Agent':['Claude-Code/1.5.1'], 'Content-Type':'application/json', 'Accept':['application/json','text/event-stream'],
        'Version':'dummy', 'X-Codex-Session-Id': 'dummy',
    });
    assert.equal(info.client, 'Claude Code 1.5.1');
    assert.equal(info.rows.length, 3);
    assert.deepEqual(info.rows.find(([key])=>key==='Accept'), ['Accept','application/json, text/event-stream']);
    assert.ok(!JSON.stringify(info).includes('dummy'));
});

test('history list, header summary and export share the client identity', () => {
    const headers = { 'User-Agent': 'MiniMaxCode' };
    assert.equal(requestInfo(headers, { client: 'MiniMaxCode', client_version: '' }).client, 'MiniMaxCode');
    assert.equal(requestInfo(headers, { client: 'Codex CLI', client_version: '0.99.0' }).client, 'Codex CLI 0.99.0');
});

test('Codex custom calls show their namespace, raw input and tool images', () => {
    const call = { type: 'custom_tool_call', name: 'exec', namespace: 'functions', call_id: 'a', input: 'text("ok")' };
    const image = { type:'input_image', image_url:'https://example.invalid/test.png' };
    const result = decode(json({ input: [
        { type:'additional_tools', role:'developer', tools:[{type:'custom', name:'edit'}] }, call,
        { type:'custom_tool_call_output', call_id:'a', output:[image] }
    ] }), true);
    assert.equal(result.tools[0].name, 'edit');
    assert.deepEqual(result.messages.map(m => m.role), ['assistant','tool']);
    assert.deepEqual(result.messages[0].parts[0], { kind:'call', name:'functions.exec', value:call.input });
    assert.deepEqual(result.messages[1].parts[0], { kind:'result', name:'a', value:[image] });
    const stream = decode(sse(
        { type:'response.output_item.added', output_index:0, item:{...call, input:''} },
        { type:'response.custom_tool_call_input.delta', output_index:0, delta:call.input },
        { type:'response.custom_tool_call_input.done', output_index:0, input:call.input }
    ));
    assert.deepEqual(stream.messages[0].parts, result.messages[0].parts);
});
