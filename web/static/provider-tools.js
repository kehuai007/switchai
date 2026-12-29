const ProviderTools = (() => {
    const presets = {
        messages: {name:'Anthropic Messages',path:'/v1/messages',example:{max_tokens:256,messages:[{role:'user',content:'你好'}]}},
        chat: {name:'OpenAI Chat',path:'/v1/chat/completions',example:{messages:[{role:'user',content:'你好'}]}},
        gemini: {name:'Gemini 原生',path:'/v1/messages',example:{max_tokens:256,messages:[{role:'user',content:'你好'}]}},
        responses: {name:'OpenAI Responses',path:'/v1/responses',example:{input:'你好'}}
    };
    async function api(path,body,method){
        const res=await fetch('/api/'+path,{method:method||(body?'POST':'GET'),
            headers:body?{'Content-Type':'application/json'}:{},body:body?JSON.stringify(body):undefined});
        const data=await res.json().catch(()=>({}));
        if(!res.ok)throw Error(data.error||'操作失败，请稍后重试');
        return data;
    }
    function dialog(title,html,action,handler){
        const el=document.createElement('dialog');
        el.className='tool-dialog';
        el.innerHTML=`<form><h2>${title}</h2>${html}<p role="alert"></p>
            <footer><button type="button" class="btn-neutral cancel-tool">取消</button>
                <button type="submit" class="btn-primary">${action}</button></footer></form>`;
        document.body.append(el);
        const form=el.querySelector('form');
        form.querySelector('.cancel-tool').onclick=()=>el.close();
        el.onclose=()=>el.remove();
        el.oncancel=e=>{if(form.inert)e.preventDefault()};
        form.onsubmit=async e=>{
            e.preventDefault();
            const error=form.querySelector('[role=alert]');
            form.inert=true;
            try{await handler(form);el.close()}catch(e){error.textContent=e.message}
            finally{form.inert=false}
        };
        el.showModal();
        return form;
    }
    function quota(id){
        const p=providers.find(p=>p.id===id);
        if(!p)return;
        const d=p.deepseek||{};
        const form=dialog('余额与限额 · '+escapeHtml(p.name),`
            <label>查询方式<select name="mode">
                <option value="default">默认设置（自动识别 MiniMax）</option>
                <option value="deepseek">DeepSeek 账户余额</option>
                <option value="bridge">OpenRouter 兼容限额</option>
            </select></label>
            <p class="quota-default">MiniMax 自动查询套餐用量，其他供应商不查询。如需查看其他供应商的余额或限额，请选择它支持的查询方式。</p>
            <div class="balance-fields">
                <div class="balance-options">
                    <label>账户币种<select name="currency">
                        <option value="CNY">人民币（CNY）</option><option value="USD">美元（USD）</option>
                    </select></label>
                    <label>最低余额<input name="threshold" type="number" min="0" max="999999999.99" step="0.01" inputmode="decimal" required></label>
                </div>
                <label class="balance-toggle"><input type="checkbox" name="block">余额不足时自动尝试备用模型</label>
                <p class="balance-rule"></p>
            </div>
            <div class="bridge-fields">
                <label>同源查询路径<input name="path" maxlength="512" placeholder="/api/v1/key"></label>
                <p>适用于提供 OpenRouter 兼容查询接口的中转服务。每 10 秒查询一次，需返回 data.limit 和 data.limit_remaining。</p>
            </div>
            <div class="quota-explanation">
                <p class="bridge-preview"></p>
                <p>仅使用已激活供应商自己的 API Key，不跟随重定向。查询失败或数据过期时暂停拦截。</p>
            </div>`,'保存设置',async f=>{
            const ds=mode.value==='deepseek';
            const body=ds?{deepseek:{currency:currency.value,threshold_cents:Math.round(threshold.valueAsNumber*100),block_enabled:block.checked}}
                :{path:mode.value==='bridge'?path.value.trim():''};
            if(!body.path&&mode.value==='bridge')throw Error('请填写查询路径');
            await api('providers/'+encodeURIComponent(id)+'/quota-source',body,'PUT');
            await loadProviders();
            // Refresh outside the dialog. The saved settings do not depend on the upstream being online.
            if(ds&&p.is_active&&!d.currency)refreshBalance(id);
        });
        const {mode,path,threshold,currency,block}=form.elements;
        mode.value=d.currency?'deepseek':p.quota_path?'bridge':'default';
        path.value=p.quota_path||'/api/v1/key';
        currency.value=d.currency||'CNY';
        threshold.value=d.currency?(d.threshold_cents/100).toFixed(2):'5.00';
        block.checked=d.currency?d.block_enabled:true;
        function update(){
            const ds=mode.value==='deepseek';
            form.querySelector('.quota-default').hidden=mode.value!=='default';
            form.querySelector('.bridge-fields').hidden=mode.value!=='bridge';
            form.querySelector('.balance-fields').hidden=!ds;
            form.querySelector('.quota-explanation').hidden=mode.value==='default';
            threshold.disabled=!ds;
            form.querySelector('.balance-rule').textContent=block.checked
                ?'每分钟查询一次。可用余额低于最低余额或账户无可用余额时，跳过该供应商，按原顺序尝试备用模型。没有可用备用时，请求将失败。'
                :'每分钟查询一次。仅显示余额，不影响请求转发。';
            let origin='';
            try{origin=new URL(p.base_url).origin}catch{}
            form.querySelector('.bridge-preview').textContent='GET '+origin+(ds?'/user/balance':path.value);
        }
        mode.onchange=path.oninput=block.onchange=update;
        update();
    }

    const refreshing=new Set();
    async function refreshBalance(id){
        if(refreshing.has(id))return;
        refreshing.add(id);
        const buttons=()=>document.querySelectorAll(`[data-refresh-balance="${CSS.escape(id)}"]`);
        for(const b of buttons()){b.disabled=true;b.textContent='查询中…'}
        let error='';
        try{
            try{await api('providers/'+encodeURIComponent(id)+'/balance/refresh',{})}
            catch(e){error=e.message}
            try{await loadProviders()}catch{error='无法读取余额，请稍后重试'}
        }finally{
            refreshing.delete(id);
            for(const b of buttons()){
                b.disabled=false;b.textContent='刷新余额';
                if(error&&!providers.find(p=>p.id===id)?.quota_error){
                    const state=b.closest('.provider-item,.home-balance')?.querySelector('.balance-state');
                    if(state)state.textContent=error;
                }
            }
        }
    }

    // HTTP uses Unix milliseconds and WebSocket snapshots use Go timestamps.
    const balanceTTL=120000;
    const now=()=>Date.now()+serverTimeOffset;
    const millis=value=>typeof value==='number'?value:Date.parse(value)||0;
    const timeLabel=at=>new Date(at).toLocaleTimeString('zh-CN',{hour12:false});
    const money=(currency,amount)=>amount==null||amount===''?'—':(currency==='CNY'?'¥':'$')+escapeHtml(amount);
    function balanceView(p){
        const d=p.deepseek,w=p.quota_interval||{},account=w.balance;
        const ts=millis(w.last_success_at),last=Math.max(ts,millis(w.last_error_at),0);
        const seconds=w.refresh_seconds||60;
        const threshold=money(d.currency,(d.threshold_cents/100).toFixed(2));
        // Drop sub-cent digits only for comparison. Do not round an amount up to the threshold.
        const below=amount=>Number(amount.replace(/(\.\d{2})\d+$/,'$1'))<d.threshold_cents/100;
        const rule=d.block_enabled?'低于 '+threshold+' 时尝试备用':'仅查看余额';
        let state='',infos=[],warn=false;
        if(!p.is_active)state='激活后查询余额';
        else if(p.quota_error||(account&&(!ts||now()-ts>=balanceTTL))){
            state=(p.quota_error||'数据过期')+' · 暂停拦截';warn=true;
        }else if(!account)state='等待余额查询';
        else{
            infos=account.balance_infos;
            const entry=infos.find(v=>v.currency===d.currency);
            if(!entry){state='币种不匹配 · 暂停拦截';warn=true}
            else if(!account.is_available||below(entry.total_balance)){
                state=account.is_available?'低于最低余额':'账户无可用余额';
                if(d.block_enabled)state+=' · 暂停转发';
                warn=true;
            }else state='余额充足';
        }
        return {infos,state:escapeHtml(state),warn,rule,ts,last,seconds};
    }

    function balance(p){
        const {infos,state,warn,rule,ts}=balanceView(p);
        const amounts=infos.map(v=>{
            const format=n=>money(v.currency,n);
            const breakdown=[v.topped_up_balance&&'充值 '+format(v.topped_up_balance),v.granted_balance&&'赠金 '+format(v.granted_balance)].filter(Boolean).join('　');
            return `<div class="balance-total">可用余额 <strong>${format(v.total_balance)}</strong> ${escapeHtml(v.currency)}</div>
                <div class="quota-stamp">${breakdown}</div>`;
        }).join('');
        const stamp=ts>0?' · '+timeLabel(ts)+' 更新':'';
        return `<div class="balance-summary"><div class="balance-state${warn?' warn':''}">${state}</div>
            ${amounts}<div class="quota-stamp">${rule}${stamp}</div></div>`;
    }

    function homeBalance(p){
        const {infos,state,warn,rule,ts,last,seconds}=balanceView(p);
        const expiry=infos.length?ts+balanceTTL:0;
        const action=p.deepseek.block_enabled?'阈值 '+money(p.deepseek.currency,(p.deepseek.threshold_cents/100).toFixed(2)):rule;
        const amounts=(infos.length?infos:[{currency:p.deepseek.currency}]).map(v=>`
            <dl class="home-amounts">
                <div><dt>可用余额 · ${escapeHtml(v.currency)}</dt><dd class="available-balance">${money(v.currency,v.total_balance)}</dd></div>
                <div><dt>充值余额</dt><dd>${money(v.currency,v.topped_up_balance)}</dd></div>
                <div><dt>赠金余额</dt><dd>${money(v.currency,v.granted_balance)}</dd></div>
            </dl>`).join('');
        const latest=last>0?(p.quota_error?'查询失败 ':'上次更新 ')+timeLabel(last):'等待首次查询';
        const next=last>0?last+seconds*1000:0;
        return `<article class="home-balance card" data-balance-id="${escapeHtml(p.id)}">
            <div class="home-account">
                <svg width="22" height="22" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linejoin="round" aria-hidden="true">
                    <path d="M19 8V5H5a2 2 0 0 0 0 4h15a1 1 0 0 1 1 1v9a1 1 0 0 1-1 1H5a2 2 0 0 1-2-2V7"/><path d="M21 12h-4a2.5 2.5 0 0 0 0 5h4"/>
                </svg>
                <div><h2>${escapeHtml(p.name)}</h2>
                    <span class="balance-state${warn?' warn':''}">${state}</span> · <span class="home-rule">${action}</span></div>
            </div>
            <div class="home-totals">${amounts}</div>
            <div class="home-poll"><div>每 ${seconds} 秒查询<span data-next-query="${next}" data-expires="${expiry}"></span></div>
                <div>${latest}</div></div>
            <button type="button" class="btn-neutral" data-refresh-balance="${escapeHtml(p.id)}" onclick="ProviderTools.refreshBalance(this.dataset.refreshBalance)">刷新余额</button>
        </article>`;
    }

    // The server owns the poll. This timer only updates labels, even with multiple tabs.
    let timer,previousMarkup='';
    function tick(){
        if(document.hidden)return;
        const at=now();
        let expired=false;
        for(const el of document.querySelectorAll('#balanceOverview [data-next-query]')){
            const next=Number(el.dataset.nextQuery),expires=Number(el.dataset.expires);
            const left=Math.ceil((next-at)/1000);
            el.textContent=!next?'':left>0?' · 下次约 '+left+' 秒后':' · 等待更新';
            // A disconnected browser may not receive a snapshot at expiry.
            if(expires&&at>=expires){
                const id=el.closest('[data-balance-id]').dataset.balanceId;
                const provider=providers.find(p=>p.id===id);
                const card=document.querySelector(`.quota-stat[data-pid="${CSS.escape(id)}"]`);
                if(card&&provider?.deepseek?.currency)card.innerHTML=balance(provider);
                expired=true;
            }
        }
        if(expired)renderBalances();
    }
    function renderBalances(){
        const panel=document.getElementById('balanceOverview');
        const html=providers.filter(p=>p.is_active&&p.deepseek?.currency).map(homeBalance).join('');
        if(previousMarkup===html)return;
        previousMarkup=html;
        panel.hidden=!html;
        panel.innerHTML=html;
        clearInterval(timer);
        if(html){tick();timer=setInterval(tick,1000)}
    }

    function templates(){
        const form=dialog('接入模板',`
            <label>上游协议<select name="protocol"><option value="messages">Anthropic Messages</option>
                <option value="chat">OpenAI Chat</option><option value="responses">OpenAI Responses</option><option value="gemini">Gemini 原生</option></select></label>
            <p class="preset-description"></p><pre></pre>
            <p>示例使用环境变量和模型别名。选择后会预填供应商的 API 格式，请自行填写实际桥接地址、模型和密钥。</p>
            <div class="insight-actions"><button type="button" class="btn-neutral" id="exportTemplates">导出供应商</button>
            <button type="button" class="btn-neutral" id="importTemplates">导入预览</button></div>
            <input hidden id="templateFile" type="file" accept=".json,application/json">
            <p>导出名称、格式、地址和模型。文件可能包含内网地址，分享前请检查。不会导出密钥、用量、兜底映射或登录状态。</p>`,'使用此模板',f=>{
            const selected=f.elements.protocol.value;
            const add=document.getElementById('addForm');
            add.reset();
            add.elements.is_openai_format.value=selected;
            if(selected==='gemini')add.elements.base_url.value='https://generativelanguage.googleapis.com';
            add.elements.name.value=presets[selected].name;
            showAddModal();
        });
        const protocol=form.elements.protocol;
        protocol.onchange=()=>{
            const key=protocol.value,preset=presets[key];
            form.querySelector('.preset-description').textContent=key==='gemini'?'客户端使用 Messages，由网关转为 Gemini 原生协议。':'以下示例通过 SwitchAI 调用模型别名。';
            const auth=(key==='messages'||key==='gemini')?'-H "x-api-key: $SWITCHAI_KEY" -H "anthropic-version: 2023-06-01"':'-H "Authorization: Bearer $SWITCHAI_KEY"';
            form.querySelector('pre').textContent=`curl "$SWITCHAI_URL${preset.path}" \\\n  ${auth} \\\n  -H "Content-Type: application/json" \\\n  -d '${JSON.stringify({model:'模型别名',...preset.example})}'`;
        };
        protocol.onchange();
        const error=form.querySelector('[role=alert]');
        form.querySelector('#exportTemplates').onclick=async()=>{
            try{
                const json=await api('provider-templates');
                const a=document.createElement('a');
                a.href=URL.createObjectURL(new Blob([JSON.stringify(json,null,2)],{type:'application/json'}));
                a.download='switchai-providers.json';
                a.click();
                setTimeout(()=>URL.revokeObjectURL(a.href),1000);
            }catch(e){error.textContent=e.message}
        };
        const file=form.querySelector('#templateFile');
        form.querySelector('#importTemplates').onclick=()=>file.click();
        file.onchange=async()=>{
            const item=file.files[0];
            if(!item)return;
            file.value='';
            try{
                if(item.size>1048576)throw Error('文件不能超过 1 MiB');
                const parsed=JSON.parse(await item.text());
                const preview=await api('provider-templates/preview',parsed);
                if(!form.isConnected)return;
                form.closest('dialog').close();
                showPreview(preview.items);
            }catch(e){error.textContent=e instanceof SyntaxError?'文件不是有效 JSON':e.message}
        };
    }
    function showPreview(items){
        const form=dialog('导入预览',`<p>冲突项已跳过。新供应商默认停用且不含密钥，现有路由保持不变。</p>
            ${items.map(({template:t,conflict},i)=>`<label class="import-entry"><input type="checkbox" value="${i}" ${conflict?'disabled':'checked'}>
            <span>${escapeHtml(t.name)} · ${presets[t.protocol].name}${t.upstream_protocol?"":"（兼容模式）"}
            ${conflict?'<b class="warn">存在冲突</b>':''}<small>${escapeHtml(t.base_url)}</small>
            <small>${escapeHtml(t.model)}</small></span></label>`).join('')}`,'导入所选项',async f=>{
            const selected=[...f.querySelectorAll('input:checked:not(:disabled)')].map(el=>items[Number(el.value)].template);
            if(!selected.length)throw Error('请选择至少一个可导入的供应商');
            await api('provider-templates/import',{version:1,providers:selected});
            await loadProviders();
        });
        form.querySelector('[type=submit]').disabled=items.every(row=>row.conflict);
    }
    return {quota,balance,renderBalances,refreshBalance,templates};
})();
