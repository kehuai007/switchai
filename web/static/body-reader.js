// The reader projects the recorded payload into messages. Keep the original string
// separate so switching views, copying and downloading never rewrites the log.
const BodyReader = (() => {
    const list = value => Array.isArray(value) ? value : value == null ? [] : [value];
    const text = value => typeof value === 'string' ? value : '';
    const part = (kind, value, name = '') => ({ kind, value, name: text(name) });

    const toolName = b => [text(b.namespace), text(b.name)].filter(Boolean).join('.');

    function block(b) {
        if (typeof b === 'string') return part('text', b);
        switch (b?.type) {
            case 'text': case 'input_text': case 'output_text': case 'summary_text':
                return part('text', b.text);
            case 'refusal': return part('text', b.refusal);
            case 'thinking': return part('thinking', b.thinking);
            case 'reasoning': return part('thinking', list(b.summary).map(s => s?.text).join('\n') || b.text || '未记录思考摘要');
            case 'redacted_thinking': return part('thinking', '已隐藏');
            case 'image': case 'image_url': case 'input_image': return part('image', b);
            case 'tool_use': case 'server_tool_use': return part('call', b.input, b.name);
            case 'function_call': return part('call', b.arguments, toolName(b));
            case 'custom_tool_call': return part('call', b.input, toolName(b));
            case 'custom_tool_call_output':
            case 'function_call_output': return part('result', b.output, b.call_id);
            case 'tool_result': return part('result', b.content, b.tool_use_id);
            default: return part('data', b, b?.type);
        }
    }

    function message(item, defaultRole) {
        let role = text(item?.role) || defaultRole;
        const parts = [];
        const reasoning = item?.reasoning_content || item?.reasoning;
        if (reasoning) parts.push(part('thinking', reasoning));
        if (role === 'tool' || role === 'function') {
            role = 'tool';
            parts.push(part('result', item.content, item.name || item.tool_call_id));
        } else {
            const envelope = item && (!item.type || item.type === 'message') &&
                (Object.hasOwn(item, 'content') || item.role || item.tool_calls || item.function_call || item.refusal);
            const content = envelope ? item.content : item;
            for (const b of list(content)) parts.push(block(b));
            if (item?.refusal) parts.push(part('text', item.refusal));
            for (const call of list(item?.tool_calls || item?.function_call)) {
                const fn = call?.function || call;
                parts.push(part('call', fn?.arguments, fn?.name));
            }
            if (parts.length && parts.every(p => p.kind === 'result')) role = 'tool';
        }
        return { role, parts };
    }

    function errorMessage(error) {
        const description = error?.message || error;
        return { role: 'error', parts: [part('error', description, error?.code || error?.type)] };
    }

    function geminiTurn(turn, role) {
        const parts = [];
        for (const item of list(turn?.parts)) {
            if (item?.inlineData) {
                const {mimeType, data} = item.inlineData;
                parts.push(part('image', {source:{type:'base64',media_type:mimeType,data}}));
            } else if (item?.fileData) {
                parts.push(part('image',{source:{type:'url',url:item.fileData.fileUri}}));
            } else if (item?.functionCall) {
                parts.push(part('call',item.functionCall.args,item.functionCall.name));
            } else if (item?.functionResponse) {
                const r = item.functionResponse;
                parts.push(part('result',r.response,r.name),...geminiTurn(r,'tool').parts);
                role = 'tool';
            } else if (item?.text) parts.push(part(item.thought ? 'thinking':'text',item.text));
        }
        return {role,parts};
    }

    function readJSON(data, request, result) {
        if (!data || typeof data !== 'object') return;
        const add = (m, role) => result.messages.push(message(m, role));
        if (data.error || data.type === 'error') {
            result.messages.push(errorMessage(data.error || data));
        } else if (request && Array.isArray(data.contents)) {
            if (data.systemInstruction) result.messages.push(geminiTurn(data.systemInstruction,'system'));
            for (const turn of data.contents) result.messages.push(geminiTurn(turn,turn.role==='model'?'assistant':'user'));
            result.tools = list(data.tools).flatMap(t=>list(t.functionDeclarations));
        } else if (!request && Array.isArray(data.candidates)) {
            for (const c of data.candidates) {
                result.messages.push(geminiTurn(c.content,'assistant'));
                result.finish ||= text(c.finishReason);
            }
        } else if (request) {
            if (data.system) add({ content: data.system }, 'system');
            if (data.instructions) add(data.instructions, 'system');
            result.tools = [...list(data.tools || data.functions)];
            for (const item of list(data.messages ?? data.input ?? data.prompt)) {
                if (item?.type === 'additional_tools') {
                    for (const tool of list(item.tools)) result.tools.push(tool);
                } else {
                    add(item, ['custom_tool_call', 'function_call'].includes(item?.type) ? 'assistant' : 'user');
                }
            }
        } else if (Array.isArray(data.choices)) {
            for (const choice of data.choices) {
                add(choice?.message ?? choice?.delta ?? choice?.text ?? choice, 'assistant');
                result.finish ||= text(choice?.finish_reason);
            }
        } else if (data.output != null || data.output_text != null) {
            for (const item of list(data.output ?? data.output_text)) add(item, 'assistant');
        } else if (data.content != null || data.message != null || data.completion != null) {
            add(data.message ?? data.completion ?? data, 'assistant');
            result.finish = text(data.stop_reason);
        }
    }

    // Stream fragments can interleave across choices, blocks and tool calls.
    // Append in arrival order within each part, keeping calls and answers separate.
    function readStream(raw, result) {
        const choices = new Map();
        const fragments = new Map();
        let ended = false, invalid = 0, event = '', snapshot;
        function append(index, id, kind, value, name) {
            if (!choices.has(index)) {
                const msg = { role: 'assistant', parts: [] };
                choices.set(index, msg);
                result.messages.push(msg);
            }
            const key = index + '/' + id;
            if (!fragments.has(key)) {
                const p = part(kind, '');
                fragments.set(key, p);
                choices.get(index).parts.push(p);
            }
            const p = fragments.get(key);
            p.value += text(value);
            p.name += text(name);
        }
        for (const line of raw.split(/\r?\n/)) {
            if (!line) { event = ''; continue; }
            if (line.startsWith('event:')) { event = line.slice(6).trim(); continue; }
            if (!line.startsWith('data:')) continue;
            const payload = line.slice(5).trim();
            if (!payload) continue;
            if (payload === '[DONE]') { ended = true; continue; }
            let e;
            try { e = JSON.parse(payload); } catch { invalid++; continue; }
            if (!e || typeof e !== 'object') { invalid++; continue; }
            result.streamCount++;
            const type = e.type || event;
            const index = e.index ?? e.output_index ?? 0;
            const d = e.delta;
            if (e.error || type === 'error' || type === 'response.failed') {
                result.messages.push(errorMessage(e.error || e.response?.error || e));
                ended = true;
            } else if (Array.isArray(e.choices)) {
                for (const c of e.choices) {
                    if (!c) continue;
                    const n = c.index ?? 0;
                    const delta = c.delta || c.message || {};
                    const thinking = delta.reasoning_content || delta.reasoning;
                    if (thinking) append(n, 'thinking', 'thinking', thinking);
                    const content = delta.content || delta.refusal || c.text;
                    if (typeof content === 'string') append(n, 'text', 'text', content);
                    else if (content) {
                        for (const b of list(content)) if (b?.text) append(n, 'text', 'text', b.text);
                    }
                    for (const [position, call] of list(delta.tool_calls || delta.function_call).entries()) {
                        const fn = call?.function || call;
                        append(n, 'fn' + (call?.index ?? position), 'call', fn?.arguments, fn?.name);
                    }
                    if (c.finish_reason) { ended = true; result.finish = text(c.finish_reason); }
                }
            } else if (type === 'content_block_start') {
                const b = block(e.content_block);
                if (b.kind === 'call') {
                    append(0, index, b.kind, b.value && Object.keys(b.value).length ? JSON.stringify(b.value) : '', b.name);
                } else if (b.kind === 'text' || b.kind === 'thinking') append(0, index, b.kind, b.value);
                else result.messages.push({ role: 'assistant', parts: [b] });
            } else if (type === 'content_block_delta') {
                if (d?.text != null) append(0, index, 'text', d.text);
                if (d?.thinking != null) append(0, index, 'thinking', d.thinking);
                if (d?.partial_json != null) append(0, index, 'call', d.partial_json);
            } else if (type === 'message_delta') {
                result.finish = text(d?.stop_reason);
            } else if (type === 'message_stop') {
                ended = true;
            } else if (type === 'response.output_text.delta' || type === 'response.refusal.delta') {
                append(0, index + '/text/' + (e.content_index ?? 0), 'text', d);
            } else if (type === 'response.reasoning_summary_text.delta') {
                append(0, index + '/thinking', 'thinking', d);
            } else if (type === 'response.output_item.added' && ['function_call', 'custom_tool_call'].includes(e.item?.type)) {
                const call = block(e.item);
                append(0, index, 'call', call.value, call.name);
            } else if (type === 'response.function_call_arguments.delta' || type === 'response.custom_tool_call_input.delta') {
                append(0, index, 'call', d);
            } else if (type === 'response.completed') {
                ended = true;
                snapshot = e.response;
            }
        }
        // Responses may only include some tool calls in the final full snapshot.
        if (snapshot?.output?.length && !result.messages.some(m => m.role === 'error')) {
            result.messages = [];
            readJSON(snapshot, false, result);
        } else if (!result.messages.length && snapshot) readJSON(snapshot, false, result);
        if (!result.messages.length) result.warning = '未识别出消息，以下为流式原文';
        else if (invalid) result.warning = '部分片段无法解析，请切换到原文核对';
        else if (!ended) result.warning = '未收到结束标记，内容可能不完整';
    }

    function decode(raw, request = false) {
        const result = { messages: [], streamCount: 0, warning: '', finish: '', tools: [] };
        if (!raw || raw === '无') return result;
        if (raw === '[body omitted: exceeds history limit]') {
            result.warning = '正文超过 4 MiB，历史记录未保存此内容';
            return result;
        }
        if (!request && /^(?:data:|event:|:)/.test(raw.trimStart()) && /^data:/m.test(raw)) {
            readStream(raw.trimStart(), result);
            return result;
        }
        try { result.json = JSON.parse(raw); }
        catch {
            result.messages.push(message(raw, request ? 'user' : 'assistant'));
            return result;
        }
        readJSON(result.json, request, result);
        return result;
    }

    // Only unwrap known agent metadata in prose. Literal code, arbitrary XML,
    // user examples and the raw payload must remain intact.
    function promptText(value, role) {
        if (!['system', 'developer', 'user'].includes(role) || !value.includes('<')) return value;
        const labels = {
            'system-reminder': '系统提醒', system_reminder: '系统提醒', system_prompt: '系统提示',
            environment_context: '运行环境', current_date: '当前日期', cwd: '工作目录',
            user_instructions: '用户指令', developer_instructions: '开发者指令',
        };
        const lines = value.split(/\r?\n/);
        let fence = '';
        for (let i = 0; i < lines.length; i++) {
            if (lines[i] === null) continue;
            const line = lines[i].trim();
            const marker = line.match(/^(~{3,}|\x60{3,})/)?.[0];
            if (marker) {
                if (!fence) fence = marker;
                else if (marker.startsWith(fence)) fence = '';
                continue;
            }
            if (fence || !line.startsWith('<')) continue;
            const tokens = line === '<total_tokens>' && lines[i+2]?.trim() === '</total_tokens>'
                ? line + lines[i+1].trim() + '</total_tokens>' : line;
            const budget = /^<total_tokens>\s*([\d,]+)\s+tokens?\s+left\s*<\/total_tokens>$/i.exec(tokens);
            if (budget) {
                const number = Number(budget[1].replaceAll(',', ''));
                if (!Number.isSafeInteger(number)) continue;
                lines[i] = '剩余 Token ' + number.toLocaleString('en-US');
                if (tokens !== line) lines[i+1] = lines[i+2] = null;
                continue;
            }
            const tag = /^<(\/?)([\w-]+)>/.exec(line);
            if (!tag || !Object.hasOwn(labels, tag[2])) continue;
            const key = tag[2];
            if (role === 'user' && !['system-reminder', 'system_reminder'].includes(key)) continue;
            if (tag[1]) {
                if (line === tag[0]) lines[i] = null;
                continue;
            }
            const end = '</' + key + '>';
            if (line === tag[0]) lines[i] = labels[key];
            else if (line.endsWith(end)) lines[i] = labels[key] + '\n' + line.slice(tag[0].length, -end.length).trim();
        }
        return lines.filter(s => s !== null).join('\n');
    }

    // Mirror the history allowlist for both the UI and text export. Do not
    // treat API dates, SDK versions or unidentified bridge versions as CLI versions.
    const standardHeaders = ['user-agent', 'accept', 'content-type', 'content-length', 'anthropic-version', 'x-request-id', 'request-id'];
    const productHeaders = ['originator', 'x-client-name'];
    const versionHeaders = ['version', 'x-client-version', 'x-codex-version', 'x-codex-client-version', 'x-claude-code-version', 'x-claude-cli-version'];
    const versionPattern = /^v?\d{1,10}(?:\.\d{1,10}){1,3}(?:[-+][a-z0-9.+-]{1,40})?$/i;
    const productPattern = /(?:^|[\s;(])(claude[-_ ](?:code(?:[-_]cli)?|cli)|(?:openai[-_ ])?codex(?:[-_ ](?:cli(?:[-_]rs)?|tui|exec|vscode|desktop|app[-_]server))?)(?=$|[/\s);])(?:[/\s]+v?(\d+(?:\.\d+){1,3}(?:[-+][\w.+-]+)?)(?=$|[\s;),]))?/i;
    function clientLabel(h) {
        const agent = productPattern.exec(h['user-agent'] || '');
        const product = agent || productPattern.exec(h.originator || '') || productPattern.exec(h['x-client-name'] || '');
        const claudeVersion = h['x-claude-cli-version'] || h['x-claude-code-version'];
        const codexVersion = h['x-codex-version'] || h['x-codex-client-version'];
        let name = product?.[1].toLowerCase().replace(/[- ]/g, '_');
        if (!name && claudeVersion) name = h['x-claude-cli-version'] ? 'claude_cli' : 'claude_code';
        if (!name && codexVersion) name = 'codex';
        if (!name) return '';
        const claude = name.startsWith('claude');
        let label = claude ? 'Claude Code' : 'Codex';
        if (name.includes('cli') || name.endsWith('_tui')) label += ' CLI';
        else if (name.endsWith('_vscode')) label += ' VS Code';
        else if (name.endsWith('_desktop')) label += ' Desktop';
        else if (name.endsWith('_exec')) label += ' Exec';
        const fallback = claude ? claudeVersion : codexVersion || h.version;
        const version = product?.[2] || fallback || h['x-client-version'];
        return label + (version ? ' ' + version.replace(/^v/i, '') : '');
    }

    function requestInfo(headers, record) {
        const safe = Object.create(null);
        const rows = [];
        for (const [name, values] of Object.entries(headers || {})) {
            const key = name.toLowerCase();
            const entries = list(values).filter(v => typeof v === 'string');
            const value = entries.join(', ');
            if (!value) continue;
            if (!standardHeaders.includes(key) &&
                !(productHeaders.includes(key) && /^[a-z][a-z0-9_.-]{0,63}$/i.test(value)) &&
                !(versionHeaders.includes(key) && versionPattern.test(value))) continue;
            safe[key] = value;
            rows.push([name, value]);
        }
        rows.sort(([a], [b]) => Number(b.toLowerCase() === 'user-agent') - Number(a.toLowerCase() === 'user-agent') || a.localeCompare(b));
        // Prefer the server's list identity. Older gateways only returned headers.
        const client = record?.client == null ? clientLabel(safe)
            : [record.client, record.client_version].filter(Boolean).join(' ');
        return { rows, client };
    }

    // All payload strings go into text nodes, never Markdown HTML or external URLs.
    const node = (tag, cls, value) => {
        const el = document.createElement(tag);
        if (cls) el.className = cls;
        if (value != null) el.textContent = value;
        return el;
    };
    const paths = {
        user: 'M20 21v-2a5 5 0 0 0-5-5H9a5 5 0 0 0-5 5v2 M16 7a4 4 0 1 1-8 0 4 4 0 0 1 8 0',
        assistant: 'M12 2v4 M9 2h3 M6 6h12a3 3 0 0 1 3 3v8a3 3 0 0 1-3 3H6a3 3 0 0 1-3-3V9a3 3 0 0 1 3-3 M8 11v2 M16 11v2 M9 16h6',
        system: 'M4 6h7 M15 6h5 M4 12h2 M10 12h10 M4 18h10 M18 18h2 M11 4v4h4V4z M6 10v4h4v-4z M14 16v4h4v-4z',
        tool: 'M7 7l-5 5 5 5 M17 7l5 5-5 5 M14 4l-4 16',
        error: 'M12 7v6m0 4v.1 M22 12a10 10 0 1 1-20 0 10 10 0 0 1 20 0',
        copy: 'M9 9h11v12H9z M5 15H3V3h11v2',
        check: 'M5 13l4 4L20 6',
        up: 'M5 19L19 5M6 5h13v13',
        down: 'M19 5L5 19M18 19H5V6',
        photo: 'M3 4h18v16H3z M3 16l5-5 4 4 3-3 6 6 M15 8h1',
    };
    function icon(name) {
        const el = node('span', 'reader-icon');
        el.setAttribute('aria-hidden', 'true');
        const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
        svg.setAttribute('viewBox', '0 0 24 24');
        const path = document.createElementNS(svg.namespaceURI, 'path');
        path.setAttribute('d', paths[name] || paths.system);
        svg.append(path);
        el.append(svg);
        return el;
    }

    function button(label, cls, click) {
        const btn = node('button', cls, label);
        btn.type = 'button';
        btn.addEventListener('click', click);
        return btn;
    }

    function copyButton(label, getText) {
        const btn = button('', 'reader-copy', async () => {
            const value = getText();
            let copied = false;
            try {
                await navigator.clipboard.writeText(value);
                copied = true;
            } catch {
                // Clipboard API is unavailable on LAN HTTP pages.
                const area = node('textarea', 'reader-clipboard');
                area.value = value;
                btn.parentNode.append(area);
                area.select();
                try { copied = document.execCommand('copy'); } catch { /* allow manual selection */ }
                area.remove();
                btn.focus({ preventScroll: true });
            }
            btn.replaceChildren(icon(copied ? 'check' : 'error'));
            btn.title = copied ? '已复制' : '请手动选择并复制';
            setTimeout(() => { btn.replaceChildren(icon('copy')); btn.title = label; }, 1800);
        });
        btn.setAttribute('aria-label', label);
        btn.title = label;
        btn.append(icon('copy'));
        return btn;
    }

    function fold(label, render, cls = '') {
        const details = node('details', 'reader-fold ' + cls);
        const summary = node('summary');
        summary.append(label);
        details.append(summary);
        details.addEventListener('toggle', () => {
            if (details.open && details.childElementCount === 1) details.append(render());
        });
        return details;
    }

    function pretty(value, parseString = true) {
        if (parseString && typeof value === 'string') {
            if (!/^\s*[\[{]/.test(value)) return value;
            try { value = JSON.parse(value); } catch { return value; }
        }
        try {
            // Avoid quadratic indentation for deeply nested untrusted JSON.
            const parents = [];
            return JSON.stringify(value, function (_, v) {
                if (v && typeof v === 'object') {
                    while (parents.length && parents.at(-1) !== this) parents.pop();
                    parents.push(v);
                    if (parents.length > 48) throw new RangeError();
                }
                return v;
            }, 2) ?? '';
        } catch {
            try { return JSON.stringify(value); } catch { return '嵌套层级过多，请查看原文'; }
        }
    }

    // Keep normal prose and line breaks intact. Only handle simple, non-HTML markup.
    function prose(str) {
        const out = node('div', 'reader-prose');
        if (str.length > 32000) { out.textContent = str; return out; }
        let code;
        for (const line of str.split(/\r?\n/)) {
            if (/^\s*```/.test(line)) {
                if (code) { code = null; continue; }
                code = node('pre', 'reader-code');
                out.append(code);
            } else if (code) {
                code.append(line + '\n');
            } else {
                if (/^剩余 Token [\d,]+$/.test(line)) {
                    out.append(node('span', 'reader-token-hint', line));
                    continue;
                }
                const heading = /^#{1,6}\s+/.test(line);
                const row = node('div', heading ? 'reader-heading' : '');
                const sentence = line.replace(/^#{1,6}\s+/, '').replace(/^(\s*)[-*] /, '$1• ');
                for (const token of sentence.split(/(\*\*[^*\n]+\*\*|`[^`\n]+`)/g)) {
                    if (token.startsWith('**') && token.endsWith('**') && token.length > 4)
                        row.append(node('strong', '', token.slice(2, -2)));
                    else if (token.startsWith('`') && token.endsWith('`') && token.length > 2)
                        row.append(node('code', '', token.slice(1, -1)));
                    else if (token) row.append(token);
                }
                if (!line) row.className = 'reader-gap';
                out.append(row);
            }
        }
        return out;
    }

    function longText(value, render = prose, limit = 1800) {
        if (value.length <= limit) return render(value);
        const box = node('div', 'reader-long');
        const preview = render(value.slice(0, Math.min(620, limit)) + '…');
        const label = '展开全文（' + value.length.toLocaleString() + ' 字符）';
        const btn = button(label, 'reader-more', () => {
            const expanding = box.firstChild === preview;
            box.replaceChildren(expanding ? render(value) : preview, btn);
            btn.textContent = expanding ? '收起全文' : label;
            btn.setAttribute('aria-expanded', expanding);
            if (!expanding) box.scrollIntoView({ block: 'nearest' });
        });
        btn.setAttribute('aria-expanded', 'false');
        box.append(preview, btn);
        return box;
    }

    function imageBlock(b) {
        const source = b.source || b;
        const url = text(source.url || b.image_url?.url || b.image_url);
        const src = source.type === 'base64' ? 'data:' + text(source.media_type) + ';base64,' + text(source.data) : url;
        const match = /^data:image\/(png|jpe?g|gif|webp);base64,/i.exec(src);
        const label = node('span', 'reader-attachment');
        label.append(icon('photo'));
        if (!match) {
            label.append(url && !url.startsWith('data:') ? '外部图片 · 仅显示地址' : '图片附件');
            return fold(label, () => node('pre', 'reader-code', url && !url.startsWith('data:') ? url : b.file_id || '请在原文中查看图片数据'));
        }
        label.append('预览图片 · ' + match[1].toUpperCase());
        return fold(label, () => {
            const img = node('img', 'reader-image');
            img.alt = '内嵌图片';
            img.decoding = 'async';
            img.onerror = () => img.replaceWith(node('span', '', '图片数据无法显示'));
            img.src = src;
            return img;
        });
    }

    function showPart(p) {
        if (p.kind === 'text' && typeof p.value === 'string') return longText(p.value);
        if (p.kind === 'image') return imageBlock(p.value);
        if (p.kind === 'error') return node('div', 'reader-error', (p.name ? p.name + ' · ' : '') + pretty(p.value));
        const prefix = { thinking: '思考内容', call: '工具调用', result: '工具结果', data: '数据' }[p.kind];
        return fold(prefix + (p.name ? ' · ' + p.name : ''), () => {
            if (p.kind === 'thinking') return longText(pretty(p.value));
            if (p.kind === 'result' && Array.isArray(p.value) && p.value.length && p.value.every(b => b?.type)) {
                const result = node('div', 'reader-result');
                for (const b of p.value) result.append(showPart(block(b)));
                return result;
            }
            return longText(pretty(p.value), s => node('pre', 'reader-code', s), 3000);
        });
    }

    const roles = { system: '系统提示', developer: '开发者', user: '用户', assistant: '助手', tool: '工具', error: '错误' };
    function showMessage(msg) {
        const role = Object.hasOwn(roles, msg.role) ? msg.role : 'system';
        const card = node('article', 'reader-message');
        card.dataset.role = role;
        const head = node('div', 'reader-author');
        head.append(icon(role === 'developer' ? 'system' : role), node('strong', '', Object.hasOwn(roles, msg.role) ? roles[role] : msg.role));
        const body = node('div', 'reader-content');
        const parts = msg.parts.map(p => p.kind === 'text' && typeof p.value === 'string'
            ? { ...p, value: promptText(p.value, msg.role) } : p);
        const visible = parts.filter(p => p.kind !== 'image' && p.kind !== 'thinking');
        if (visible.length) head.append(copyButton('复制消息', () => visible.map(p => typeof p.value === 'string' ? p.value : pretty(p.value)).join('\n')));
        const render = () => {
            const fragment = document.createDocumentFragment();
            if (!parts.length) fragment.append(node('div', 'reader-note', '没有正文'));
            for (const p of parts) fragment.append(showPart(p));
            return fragment;
        };
        if ((role === 'system' || role === 'developer') && parts.some(p => p.value?.length > 280))
            body.append(fold('查看完整提示词', render));
        else body.append(render());
        card.append(head, body);
        return card;
    }

    function readView(data, raw, request) {
        const view = node('div', 'reader-reading');
        const { messages, json, tools, streamCount, warning, finish } = data;
        if (warning) view.append(node('div', 'reader-note reader-warning', warning));
        if (!messages.length && !tools.length) {
            if (json !== undefined) view.append(longText(pretty(json), s => node('pre', 'reader-code', s), 4000));
            else if (streamCount || /^data:/m.test(raw)) view.append(node('pre', 'reader-code', raw));
            else if (!warning) view.append(node('div', 'reader-note', '没有记录正文'));
            return view;
        }
        const metadata = node('div', 'reader-meta');
        if (request && json) {
            const { messages: _, system, input, instructions, prompt, tools: t, functions, ...params } = json;
            const hints = [];
            if (json.stream === true || json.stream === false) hints.push(json.stream ? '流式' : '非流式');
            if (typeof json.temperature === 'number') hints.push('温度 ' + json.temperature);
            const limit = json.max_tokens ?? json.max_completion_tokens ?? json.max_output_tokens;
            if (typeof limit === 'number') hints.push('上限 ' + limit.toLocaleString() + ' Token');
            if (Object.keys(params).length)
                metadata.append(fold(['请求参数', ...hints].join(' · '), () => node('pre', 'reader-code', pretty(params))));
            if (tools.length) metadata.append(fold('可用工具 · ' + tools.length + ' 个', () => {
                const el = node('div', 'reader-tools');
                for (const item of tools) el.append(fold(text(item?.function?.name || item?.name || item?.type) || '工具定义',
                    () => node('pre', 'reader-code', pretty(item))));
                return el;
            }));
        } else {
            const stops = { end_turn: '正常结束', stop: '正常结束', tool_use: '调用工具', tool_calls: '调用工具',
                max_tokens: '达到输出上限', length: '达到输出上限', content_filter: '内容过滤', stop_sequence: '命中停止序列' };
            const info = [];
            if (streamCount) info.push('已合并 ' + streamCount.toLocaleString() + ' 个流式事件');
            if (finish) info.push(Object.hasOwn(stops, finish) ? stops[finish] : finish);
            if (info.length) metadata.append(node('span', '', info.join(' · ')));
        }
        if (metadata.childNodes.length) view.append(metadata);

        // On small screens give the latest prompt priority over previous turns.
        const thread = node('div', 'reader-thread');
        let start = messages.length;
        const compact = request && matchMedia('(max-width: 920px)').matches && messages.length > 1;
        const initial = compact ? 1 : messages.length > 6 ? 3 : 6;
        const more = button('', 'reader-more reader-history', () => {
            if (start === 0) {
                thread.replaceChildren();
                start = messages.length;
                prepend(initial);
            } else prepend(10);
        });
        function prepend(count) {
            const from = Math.max(0, start - count);
            thread.prepend(...messages.slice(from, start).map(showMessage));
            start = from;
            more.hidden = initial >= messages.length;
            more.textContent = start ? '查看更早的消息（还有 ' + start + ' 条）' : '收起较早的消息';
        }
        prepend(initial);
        view.append(more, thread);
        return view;
    }

    function mountHeaders(section, headers, record) {
        const { client, rows } = requestInfo(headers, record);
        const summary = node('summary');
        const label = node('strong', '', '请求头');
        const agent = rows.find(([key]) => key.toLowerCase() === 'user-agent')?.[1];
        const hint = client || agent || (rows.length ? '未识别客户端' : '未记录');
        summary.append(label, node('span', 'reader-client', hint));
        if (rows.length) summary.append(node('span', 'reader-header-count', rows.length + ' 项'));
        const table = node('dl', 'reader-header-list');
        for (const [key, value] of rows) {
            table.append(node('dt', '', key), node('dd', '', value));
        }
        const note = node('div', 'reader-header-note');
        note.append(node('span', '', rows.length
            ? '仅展示网关收到并保存的字段。客户端标识可能经转发修改。'
            : '这条历史记录没有可显示的请求头。'));
        if (rows.length) note.append(copyButton('复制请求头', () => rows.map(row => row.join(': ')).join('\n')));
        section.replaceChildren(summary, note, table);
    }


    function mount(section, raw, request) {
        raw = raw == null ? '' : typeof raw === 'string' ? raw : JSON.stringify(raw);
        const title = request ? '请求体' : '响应体';
        const header = node('div', 'reader-header');
        const heading = node('h3');
        heading.append(icon(request ? 'up' : 'down'), title);
        header.append(heading);
        const body = node('div', 'reader-viewport');
        body.tabIndex = 0;
        body.setAttribute('aria-label', title + '内容');
        section.replaceChildren(header, body);
        let data;
        try { data = decode(raw, request); }
        catch { body.append(node('pre', 'reader-code', raw)); return; }
        const count = request ? data.messages.length + ' 条消息' : data.streamCount ? '流式' : '非流式';
        if (data.messages.length) header.append(node('span', 'reader-count', count));

        const controls = node('div', 'reader-modes');
        controls.setAttribute('role', 'group');
        controls.setAttribute('aria-label', title + '视图');
        let reading;
        const modes = ['阅读'];
        if (data.json !== undefined) modes.push('JSON');
        if (raw && raw !== '无') modes.push('原文');
        function select(mode) {
            for (const btn of controls.children) btn.setAttribute('aria-pressed', btn.textContent === mode);
            if (mode === '阅读') {
                reading ??= readView(data, raw, request);
                body.replaceChildren(reading);
            } else {
                const code = node('pre', 'reader-raw code-block');
                const formatted = mode === 'JSON' ? pretty(data.json, false) : raw;
                if (mode === 'JSON' && formatted.length < 65536) code.innerHTML = syntaxHighlight(formatted);
                else code.textContent = formatted;
                body.replaceChildren(code);
            }
            body.scrollTop = 0;
        }
        if (modes.length > 1) {
            for (const mode of modes) controls.append(button(mode, '', () => select(mode)));
            header.append(controls, copyButton('复制' + title + '原文', () => raw));
        }
        try { select('阅读'); }
        catch { select('原文'); }
    }
    return { decode, mount, promptText, requestInfo, mountHeaders };
})();

if (typeof module !== 'undefined') module.exports = BodyReader;
