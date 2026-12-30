// Builds configuration from the browser origin and an alias only. Never put
// a server key, provider URL, user profile or session into clipboard text.
const ClientAccess = (() => {
    const names = {
        true: 'OpenAI · 兼容模式', false: 'Anthropic · 兼容模式',
        chat: 'OpenAI Chat', messages: 'Anthropic Messages', responses: 'OpenAI Responses', gemini: 'Gemini 原生'
    };
    const hints = {
        false: '使用 Bearer 鉴权。Chat 和 Codex Responses 请求自动转为 /v1/messages。',
        true: '按原规则转发。Codex 走 /v1/responses，其他客户端走 /v1/chat/completions。',
        chat: '固定使用 /v1/chat/completions。支持 Claude Code 和 Codex 转换。',
        messages: '固定使用 /v1/messages，使用 x-api-key。支持 Codex 转换和 Claude 计数。',
        responses: '固定使用 /v1/responses。支持 Codex 直连和 Claude Code 转换。',
        gemini: '接收 Claude Messages，转到 Gemini 原生接口。地址可填 Google API 根路径或自定义桥接。'
    };
    function selection(p) {
        return p.upstream_protocol || String(!!p.is_openai_format);
    }
    function format(p) {
        return names[selection(p)];
    }
    function settings(form, includeProfiles = false) {
        const mode = form.elements.is_openai_format.value;
        const caps = includeProfiles ? {models:ModelProfiles.read(form)} : {};
        return {is_openai_format: ['true','responses','chat'].includes(mode),
            upstream_protocol: ['true','false'].includes(mode) ? '' : mode, capabilities: caps};
    }
    function fill(form, provider) {
        const sel = form.elements.is_openai_format;
        if (provider) {
            sel.value = selection(provider);
        }
        form.querySelector('.protocol-note').textContent = hints[sel.value];
    }

    function snippet(client, origin, alias, disableSearch = false) {
        const base = new URL(origin).origin;
        if (client === 'claude') {
            return JSON.stringify({env: {ANTHROPIC_BASE_URL: base, ANTHROPIC_MODEL: alias}}, null, 2);
        }
        return [
            'model_provider = "switchai"',
            'model = ' + JSON.stringify(alias),
            ...(disableSearch ? ['web_search = "disabled"'] : []),
            '',
            '[model_providers.switchai]',
            'name = "SwitchAI"',
            'base_url = ' + JSON.stringify(base + '/v1'),
            'wire_api = "responses"',
            'env_key = "SWITCHAI_KEY"'
        ].join('\n');
    }

    function show() {
        const dialog = document.createElement('dialog');
        dialog.className = 'tool-dialog client-access';
        dialog.setAttribute('aria-label', '客户端接入');
        dialog.innerHTML = `<form method="dialog">
            <div class="access-title"><h2>客户端接入</h2><button value="close" class="btn-neutral" aria-label="关闭">×</button></div>
            <div class="access-tabs"><button type="button" aria-pressed="true" data-client="claude">Claude Code</button>
                <button type="button" aria-pressed="false" data-client="codex">Codex</button></div>
            <div class="access-fields">
                <label>服务器密钥<select name="account"></select></label>
                <label>模型别名<select name="model"></select></label>
            </div>
            <div class="access-status" aria-live="polite"></div>
            <div class="access-config">
                <div class="access-title"><strong></strong><button type="button" class="btn-neutral copy-config">复制配置</button></div>
                <label class="balance-toggle" hidden><input type="checkbox" name="disableSearch">为 Chat / Messages 转换关闭 Codex 内置搜索</label>
                <pre tabindex="0"></pre><p></p>
            </div>
            <details><summary>通过 CC Switch 接入</summary><p class="access-cc"></p></details>
            <p>这里只读取已有映射和请求记录，不发起模型请求，也不会修改本机配置。复制内容不含密钥。</p>
        </form>`;
        const $ = sel => dialog.querySelector(sel);
        const account = $('[name=account]'), model = $('[name=model]'), status = $('.access-status');
        const preview = $('pre'), copy = $('.copy-config'), search = $('[name=disableSearch]');
        const keys = serverKeys.map((key,i) => ({
            id:key.id, aliases:(key.mappings || []).map(m=>m.user_model),
            name:(i+1)+' · '+(key.remark || '密钥 '+(i+1)) + (key.is_enabled?'':'（已停用）')
        }));
        for (const k of keys) account.add(new Option(k.name,k.id));
        const initial = keys.find(k=>k.aliases.length && serverKeys.find(s=>s.id===k.id)?.is_enabled);
        if (initial) account.value = initial.id;
        let client='claude', serial=0;
        function refreshSnippet() {
            preview.textContent=snippet(client,location.origin,model.value,client==='codex' && search.checked);
            copy.textContent='复制配置';
        }
        search.onchange=refreshSnippet;
        function note(text,warn=false) {
            const p = document.createElement('p');
            p.textContent = text;
            if (warn) p.className='warn';
            status.append(p);
        }
        function render(data) {
            status.replaceChildren();
            const active = data.enabled && data.routes[0]?.active;
            const title = document.createElement('strong');
            title.textContent = data.path;
            status.append(title);
            if (!active) note('密钥或主供应商已停用，当前无法调用。',true);
            data.routes.forEach((r,i) => {
                const row = document.createElement('div');
                row.className='access-route';
                const label = document.createElement('b');
                label.textContent=i?'备用 '+i:'主用';
                const target = document.createElement('span');
                target.textContent=[r.provider || '未配置', r.model, names[r.protocol]].filter(Boolean).join(' · ');
                const hint = document.createElement('small');
                const tags = [!r.active && '已停用',!r.compatible && '协议不兼容',r.text_only && '仅文本',
                    (r.skip_images || r.no_image) && '含图跳过',r.no_tools && '无工具',r.no_stream && '非流式'].filter(Boolean);
                hint.textContent=tags.join(' · ') || (r.protocol===(client==='claude'?'messages':'responses')?'原生':'转换');
                if (tags.length) hint.className='warn';
                const summary = ModelProfiles.describe(r.capabilities);
                if (summary) {
                    const details = document.createElement('span');
                    details.className = 'profile-summary';
                    details.textContent = summary;
                    target.append(details);
                }
                row.append(label,target,hint);
                status.append(row);
            });
            if (active && !data.routes.some(r=>r.active && r.compatible && !r.text_only && !r.skip_images && !r.no_image)) {
                note('没有可接收图片的候选目标，请检查协议和兜底设置。',true);
            }
            search.parentElement.hidden=client!=='codex' || !data.routes.some(r=>r.active && r.compatible && r.protocol!=='responses');
            search.checked=!search.parentElement.hidden;
            refreshSnippet();
            copy.disabled=false;
            const last=data.last;
            note(last ? '最近调用 · '+[last.client,last.version && 'v'+last.version,new Date(last.time).toLocaleString(),'HTTP '+last.status,last.provider].filter(Boolean).join(' · ')
                :'此别名最近 100 条请求中未识别到该客户端。');
            if (data.fallback) note('最近成功切换 · '+data.fallback.provider+' / '+data.fallback.model+' · '+data.fallback.switches+' 次');
            note('按保存的协议和限制预览，实际转发还会检查余额、冷却状态和请求内容。');
        }
        async function update() {
            const seq=++serial, claude=client==='claude';
            dialog.querySelectorAll('[data-client]').forEach(b=>b.setAttribute('aria-pressed',String(b.dataset.client===client)));
            $('.access-config').hidden=!model.value;
            $('details').hidden=!model.value;
            status.replaceChildren();
            if (!model.value) {
                note(keys.length?'此密钥还没有模型映射，请先编辑密钥并添加别名。':'请先添加服务器密钥和模型映射。',true);
                return;
            }
            $('.access-config strong').textContent=claude?'~/.claude/settings.json':'~/.codex/config.toml';
            copy.disabled=true;
            search.parentElement.hidden=true;
            search.checked=false;
            refreshSnippet();
            $('.access-config p').textContent=claude?'合并到现有 env，另将 ANTHROPIC_AUTH_TOKEN 环境变量设为所选服务器密钥。'
                :'合并到现有配置，另将 SWITCHAI_KEY 环境变量设为所选服务器密钥。内置工具和远端会话引用需要原生 Responses 上游。';
            $('.access-cc').textContent='在 CC Switch 选择 '+(claude?'Claude Code':'Codex')+'，添加自定义直连供应商。地址填写 '
                +location.origin+(claude?'':'/v1')+'，协议选 '+(claude?'Anthropic Messages':'OpenAI Responses')+'，模型填 '+model.value+'，手动填入所选服务器密钥。由 SwitchAI 负责兜底，避免两边同时重试。';
            note('正在读取映射…');
            try {
                const params = new URLSearchParams({client,model:model.value});
                const res=await fetch('/api/server-keys/'+encodeURIComponent(account.value)+'/client-preview?'+params,{cache:'no-store'});
                const data=await res.json();
                if(!res.ok) throw Error(data.error || '读取失败');
                if(seq===serial) render(data);
            } catch(err) {
                if(seq===serial){status.replaceChildren();note(err.message,true)}
            }
        }
        account.onchange=()=>{
            model.replaceChildren();
            for (const alias of keys.find(k=>k.id===account.value)?.aliases || []) model.add(new Option(alias,alias));
            update();
        };
        model.onchange=update;
        dialog.querySelectorAll('[data-client]').forEach(btn=>btn.onclick=()=>{client=btn.dataset.client;update()});
        copy.onclick=async()=>{
            try {await navigator.clipboard.writeText(preview.textContent);copy.textContent='已复制'}
            catch {
                const sel=window.getSelection();
                sel.selectAllChildren(preview);
                copy.textContent='已选中，请手动复制';
            }
        };
        dialog.onclose=()=>{serial++;dialog.remove()};
        document.body.append(dialog);
        dialog.showModal();
        account.onchange();
    }
    return {settings,format,fill,show,snippet};
})();
if (typeof module !== 'undefined') module.exports=ClientAccess;
