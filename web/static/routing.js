// Shared labels for live provider health and persisted, per-request attempts.
const routeReasons = {
    image_unsupported: '模型拒图', image_route: '含图直达兜底', text_only: '仅支持文本', no_stream:'不支持流式', no_tools:'不支持工具',
    input_modality: '不支持该输入类型', output_modality: '不支持该输出类型',
    image_conversion: '协议无法保留图片', protocol: '协议不兼容', quota: '配额不足',
    disabled: '已禁用', duplicate: '重复目标', unavailable: '供应商不可用',
    rate_limited: '同账号限流', cooldown: '冷却或恢复探测中', attempt_budget: '次数已用完',
    network: '连接异常', timeout: '超时', canceled: '客户端取消', upstream_error: '上游返回错误',
    stream_error: '流式响应中断', http_429: '限流', success: '成功',
    fix_max_tokens: '调整输出上限', fix_completion_tokens: '调整 Token 参数',
    fix_reasoning: '调整推理参数', fix_history: '修正历史消息'
};

function routeReason(code) {
    return routeReasons[code] || (code || '').replace(/^http_(\d+)$/, '上游错误 $1');
}

function routeTimeline(record) {
    const steps = record.route || [];
    if (!steps.length) return '<div class="route-caption legacy-route">转发轨迹 · 未记录</div>';
    const expanded = steps.length > 1 || steps[0].reason !== 'success';
    return `<details class="reader-headers" ${expanded ? 'open' : ''}>
        <summary><strong>转发轨迹</strong>
            <span class="route-caption">发送 ${record.attempt_count} 次 · 切换 ${record.switch_count} 次 · 重试 ${record.retry_count || 0} 次</span>
        </summary>
        <ol class="route-timeline">${steps.map(step => {
            const skipped = !step.attempt;
            const label = skipped ? '跳过' : step.attempt === 1 ? '发送' : '重试 ' + (step.attempt - 1);
            const result = skipped ? 'skip' : step.reason === 'success' ? 'ok' : 'issue';
            const details = [step.protocol];
            if (!skipped) {
                details.push(step.duration_ms + ' ms', step.status ? 'HTTP ' + step.status : '未收到响应头',
                    step.images + ' 个图片块', step.output_started ? '已输出' : '未输出');
                if (step.total_tokens) details.push(step.total_tokens + ' Token');
            }
            return `<li class="route-${result}">
                <span class="route-time">+${step.offset_ms} ms</span>
                <div><strong>${step.target ? '备用 ' + step.target : '主目标'} · ${escapeHtml(step.provider || '不可用')} / ${escapeHtml(step.model)}</strong>
                    <div class="route-caption">${escapeHtml(details.filter(Boolean).join(' · '))}</div></div>
                <span class="route-result">${label} · ${escapeHtml(routeReason(step.reason))}</span></li>`;
        }).join('')}</ol></details>`;
}

const routeLimits = [
    ['max_attempts', '单目标尝试次数', '3', 6],
    ['total_attempts', '总尝试次数', '自动，最多 24', 24],
    ['total_seconds', '总时长（秒）', '不限'],
    ['header_seconds', '等待响应头（秒）', '1800'],
    ['first_byte_seconds', '流式首字节（秒）', '跟随读取空闲'],
    ['idle_seconds', '读取空闲（秒）', '180'],
    ['non_stream_seconds', '非流式单次（秒）', '不限']
];

