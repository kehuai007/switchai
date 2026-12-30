// Model names are upstream IDs. Keep a separate draft for each provider form.
const ModelProfiles = (() => {
    const editors = new WeakMap();
    const types = {text:'文本', image:'图片', audio:'音频', video:'视频', file:'文件'};
    const groups = {input_modalities:'输入能力', output_modalities:'输出能力'};
    const limits = {context_window:'上下文窗口', max_input_tokens:'最大输入', max_output_tokens:'最大输出'};
    const defaultWindow = 256 * 1024;
    const presets = [1,2,4,8,16,32,64,96,128,192,200,256,384,512,1024,2048,4096].map(n => n * 1024);
    const exact = n => n.toLocaleString('en-US');
    function short(n) {
        if (!presets.includes(n)) return exact(n);
        if (n % 1048576 === 0) return n / 1048576 + 'M';
        if (n % 1024 === 0) return n / 1024 + 'K';
        return exact(n);
    }
    function describe(profile = {}) {
        const parts = [];
        for (const [key, name] of Object.entries(groups)) {
            if (profile[key]?.length) parts.push(name.slice(0,2) + ' ' + profile[key].map(t => types[t]).join('、'));
        }
        for (const [key, name] of Object.entries(limits)) {
            if (profile[key]) parts.push(name + ' ' + short(profile[key]));
        }
        if (profile.no_tools) parts.push('无工具');
        if (profile.no_stream) parts.push('非流式');
        return parts.join(' · ');
    }
    function validate(profile) {
        for (const [key,name] of Object.entries(groups)) {
            if (profile[key]?.length === 0) return name + '至少勾选一项';
        }
        for (const [key,name] of Object.entries(limits)) {
            if (!(key in profile)) continue;
            const n = profile[key];
            if (!Number.isInteger(n) || n < 1 || n > 2147483647) return name + '须为 1 至 2,147,483,647 的整数';
            if (profile.context_window && n > profile.context_window) return name + '不能超过上下文窗口';
        }
        return '';
    }
    // Reference profiles reviewed 2026-12-30. Aliases inherit only the
    // published reference of the base ID, never a guessed channel limit.
    function reference(model) {
        const raw = model.toLowerCase();
        const id = raw.split('/').pop().replace(/-sub$/, '');
        const k = 1024, m = 1024 * k;
        function info(source, input, window, output, maxInput, media = ['text'], flags = {}) {
            const settings = {input_modalities:['text',...input], output_modalities:media, ...flags};
            if (window) settings.context_window = window;
            if (output) settings.max_output_tokens = output;
            if (maxInput) settings.max_input_tokens = maxInput;
            return {source, alias:raw !== id, settings};
        }
        const image = ['image'], video = ['image','video'], docs = [...video,'file'];
        if (/^glm-5\.(3-flash(?:x(?:-legal)?)?|4)$/.test(id)) return info('glm-vision',docs,m,128*k);
        if (/^glm-5\.[23]$/.test(id)) return info('glm',[],m,128*k);
        if (/^glm-(?:4\.[67]|5(?:-turbo|\.1)?)$/.test(id)) return info('glm',[],200*k,128*k);
        if (/^glm-4\.5(?:-air)?$/.test(id)) return info('glm',[],128*k,96*k);
        if (['qwen4-max','qwen3.8-flash','qwen3.8-max','qwen3.7-max','qwen3.7-plus'].includes(id)) {
            return info('qwen',id==='qwen3.7-max' ? [] : video,1000000,131072,991808);
        }
        if (/^minimax-m(?:3|3\.1-flash|4)(?:-highspeed)?$/.test(id)) return info('minimax',video,1000000);
        if (/^deepseek-(?:flash|v4-flash(?:-vision-exp)?|v4-pro)$/.test(id)) {
            return info('deepseek',id==='deepseek-v4-pro' ? [] : image,m,384*k);
        }
        if (/^gpt-(?:5\.6-(?:luna|sol|terra)|6-(?:sol|luna|astra)|6\.1-(?:sol|terra)|6\.2-(?:sol|astra)|6\.3-astra)$/.test(id)) {
            return info('openai',image,1050000,128000,/^gpt-6\.[23]/.test(id) ? 922000 : 0);
        }
        if (/^gpt-image-2(?:\.[56]-(?:flare|sunburst))?$/.test(id)) {
            return info('gpt-image',image,0,0,0,['image'],{no_tools:true,no_stream:true});
        }
        if (/^claude-(?:sonnet-(?:4-6|5(?:-5)?)|opus-5-5|fable-5(?:-[12])?)$/.test(id)) return info('claude',['image','file'],m,128*k);
        if (/^gemini-4-(?:argon|hydrogen|neon|carbon)$/.test(id)) return info('gemini',['image','audio','video','file'],m,64*k);
        if (/^gemini-3\.(?:8-flash|1-(?:pro-preview|flash-lite))$/.test(id)) {
            return info('gemini',['image','audio','video','file'],m,64*k,m);
        }
        if (/^gemini-(?:2\.5-flash|3-pro|3\.1-flash)-image(?:-preview)?$/.test(id)) {
            const flash = id.startsWith('gemini-3.1');
            const input = (flash ? 128 : 64)*k;
            // 2.5 Flash Image has different limits on AI Studio and Cloud.
            return info('gemini-image',flash ? docs : image,id.startsWith('gemini-2.5') ? 0 : input,32*k,input,['text','image']);
        }
        if (/^text-embedding-(?:3-(?:large|small)|ada-002)$/.test(id)) {
            return info('openai',[],0,0,8*k,['text'],{no_tools:true,no_stream:true});
        }
        if (id==='grok-4.7') return info('grok',image,500000);
        if (/^kimi-k3\.1-pro(?:-highspeed)?$/.test(id)) return info('kimi',video,1000000);
        if (id==='doubao-seed-evolving') return info('doubao',['image','audio','video'],m,256*k,m);
        return null;
    }

    // These are editable suggestions, never a capability probe. Match explicit
    // media/size markers before family names, including namespaced aliases.
    function suggest(model, imageTarget = false) {
        const known = reference(model);
        if (known) {
            const profile = known.settings;
            if (imageTarget && !profile.input_modalities.includes('image')) profile.input_modalities.push('image');
            return profile;
        }
        const id = model.toLowerCase().split('/').pop();
        const input = new Set(['text']), output = new Set(['text']);
        const imageGen = /^(?:gpt-image|dall-e|mj-|(?:doubao-)?seedream|flux-)|^gemini-.*-image(?:-|$)/.test(id);
        const videoGen = /^(?:veo[-.]|sora[-.]|(?:doubao-)?seedance)/.test(id);
        const audioGen = /(?:^|[-_.])(?:tts|speech)(?:[-_.]|$)/.test(id);
        const audioIn = /(?:^|[-_.])(?:asr|whisper|transcribe)(?:[-_.]|$)/.test(id);
        const embedding = /(?:^|[-_.])(?:embedding|embed|rerank)(?:[-_.]|$)/.test(id);
        const vision = /(?:^|[-_.])(?:vision|vlm?|multimodal|image|omni|[0-9]+v)(?:[-_.]|$)/.test(id)
            || /^(?:gpt-(?:4o|4[.]1|[5-9])|claude-(?:[345]|opus|sonnet|haiku|fable)|grok-[34]|kimi-k[23]|minimax-m[34]|doubao-seed-|tripo-)/.test(id);
        if (imageTarget || !embedding && (vision || imageGen || videoGen)) input.add('image');
        if (!embedding && (/^gemini-/.test(id) || /(?:^|-)omni(?:-|$)/.test(id))) {
            for (const type of ['image','audio','video','file']) input.add(type);
        }
        if (audioIn || /(?:^|-)audio(?:-|$)/.test(id)) input.add('audio');
        if (/(?:^|-)video(?:-|$)/.test(id)) input.add('video');
        if (/(?:^|-)(?:pdf|document)(?:-|$)/.test(id)) input.add('file');
        if (/^(?:mj-|(?:doubao-)?seedream)/.test(id) || videoGen || audioGen) output.delete('text');
        if (imageGen) output.add('image');
        if (videoGen) output.add('video');
        if (audioGen || /(?:^|-)audio(?:-|$)/.test(id)) output.add('audio');
        const profile = {input_modalities:[...input], output_modalities:[...output]};
        if (embedding || audioGen || audioIn || videoGen || /^(?:mj-|tripo-|(?:doubao-)?seedream)/.test(id)) {
            profile.no_tools = true;
            profile.no_stream = true;
        }
        const size = id.match(/(?:^|[-_.])(\d{1,4})([km])(?:[-_.]|$)/);
        if (size) {
            const tokens = Number(size[1]) * (size[2]==='m' ? 1048576 : 1024);
            if (presets.includes(tokens)) profile.context_window = tokens;
        }
        return profile;
    }

    function initial(name, caps = {}, imageTarget = false) {
        const saved = Object.prototype.hasOwnProperty.call(caps.models || {}, name) && caps.models[name];
        const p = saved ? JSON.parse(JSON.stringify(saved)) : suggest(name, imageTarget);
        if (caps.text_only || p.text_only) {
            p.input_modalities = ['text'];
            delete p.text_only;
        }
        if (caps.no_tools) p.no_tools = true;
        if (caps.no_stream) p.no_stream = true;
        // A blank saved value may be intentional. Only prefill new rows.
        if (!saved && !p.context_window) p.context_window = defaultWindow;
        return p;
    }

    const columns = {
        input_modalities: types,
        output_modalities: {text:'文本',image:'图片',audio:'音频',video:'视频'},
        features: {tools:'工具',stream:'流式'}
    };
    const labels = {...groups, features:'调用能力'};
    function options(key, header) {
        return Object.entries(columns[key]).map(([kind,label]) => header
            ? `<span>${label}</span>`
            : `<label><input type="checkbox" value="${kind}" aria-label="${labels[key]} · ${label}"><span>${label}</span></label>`
        ).join('');
    }
    function group(key, header = false) {
        const tag = header ? 'div' : 'fieldset';
        const title = header ? 'b' : 'legend';
        return `<${tag} data-group="${key}"><${title}>${labels[key]}</${title}><div>${options(key,header)}</div></${tag}>`;
    }
    function limit(key,label) {
        return `<div class="profile-limit">
            <label><span>${label}</span><select data-setting="${key}" aria-label="${label}">
                <option value="">未设置</option>
                ${presets.map(n=>`<option value="${n}">${short(n)}</option>`).join('')}
                <option value="custom">自定义…</option>
            </select></label>
            <input hidden data-exact="${key}" aria-label="自定义${label}" type="text" inputmode="numeric" placeholder="Token 数">
        </div>`;
    }

    function bindLimit(cell, profile, ref, feedback) {
        const select = cell.querySelector('select');
        const input = cell.querySelector('input');
        const key = select.dataset.setting;
        const value = profile[key];
        // Show the actual number even when it doesn't match a preset.
        if (Number.isInteger(value) && value > 0 && !presets.includes(value)) {
            select.add(new Option(exact(value), String(value)),select.options.length - 1);
        }
        const editing = value != null && (!Number.isInteger(value) || value <= 0);
        select.value = editing ? 'custom' : String(value ?? '');
        input.value = String(value ?? '');

        function display() {
            const n = profile[key];
            const fallback = key === 'context_window' && !ref?.settings.context_window && n === defaultWindow;
            input.hidden = select.value !== 'custom';
            cell.classList.toggle('is-empty', !select.value);
            cell.classList.toggle('is-default',fallback);
            select.title = limits[key] + (Number.isInteger(n) ? ' · ' + exact(n) + ' Token' : ' · 未设置')
                + (fallback ? '（默认窗口）' : '');
        }
        select.onchange = () => {
            if (select.value === 'custom') {
                input.value = String(profile[key] ?? '');
                input.hidden = false;
                input.focus();
                input.select();
            } else if (select.value) {
                profile[key] = Number(select.value);
            } else {
                delete profile[key];
            }
            display();
            feedback();
        };
        input.oninput = () => {
            const raw = input.value.trim();
            if (!raw) delete profile[key];
            else profile[key] = /^\d+$/.test(raw) ? Number(raw) : raw;
            display();
            feedback();
        };
        display();
    }

    function mount(form, caps = {}, selected, imageTargets = new Set()) {
        const panel = form.querySelector('.model-profiles');
        const drafts = new Map(), elements = new Map();
        const saved = Object.keys(caps.models || {});
        const header = Object.keys(columns).map(key => group(key,true)).join('');
        panel.innerHTML = `<div class="profile-toolbar">
                <h3>模型能力 <small></small></h3>
                <input type="search" class="profile-search" placeholder="搜索模型名称" aria-label="搜索模型名称">
            </div>
            <p class="profile-help">逐行勾选支持的能力。默认勾选文本，其他能力参考公开规格和模型名预选。保存后生效。</p>
            <div class="profile-list">
                <div class="profile-line profile-head" aria-hidden="true">
                    <b>模型名称</b>${header}${Object.values(limits).map(label=>`<b>${label}</b>`).join('')}
                </div>
                <div class="profile-rows"></div>
                <p class="profile-empty"></p>
            </div>
            <p class="profile-help profile-foot">浅绿色的 256K 为默认窗口。最大输入、最大输出未明确时留空。三列均可自定义，仅供展示和查询。1K = 1,024，1M = 1,048,576。</p>`;
        const $ = sel => panel.querySelector(sel);
        const search = $('.profile-search'), rows = $('.profile-rows');
        const template = document.createElement('template');
        template.innerHTML = `<div class="profile-line">
                <div class="profile-name">
                    <div><strong></strong><small></small></div>
                    <button type="button" class="profile-reset" aria-label="恢复推荐能力" title="恢复推荐能力，保留三项 Token 设置">
                        <svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                            <path d="M3 11a9 9 0 1 1 2 7M3 4v7h7"/>
                        </svg>
                    </button>
                </div>
                ${Object.keys(columns).map(key=>group(key)).join('')}
                ${Object.entries(limits).map(([key,label])=>limit(key,label)).join('')}
            </div>
            <p role="alert" class="profile-error"></p>`;

        function makeRow(name, listed) {
            const imageTarget = imageTargets.has(name);
            if (!drafts.has(name)) drafts.set(name,initial(name,caps,imageTarget));
            const profile = drafts.get(name);
            const row = document.createElement('section');
            row.className = 'profile-row';
            row.dataset.listed = String(listed);
            row.setAttribute('aria-label',name);
            row.append(template.content.cloneNode(true));
            const title = row.querySelector('strong');
            title.textContent = name;
            const ref = reference(name);
            const origin = ref ? (ref.alias ? '按基础型号参考' : '参考公开规格') : '按名称推断';
            title.title = name + ' · ' + origin + '，以实际接入为准';
            const marker = row.querySelector('small');
            const error = row.querySelector('.profile-error');
            const inputs = row.querySelectorAll('input[type=checkbox]');
            function mark() {
                marker.textContent = !listed ? '列表外' : imageTarget ? '图片兜底' : ref && !ref.alias ? '' : origin;
                marker.hidden = !marker.textContent;
            }
            function refreshFlags() {
                for (const input of inputs) {
                    const key = input.closest('[data-group]').dataset.group;
                    input.checked = key === 'features' ? !profile['no_'+input.value] : !!profile[key]?.includes(input.value);
                }
            }
            function feedback() {
                error.textContent = validate(profile);
                row.classList.toggle('has-error',!!error.textContent);
            }
            for (const cell of row.querySelectorAll('.profile-limit')) {
                bindLimit(cell,profile,ref,feedback);
            }
            row.querySelector('.profile-reset').onclick = () => {
                const defaults = suggest(name,imageTarget);
                for (const key of [...Object.keys(groups),'no_tools','no_stream']) {
                    if (key in defaults) profile[key] = defaults[key];
                    else delete profile[key];
                }
                refreshFlags();
                feedback();
            };
            row.onchange = event => {
                const box = event.target;
                if (box.type !== 'checkbox') return;
                const group = box.closest('[data-group]');
                const key = group.dataset.group;
                if (key === 'features') {
                    if (box.checked) delete profile['no_'+box.value];
                    else profile['no_'+box.value] = true;
                } else {
                    profile[key] = Array.from(group.querySelectorAll('input:checked'),v=>v.value);
                }
                feedback();
            };
            mark();
            refreshFlags();
            feedback();
            return row;
        }

        function filter() {
            const query = search.value.trim().toLowerCase();
            let count = 0;
            for (const [name,row] of elements) {
                row.hidden = !name.toLowerCase().includes(query);
                if (!row.hidden) count++;
            }
            $('h3 small').textContent = query ? count + ' / ' + elements.size : count + ' 个';
            $('.profile-empty').textContent = count ? '' : elements.size ? '没有匹配的模型' : '填写或自动获取模型后，在此逐个配置。';
            $('.profile-head').hidden = !count;
            $('.profile-foot').hidden = !count;
            $('.profile-list').scrollTop = 0;
        }
        function focusRow(name) {
            const row = elements.get(name);
            if (!row) return;
            if (row.hidden) { search.value = ''; filter(); }
            rows.querySelector('.is-selected')?.classList.remove('is-selected');
            row.classList.add('is-selected');
            requestAnimationFrame(() => {
                row.scrollIntoView({block:'center'});
                const message = row.querySelector('.profile-error').textContent;
                const field = Object.entries(limits).find(([,label]) => message.startsWith(label));
                const target = field ? row.querySelector('[data-setting="'+field[0]+'"]').closest('.profile-limit') : row;
                const control = target.querySelector('input[data-exact]:not([hidden])') || target.querySelector('select');
                control.focus({preventScroll:true});
            });
        }
        function refresh() {
            const names = new Set(form.elements.model.value.split(';').map(v=>v.trim()).filter(Boolean));
            const all = new Set([...names,...saved]);
            const fragment = document.createDocumentFragment();
            // Typing a single name should not rebuild hundreds of preset menus.
            const previous = new Map(elements);
            elements.clear();
            for (const name of all) {
                const listed = names.has(name);
                const old = previous.get(name);
                const row = old?.dataset.listed === String(listed) ? old : makeRow(name,listed);
                elements.set(name,row);
                fragment.append(row);
            }
            rows.replaceChildren(fragment);
            filter();
        }
        form.elements.model.oninput = refresh;
        search.oninput = filter;
        search.onkeydown = e => { if (e.key==='Enter') e.preventDefault(); };
        editors.set(form,{
            read: () => Object.fromEntries(Array.from(elements.keys(),name=>[name,drafts.get(name)])),
            check() {
                for (const name of elements.keys()) {
                    const p = drafts.get(name);
                    if (validate(p)) {
                        focusRow(name);
                        return false;
                    }
                }
                return true;
            }
        });
        refresh();
        if (selected) focusRow(selected);
    }
    return {mount, describe, validate, suggest, reference, initial, valid:form=>editors.get(form).check(),
        read:form=>editors.get(form).read()};
})();
if (typeof module !== 'undefined') module.exports=ModelProfiles;
