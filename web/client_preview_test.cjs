const {test}=require('node:test');
const assert=require('node:assert/strict');
const {decode}=require('./static/body-reader.js');

test('Gemini history preserves mixed images, tool replies and candidate order',()=>{
 const req=decode(JSON.stringify({systemInstruction:{parts:[{text:'intro'}]},contents:[
 {role:'user',parts:[{text:'photo'},{inlineData:{mimeType:'image/png',data:'AQID'}},{fileData:{fileUri:'https://image.invalid/photo.png'}}]},
 {role:'model',parts:[{functionCall:{name:'inspect',args:{a:1}}}]},
 {role:'user',parts:[{functionResponse:{name:'inspect',response:{output:'done'},parts:[{inlineData:{mimeType:'image/png',data:'AQID'}}]}}]}
 ],tools:[{functionDeclarations:[{name:'inspect'}]}]}),true);
 assert.deepEqual(req.messages.map(m=>m.role),['system','user','assistant','tool']);
 assert.deepEqual(req.messages[1].parts.map(p=>p.kind),['text','image','image']);
 assert.equal(req.messages[2].parts[0].name,'inspect');
 assert.equal(req.messages[3].parts[1].kind,'image');
 assert.equal(req.tools[0].name,'inspect');
 const reply=decode(JSON.stringify({candidates:[{content:{parts:[{text:'ok',thoughtSignature:'not-for-display'}]},finishReason:'STOP'}]}));
 assert.equal(reply.messages[0].parts[0].value,'ok');
 assert.equal(reply.finish,'STOP');
});

test('Claude and Codex preview uses gateway origin, alias and environment authentication only',()=>{
 const {snippet}=require('./static/client-access.js');
 const model='a"b\\test';
 const base='http://localhost:7777/';
 const claude=JSON.parse(snippet('claude',base,model));
 assert.equal(claude.env.ANTHROPIC_BASE_URL,'http://localhost:7777');
 assert.equal(claude.env.ANTHROPIC_MODEL,model);
 assert(!claude.env.ANTHROPIC_AUTH_TOKEN);
 const codex=snippet('codex',base,model);
 assert(codex.includes('model = "a\\"b\\\\test"'));
 assert(codex.includes('base_url = "http://localhost:7777/v1"'));
 assert(codex.includes('env_key = "SWITCHAI_KEY"'));
 assert(codex.includes('wire_api = "responses"'));
});

test('Only an explicitly chosen Codex bridge profile disables hosted search',()=>{
 const {snippet}=require('./static/client-access.js');
 const url='http://localhost:7777';
 assert(!snippet('codex',url,'gpt').includes('web_search'));
 assert(snippet('codex',url,'gpt',true).includes('\nweb_search = "disabled"\n'));
});