function openRoutingEditor({name, enabled, direct, targets, routing, save}) {
    const dialog = document.createElement('dialog');
    dialog.className = 'routing-dialog';
    dialog.setAttribute('aria-labelledby', 'routing-title');
    dialog.innerHTML = `<form>
        <header><div><h3 id="routing-title">路由策略</h3>
            <p class="route-caption">${escapeHtml(name)}</p></div>
            <button class="modal-close" type="button" aria-label="关闭">×</button></header>
        <div class="route-content">
            <div class="route-line">
                <label><input type="checkbox" name="enabled">启用兜底</label>
                <label><input type="checkbox" name="direct">含图直达兜底</label>
                <button type="button" class="btn-neutral add-target">＋ 添加备用</button>
            </div>
            <p class="route-caption">按顺序尝试，最多 8 个备用。含图直达会跳过主目标，图片请求始终跳过“仅文本”目标。</p>
            <div class="route-targets"></div>
            <h4>尝试次数与超时</h4>
            <p class="route-caption">留空或填 0 使用默认值。次数包括首次发送，跳过不计次。总时长覆盖整个队列，流式首字节从收到响应头后开始计时。</p>
            <div class="route-limits">
                ${routeLimits.map(([key, label, hint, max]) => `<label>${label}
                    <input name="${key}" type="number" min="0" max="${max || 86400}" step="1" placeholder="${hint}" value="${Number(routing[key]) || ''}"></label>`).join('')}
                <button type="button" class="btn-neutral reset-limits">恢复默认值</button>
            </div>
        </div>
        <footer><span role="alert"></span><button type="button" class="btn-neutral cancel">取消</button>
            <button type="submit" class="btn-primary">保存策略</button></footer>
    </form>`;
    document.body.append(dialog);
    const form = dialog.querySelector('form');
    const fields = form.elements;
    const list = dialog.querySelector('.route-targets');
    const add = dialog.querySelector('.add-target');
    const feedback = dialog.querySelector('[role=alert]');
    fields.enabled.checked = enabled;
    fields.direct.checked = direct;
    const sync = () => {
        fields.direct.disabled = !fields.enabled.checked;
        if (fields.direct.disabled) fields.direct.checked = false;
    };
    sync();
    fields.enabled.onchange = sync;
    dialog.querySelector('.reset-limits').onclick = () => {
        routeLimits.forEach(([key]) => fields[key].value = '');
    };
    const render = () => {
        list.replaceChildren();
        add.disabled = targets.length >= 8;
        targets.forEach((target, i) => {
            const row = document.createElement('div');
            row.className = 'route-target';
            row.innerHTML = `<div class="route-line"><strong>备用 ${i + 1}</strong>
                <label><input type="checkbox" class="text-only">仅文本</label>
                <label><input type="checkbox" class="disabled">禁用</label>
                <div class="route-order">
                    <button type="button" aria-label="上移" class="btn-neutral">↑</button>
                    <button type="button" aria-label="下移" class="btn-neutral">↓</button>
                    <button type="button" class="btn-neutral">移除</button>
                </div></div>
                <div class="route-pair"><select aria-label="备用供应商" required></select>
                    <select aria-label="备用模型" required></select></div>`;
            const [provider, model] = row.querySelectorAll('select');
            provider.add(new Option('选择供应商', ''));
            providers.forEach(p => provider.add(new Option(p.name + (p.is_active ? '' : '（未激活）'), p.id)));
            provider.value = target.provider_id || '';
            const refreshModels = () => model.innerHTML = renderProviderModelOptions(provider.value, target.model);
            refreshModels();
            provider.onchange = () => {
                target.provider_id = provider.value;
                target.model = '';
                refreshModels();
                if (model.options[1]) target.model = model.value = model.options[1].value;
            };
            model.onchange = () => target.model = model.value;
            const [text, disabled] = row.querySelectorAll('input');
            text.checked = !!target.text_only;
            disabled.checked = !!target.disabled;
            text.onchange = () => target.text_only = text.checked;
            disabled.onchange = () => target.disabled = disabled.checked;
            const [up, down, remove] = row.querySelectorAll('button');
            const move = to => {
                targets.splice(i, 1);
                if (to != null) targets.splice(to, 0, target);
                if (!targets.length) fields.enabled.checked = false;
                sync();
                render();
            };
            up.disabled = !i;
            down.disabled = i === targets.length - 1;
            up.onclick = () => move(i - 1);
            down.onclick = () => move(i + 1);
            remove.onclick = () => move(null);
            list.append(row);
        });
    };
    add.onclick = () => {
        targets.push({});
        fields.enabled.checked = true;
        sync();
        render();
        list.lastElementChild.querySelector('select').focus();
    };
    render();
    form.onsubmit = async event => {
        event.preventDefault();
        feedback.textContent = '';
        const first = targets[0] || {};
        if (fields.enabled.checked && !targets.some(t => !t.disabled && !(fields.direct.checked && t.text_only))) {
            feedback.textContent = '请添加可用的备用目标';
            return;
        }
        const policy = {...routing, first_disabled: !!first.disabled, first_text_only: !!first.text_only, extra_fallbacks: targets.slice(1)};
        for (const [key] of routeLimits) policy[key] = Number(fields[key].value);
        form.inert = true;
        try {
            const error = await save(fields.enabled.checked, fields.direct.checked, first, policy);
            if (!error) dialog.close();
            else feedback.textContent = error;
        } catch (e) {
            feedback.textContent = e.message || '保存失败';
        } finally {
            form.inert = false;
        }
    };
    dialog.oncancel = e => { if (form.inert) e.preventDefault(); };
    dialog.querySelector('.cancel').onclick = dialog.querySelector('.modal-close').onclick = () => dialog.close();
    dialog.onclose = () => dialog.remove();
    dialog.showModal();
}

