const Insights = (() => {
    const panel = document.getElementById('insightReport');
    const esc = value => String(value ?? '').replace(/[&<>"']/g, ch =>
        ({'&':'&amp;', '<':'&lt;', '>':'&gt;', '"':'&quot;', "'":'&#39;'}[ch]));
    const number = n => Number(n).toLocaleString('zh-CN', {maximumFractionDigits: 2});
    const ratio = (n, total) => total ? number(n * 100 / total) + '%' : '—';
    const money = n => n === 0 ? '0' : n < 1e-8 ? '<0.00000001' : n.toLocaleString('zh-CN', {maximumFractionDigits: 8});
    const rate = (n, total) => total ? `<b>${ratio(n,total)}</b><small>${number(n)} / ${number(total)}</small>` : '—';
    const latency = m => m.samples ? `${number(m.p50_ms)} / ${number(m.p95_ms)} ms` : '—';
    const speed = m => m.speed_samples ? number(m.tps) + ' Token/s' : '—';
    const cards = items => `<div class="insight-cards">${items.map(([title, value, sub]) =>
        `<div><small>${title}</small><strong>${value}</strong><small>${sub}</small></div>`).join('')}</div>`;
    const table = (headers, rows, empty) => rows.length ? `<table class="insight-table"><thead><tr>${headers.map(h => `<th>${h}</th>`).join('')}</tr></thead>
        <tbody>${rows.map(row => `<tr>${row.map((cell, i) => `<td data-label="${headers[i]}">${cell}</td>`).join('')}</tr>`).join('')}</tbody></table>`
        : `<p class="insight-empty">${empty}</p>`;
    const section = (title, content, buttons='') => `<section class="card"><div class="section-head"><h2>${title}</h2>${buttons}</div>${content}</section>`;
    const button = (action, label, cls='btn-neutral') => `<button type="button" class="${cls}" data-action="${action}">${label}</button>`;
    let sequence = 0, selectedDay = '', measure = 'tokens';
    let providers = [], report, currentView, currentRange;
    const providerName = id => providers.find(p => p.id === id)?.name || '已移除的供应商';
    async function request(url, data, method) {
        const res = await fetch('/api/' + url, {
            method: method || (data ? 'POST' : 'GET'),
            headers: data ? {'Content-Type':'application/json'} : {},
            body: data ? JSON.stringify(data) : undefined
        });
        if (!res.ok) throw Error((await res.json().catch(() => ({}))).error || '请求失败，请稍后重试');
        return res.status === 204 || res.status === 201 ? null : res.json();
    }
    function performanceView() {
        const s = report.summary;
        return cards([
            ['用户最终成功率', ratio(s.successes, s.requests), `${number(s.successes)} / ${number(s.requests)} 次请求`],
            ['上游尝试成功率', ratio(s.accepted, s.attempts), `${number(s.accepted)} / ${number(s.attempts)} 次实际发送`],
            ['首个有效增量 · 中位数 / P95', latency(s), number(s.samples) + ' 个流式样本'],
            ['输出速度 · 估算', speed(s), number(s.speed_samples) + ' 个有效样本']
        ]) + section('供应商与实际模型', table(['供应商 / 模型','最终成功率','尝试成功率','首增量中位数 / P95','输出速度估算'],
            (report.targets || []).map(m => [
                `<b>${esc(m.provider)}</b><small>${esc(m.model)}</small>`,
                rate(m.successes,m.requests), rate(m.accepted,m.attempts),
                latency(m) + `<small>${number(m.samples)} 个样本</small>`,
                speed(m) + `<small>${number(m.speed_samples)} 个样本</small>`
            ]), '该时段暂无新版网关记录。历史日志缺少完整性能数据。') +
            `<p class="insight-note">每个请求按最终结果统计一次，重试与改投分别计入上游尝试。跳过的目标不计次。已包含 ${s.canceled} 次客户端取消，另有 ${s.counting} 次计数请求未参与计算。</p>
            <p class="insight-note">只统计成功流式响应。首个有效增量从网关收到请求开始计时，排除空增量和无效时长。速度按输出 Token 总量除以首个增量至结束的总秒数估算，排除输出不足 8 个 Token 的样本。</p>`);
    }
    function currencyTotals(items) {
        const grouped = new Map();
        for (const row of items) {
            if (row.currency) grouped.set(row.currency, (grouped.get(row.currency) || 0) + row.amount);
        }
        return [...grouped].map(([code, amount]) => esc(code) + ' ' + esc(money(amount))).join('<br>') || '—';
    }
    const unitLabel = p => [p.input,p.output,p.cache_read,p.cache_write].join(' / ');
    const stamp = ms => new Date(ms).toLocaleString('zh-CN', {hour12:false});
    function costView() {
        const bills = report.bills || [], prices = report.prices || [], payments = report.payments || [];
        const total = key => bills.reduce((sum, b) => sum + b[key], 0);
        const n = total('priced'), unknown = total('unpriced');
        const actions = button('price','新增报价','btn-primary');
        return cards([
            ['按量估算',currencyTotals(bills),'仅合计有报价的尝试'],
            ['报价覆盖率',ratio(n, n + unknown),`${n} 次已报价 · ${unknown} 次未报价`],
            ['明确免费',number(total('free')) + ' 次','四项单价均为零'],
            ['套餐实付',currencyTotals(payments),'手动登记 · 独立统计']
        ]) + section('按量费用',table(['供应商 / 实际模型','新增输入','输出','缓存读','缓存写','估算金额'],
            bills.map((b,i) => [
                `<b>${esc(b.provider)}</b><small>${esc(b.model)} · ${b.priced+b.unpriced} 次</small>`,
                ...['input','output','cache_read','cache_write'].map(k => number(b.tokens[k]) +
                    (b.priced ? `<small>${esc(money(b.tokens[k]*b[k]/1e6))}</small>` : '')),
                b.priced ? `<b>${b.free ? '免费' : esc(b.currency)+' '+esc(money(b.amount))}</b><small>报价 #${b.id}</small>`
                : button('quote-'+i,'未报价 · 录入')
            ]), '暂无可估算用量。先为供应商和实际模型配置价格。') +
            `<p class="insight-note">每格上方为 Token，下方为该项费用，币种见估算金额。包含上游明确报告用量的重试和改投。计数请求及无用量的响应不参与估算。新报价只用于后续结算，历史记录保留原价。</p>`,actions)
            + section('价格版本',table(['供应商 / 模型','生效时间','币种','每百万 Token 单价'],
            prices.map(p=>[`#${p.id} · ${esc(providerName(p.provider_id))}<small>${esc(p.model)}</small>`, stamp(p.effective_ms),esc(p.currency),unitLabel(p)]),
            '尚未设置价格。') + '<p class="insight-note">显示全部版本，按生效时间倒序。单价依次为新增输入、输出、缓存读、缓存写。按上游尝试开始时间选择报价。</p>')
            + section('套餐付款',table(['供应商','付款日期','实付金额','操作'],payments.map(p=>[esc(providerName(p.provider_id)),esc(p.day),
                esc(p.currency)+' '+esc(money(p.amount)),button('remove-'+p.id,'删除')]),'本期没有套餐付款记录。'),button('payment','登记付款'));
    }
    function calendarView(){
        const days = report.calendar, active = days.filter(d=>d.requests>0);
        const max = Math.max(...days.map(d=>d[measure]));
        const legend = ['无记录','零用量','少','','','多'];
        const current = days.find(d=>d.day===selectedDay) || days.at(-1);
        const offset = (new Date(days[0].day+'T00:00:00').getDay()+6)%7;
        const columns=Math.ceil((days.length+offset)/7);
        const months=[];
        for (let i=0;i<days.length;i++) {
            const d=days[i];
            if(i===0 || d.day.endsWith('-01')){
                const col=Math.floor((i+offset)/7)+1;
                if(months.length && col-months.at(-1).col < 2) months.pop();
                months.push({col,label:Number(d.day.slice(5,7))+'月'});
            }
        }
        const labels=months.map(m=>`<span style="grid-column:${m.col}">${m.label}</span>`).join('');
        const grid = days.map(d=>{
            const level = !d.known ? 0 : !d[measure] ? 1 : 2+Math.min(3,Math.floor(Math.sqrt(d[measure]/max)*4));
            const desc = d.day + ' · ' + (d.known ? `${number(d.requests)} 次 · ${number(d.tokens)} Token` : '无记录');
            return `<button class="heat heat-${level}" type="button" data-day="${d.day}" aria-pressed="${d===current}" aria-label="${desc}" title="${desc}"></button>`;
        }).join('');
        const periods = ['tokens','requests'].map((m,i)=>button(m,['Token','请求数'][i],m===measure?'btn-primary':'btn-neutral')).join('');
        return section('近 120 天用量',`<div class="calendar-meta">${days[0].day} 至 ${days.at(-1).day} · 活跃 ${active.length} 天</div>
            <div class="heat-chart" style="--weeks:${columns}">
                <div class="heat-months">${labels}</div>
                <div class="heat-days">${[...'一二三四五六日'].map(d=>`<span>${d}</span>`).join('')}</div>
                <div class="heat-grid" style="--start:${offset+1}">${grid}</div>
            </div>
            <div class="heat-legend">${legend.map((v,i)=>`<span><i class="heat-${i}"></i>${v}</span>`).join('')}</div>
            <div id="dayReadout" aria-live="polite"></div>
            <p class="insight-note">按服务器本地日期，每列为周一至周日。点选日期查看当日用量。斜纹表示缺少记录，灰色表示有统计记录且该项为零。</p>`,
            `<div class="insight-actions">${periods}</div>`);
    }
    function chooseDay(day){
        selectedDay = day;
        panel.querySelectorAll('[data-day]').forEach(el=>el.setAttribute('aria-pressed',String(el.dataset.day===day)));
        const d=report.calendar.find(d=>d.day===day);
        panel.querySelector('#dayReadout').textContent=d.day+'　'+(d.known?`${number(d.requests)} 次请求　${number(d.tokens)} Token`:'无记录');
    }

    function openMoneyForm(payment,bill){
        const dialog=document.createElement('dialog');
        dialog.className='tool-dialog';
        const now=new Date();
        const local=new Date(now.getTime()-now.getTimezoneOffset()*60000).toISOString();
        dialog.innerHTML=`<form>
            <h2>${payment?'登记套餐付款':'新增价格版本'}</h2>
            <label>供应商<select name="provider_id" required></select></label>
            ${payment?'':`<label>实际模型<input name="model" list="priceModels" maxlength="512" placeholder="上游返回的模型名" required></label><datalist id="priceModels"></datalist>`}
            <div class="tool-fields"><label>币种<select name="currency"><option>CNY</option><option>USD</option></select></label>
            <label>${payment?'付款日期':'生效时间（浏览器本地）'}<input type="${payment?'date':'datetime-local'}" name="date" required value="${local.slice(0,payment?10:19)}" step="1"></label></div>
            ${payment?'<label>实付金额<input name="amount" type="number" required min="0.000001" step="any"></label>':
            `<p>每百万 Token 单价，免费项请明确填 0。</p><div class="tool-fields">
                ${[['input','新增输入'],['output','输出'],['cache_read','缓存读'],['cache_write','缓存写']].map(([k,v])=>`<label>${v}<input type="number" min="0" step="any" max="1000000000" name="${k}" required></label>`).join('')}
            </div><p>保存后保留此版本，调整价格请添加新版本。不会改写已结算记录。</p>`}
            <p role="alert"></p><footer><button type="button" class="btn-neutral">取消</button><button class="btn-primary">保存</button></footer>
        </form>`;
        document.body.append(dialog);
        const form=dialog.querySelector('form'),fields=form.elements;
        fields.provider_id.replaceChildren(new Option('选择供应商',''),...providers.map(p=>new Option(p.name,p.id)));
        if(!payment){
            fields.provider_id.onchange=()=>{
                const p=providers.find(p=>p.id===fields.provider_id.value);
                fields.model.value='';
                const names=new Set((p?.model||'').split(';').map(m=>m.trim()).filter(Boolean));
                for(const row of report.targets||[]) if(row.provider_id===p?.id) names.add(row.model);
                form.querySelector('datalist').replaceChildren(...[...names].map(m=>new Option(m,m)));
            };
            if(bill){fields.provider_id.value=bill.provider_id;fields.provider_id.onchange();fields.model.value=bill.model}
        }
        dialog.onclose=()=>dialog.remove();
        form.querySelector('button').onclick=()=>dialog.close();
        form.onsubmit=async e=>{
            e.preventDefault();
            const values=Object.fromEntries(new FormData(form));
            if(payment) values.day=values.date;
            else values.effective_ms=Date.parse(values.date);
            delete values.date;
            for(const key of payment?['amount']:['input','output','cache_read','cache_write']) values[key]=Number(values[key]);
            const submit=form.querySelector('.btn-primary');
            submit.disabled=true;
            try{
                await request(payment?'stats/payments':'stats/prices',values);
                dialog.close();
                await render(currentView,currentRange);
            }catch(err){form.querySelector('[role=alert]').textContent=err.message}
            finally{submit.disabled=false}
        };
        dialog.showModal();
    }
    panel.addEventListener('click',async e=>{
        const el=e.target.closest('button');
        if(!el)return;
        const {action,day}=el.dataset;
        if(day)return chooseDay(day);
        if(action==='tokens'||action==='requests'){
            measure=action;panel.innerHTML=calendarView();chooseDay(panel.querySelector('[aria-pressed=true]').dataset.day);return;
        }
        if(action?.startsWith('remove-')){
            if(!confirm('删除这条套餐付款记录？'))return;
            try {await request('stats/payments/'+action.slice(7),null,'DELETE');await render(currentView,currentRange)}
            catch(err){alert(err.message)}
            return;
        }
        if(action==='price'||action==='payment'||action?.startsWith('quote-')){
            openMoneyForm(action==='payment',action.startsWith('quote-')?report.bills[Number(action.slice(6))]:null);
        }
    });
    async function render(view,range){
        const id=++sequence;
        currentView=view;currentRange=range;
        panel.textContent='读取统计中…';
        try{
            const [data,list]=await Promise.all([request('stats/insights?range='+range),view==='cost'?request('providers'):null]);
            if(id!==sequence)return;
            report=data;
            providers=list?.providers||[];
            panel.innerHTML=view==='performance'?performanceView():view==='cost'?costView():calendarView();
            if(view==='calendar')chooseDay(panel.querySelector('[aria-pressed=true]').dataset.day);
        }catch(err){if(id===sequence)panel.textContent=err.message}
    }
    return {render};
})();
