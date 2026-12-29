const ProviderTools = (() => {
    const presets = {
        messages: {name:'Anthropic Messages',path:'/v1/messages',example:{max_tokens:256,messages:[{role:'user',content:'你好'}]}},
        chat: {name:'OpenAI Chat',path:'/v1/chat/completions',example:{messages:[{role:'user',content:'你好'}]}},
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

    async function refreshBalance(id){
        const selector=`[data-refresh-balance="${CSS.escape(id)}"]`;
        const button=document.querySelector(selector);
        if(button){button.disabled=true;button.textContent='查询中…'}
        let error='';
        try{await api('providers/'+encodeURIComponent(id)+'/balance/refresh',{})}
        catch(e){error=e.message}
        try{await loadProviders()}catch{error='无法读取余额，请稍后重试'}
        if(error){
            const current=document.querySelector(selector);
            if(current){
                current.disabled=false;current.textContent='刷新余额';
                if(!providers.find(p=>p.id===id)?.quota_error){
                    current.closest('.provider-item').querySelector('.balance-state').textContent=error;
                }
            }
        }
    }

    function balance(p){
        const d=p.deepseek,w=p.quota_interval||{},account=w.balance;
        const ts=typeof w.last_success_at==='number'?w.last_success_at:Date.parse(w.last_success_at);
        const money=(currency,amount)=>(currency==='CNY'?'¥':'$')+escapeHtml(amount);
        const threshold=money(d.currency,(d.threshold_cents/100).toFixed(2));
        // Drop sub-cent digits only for comparison. Do not round an amount up to the threshold.
        const below=amount=>Number(amount.replace(/(\.\d{2})\d+$/,'$1'))<d.threshold_cents/100;
        const rule=d.block_enabled?'低于 '+threshold+' 时尝试备用':'仅查看余额';
        let state='',amounts='',warn=false;
        if(!p.is_active)state='激活后查询余额';
        else if(p.quota_error||(account&&(!ts||Date.now()-ts>=120000))){
            state=(p.quota_error||'数据过期')+' · 暂停拦截';warn=true;
        }else if(!account)state='等待余额查询';
        else{
            const entry=account.balance_infos.find(v=>v.currency===d.currency);
            if(!entry){state='币种不匹配 · 暂停拦截';warn=true}
            else if(!account.is_available||below(entry.total_balance)){
                state=account.is_available?'低于最低余额':'账户无可用余额';
                if(d.block_enabled)state+=' · 暂停转发';
                warn=true;
            }else state='余额充足';
            amounts=account.balance_infos.map(v=>{
                const format=n=>money(v.currency,n);
                const breakdown=[v.topped_up_balance&&'充值 '+format(v.topped_up_balance),v.granted_balance&&'赠金 '+format(v.granted_balance)].filter(Boolean).join('　');
                return `<div class="balance-total">可用余额 <strong>${format(v.total_balance)}</strong> ${v.currency==='CNY'?'CNY':'USD'}</div>
                    <div class="quota-stamp">${breakdown}</div>`;
            }).join('');
        }
        const stamp=ts>0?' · '+new Date(ts).toLocaleTimeString('zh-CN',{hour12:false})+' 更新':'';
        return `<div class="balance-summary"><div class="balance-state${warn?' warn':''}">${escapeHtml(state)}</div>
            ${amounts}<div class="quota-stamp">${rule}${stamp}</div></div>`;
    }

    function templates(){
        const form=dialog('接入模板',`
            <label>客户端协议<select name="protocol"><option value="messages">Anthropic Messages</option>
                <option value="chat">OpenAI Chat</option><option value="responses">OpenAI Responses</option></select></label>
            <p class="preset-description"></p><pre></pre>
            <p>示例使用环境变量和模型别名。选择后会预填供应商的 API 格式，请自行填写实际桥接地址、模型和密钥。</p>
            <div class="insight-actions"><button type="button" class="btn-neutral" id="exportTemplates">导出供应商</button>
            <button type="button" class="btn-neutral" id="importTemplates">导入预览</button></div>
            <input hidden id="templateFile" type="file" accept=".json,application/json">
            <p>导出名称、格式、地址和模型。文件可能包含内网地址，分享前请检查。不会导出密钥、用量、兜底映射或登录状态。</p>`,'使用此模板',f=>{
            const selected=f.elements.protocol.value;
            const add=document.getElementById('addForm');
            add.reset();
            add.dataset.protocol=selected;
            add.elements.is_openai_format.value=String(selected!=='messages');
            add.elements.name.value=presets[selected].name;
            showAddModal();
        });
        const protocol=form.elements.protocol;
        protocol.onchange=()=>{
            const key=protocol.value,preset=presets[key];
            form.querySelector('.preset-description').textContent=key==='responses'?'需上游原生支持 Responses，保留 input 与工具调用结构。':'将按对应格式建立上游配置。';
            const auth=key==='messages'?'-H "x-api-key: $SWITCHAI_KEY" -H "anthropic-version: 2023-06-01"':'-H "Authorization: Bearer $SWITCHAI_KEY"';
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
            <span>${escapeHtml(t.name)} · ${presets[t.protocol].name}
            ${conflict?'<b class="warn">存在冲突</b>':''}<small>${escapeHtml(t.base_url)}</small>
            <small>${escapeHtml(t.model)}</small></span></label>`).join('')}`,'导入所选项',async f=>{
            const selected=[...f.querySelectorAll('input:checked:not(:disabled)')].map(el=>items[Number(el.value)].template);
            if(!selected.length)throw Error('请选择至少一个可导入的供应商');
            await api('provider-templates/import',{version:1,providers:selected});
            await loadProviders();
        });
        form.querySelector('[type=submit]').disabled=items.every(row=>row.conflict);
    }
    return {quota,balance,refreshBalance,templates};
})();