let healthPending = false;
async function refreshHealth() {
    if (healthPending || document.hidden || !document.querySelector('[data-health-id]')) return;
    healthPending = true;
    const states = {unknown: '暂无样本', healthy: '健康', degraded: '有异常', open: '冷却中', half_open: '待恢复'};
    const stamp = ms => new Date(ms).toLocaleString('zh-CN', {hour12: false});
    try {
        const res = await fetch('/api/providers/health', {cache: 'no-store'});
        if (!res.ok) throw Error();
        const data = await res.json();
        document.querySelectorAll('[data-health-id]').forEach(el => {
            const h = data[el.dataset.healthId] || {state: 'unknown'};
            const badge = document.createElement('strong');
            badge.dataset.state = h.state;
            badge.textContent = h.probing ? '探测中' : states[h.state];
            if (h.remaining_seconds > 0) badge.textContent += ' ' + h.remaining_seconds + ' 秒';
            const info = [];
            if (h.samples) info.push(`最近 ${h.samples} 次成功率 ${Math.round(100 * h.successes / h.samples)}%`);
            if (h.last_at) info.push(`${stamp(h.last_at)} ${routeReason(h.last_reason)}`);
            if (h.last_switch) info.push(`上次切换 ${stamp(h.last_switch)}（${h.switch_model} · ${routeReason(h.switch_reason)}）`);
            el.replaceChildren(badge, document.createTextNode(info.join(' · ')));
        });
    } catch {
        document.querySelectorAll('[data-health-id]').forEach(el => el.textContent = '健康状态暂不可用');
    } finally {
        healthPending = false;
    }
}

function probeStatus(status) {
    if (status === 401) return '需要认证（未带密钥）';
    if (status === 403) return '拒绝访问（未带密钥）';
    if (status === 400 || status === 422) return '请求被拒（空 JSON）';
    if (status === 404) return '未找到接口';
    if (status === 405) return '不支持 POST';
    if (status === 429) return '请求限流';
    if (status >= 500) return '上游错误';
    if (status >= 300) return '重定向（未跟随）';
    return '接口已响应';
}

async function checkAddress(button) {
    button.disabled = true;
    const output = button.nextElementSibling;
    output.textContent = '检测中…';
    try {
        const res = await fetch('/api/providers/' + encodeURIComponent(button.dataset.id) + '/reachability', {method: 'POST'});
        const h = await res.json();
        if (!res.ok) {
            output.textContent = h.error || '检测失败';
            return;
        }
        const target = h.path ? 'POST ' + h.path + ' · ' : '';
        const result = h.reachable ? 'HTTP ' + h.status + ' ' + probeStatus(h.status) : '未收到响应';
        output.textContent = target + result + ' · ' + h.latency_ms + ' ms';
    } catch {
        output.textContent = '检测失败';
    } finally {
        button.disabled = false;
    }
}
