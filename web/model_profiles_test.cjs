const {test} = require('node:test');
const assert = require('node:assert/strict');
const load = () => require('./static/model-profiles.js');

test('model summary preserves exact custom token counts and distinct modalities', () => {
    const {describe} = load();
    const description = describe({context_window:1048576, max_input_tokens:128000, max_output_tokens:32768,
        input_modalities:['text','image'], output_modalities:['audio']});
    assert.match(description, /输入.*文本.*图片/);
    assert.match(description, /输出.*音频/);
    assert.match(description, /1M/);
    assert.match(description, /128,000/);
    assert.match(description, /32K/);
    assert.equal(describe({}), '');
});

test('input and output need not sum to the window, but each maximum must fit', () => {
    const {validate} = load();
    assert.equal(validate({context_window:32768,max_input_tokens:32768,max_output_tokens:8192}), '');
    assert.equal(validate({max_input_tokens:200000}), '');
    for (const val of [-1,0,1.2,2147483648,NaN,Infinity]) assert.ok(validate({max_input_tokens:val}));
    assert.ok(validate({context_window:32768,max_output_tokens:65536}));
});

test('name suggestions use text by default and distinguish input from generated media', () => {
    const {suggest} = load();
    assert.deepEqual(suggest('MiniMax-M2.7'),{input_modalities:['text'],output_modalities:['text']});
    assert.deepEqual(suggest('qwen-vl-32k').input_modalities,['text','image']);
    assert.deepEqual(suggest('fc/claude-sonnet-5-5').output_modalities,['text']);
    assert.ok(suggest('FC/GPT-6.1-sol').input_modalities.includes('image'));
    assert.ok(suggest('gemini-4-neon').input_modalities.includes('video'));
    assert.ok(suggest('gemini-3-pro-image-preview').output_modalities.includes('image'));
    assert.ok(suggest('doubao-seedance-2-5-260628').output_modalities.includes('video'));
    assert.equal(suggest('text-embedding-3-small').no_tools,true);
    assert.equal(suggest('text-embedding-3-small').no_stream,true);
    assert.equal(suggest('vision-32k').context_window,32768);
    assert.equal(suggest('custom-1M').context_window,1048576);
    assert.equal(suggest('abc-20261230').context_window,undefined);
    assert.deepEqual(suggest('deepseek-v4-pro').input_modalities,['text']);
    assert.deepEqual(suggest('deepseek-flash').input_modalities,['text','image']);
    assert.deepEqual(suggest('local-alias',true).input_modalities,['text','image']);
});
test('explicit model settings and old switches are preserved by model, never by position', () => {
    const {initial} = load();
    const caps={models:{x:{input_modalities:['text'],max_output_tokens:80,no_stream:true}}};
    const current=initial('x',caps,true);
    assert.deepEqual(current,caps.models.x);
    current.input_modalities.push('image');
    assert.equal(caps.models.x.input_modalities.length,1);
    const legacy=initial('gpt-6-astra',{text_only:true,no_tools:true,no_stream:true},false);
    assert.deepEqual(legacy.input_modalities,['text']);
    assert.equal(legacy.no_tools,true);
    assert.equal(legacy.no_stream,true);
    assert.deepEqual(initial('__proto__',{},false).output_modalities,['text']);
});
