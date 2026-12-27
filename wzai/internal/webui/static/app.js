/* wzai Go 版内嵌控制台前端逻辑（原生 JS，无构建步骤）。 */
(function () {
  'use strict';

  const TOKEN_KEY = 'wzai_webui_token';
  let token = sessionStorage.getItem(TOKEN_KEY) || '';
  let logSocket = null;
  let currentTab = 'overview';
  let chat = { sessionId: null, page: 1, pageSize: 50, total: 0 };
  let mcpState = { servers: [] };

  // ---------------- 通用请求 ----------------

  function api(method, url, body) {
    const opts = { method, headers: { 'Accept': 'application/json' } };
    if (token) opts.headers['Authorization'] = 'Bearer ' + token;
    if (body !== undefined && body !== null) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body);
    }
    return fetch(url, opts).then(async function (resp) {
      if (resp.status === 401) {
        showLogin();
        throw new Error('未登录或令牌过期');
      }
      const text = await resp.text();
      let data = text ? JSON.parse(text) : null;
      if (!resp.ok) {
        const msg = (data && data.message) || resp.statusText;
        const err = new Error(msg);
        err.status = resp.status;
        err.payload = data;
        throw err;
      }
      return data;
    });
  }

  function el(id) { return document.getElementById(id); }

  function fmt(n) {
    if (n === null || n === undefined) return '–';
    if (typeof n === 'number') return n.toLocaleString();
    return String(n);
  }

  function fmtCost(n) {
    if (!n) return '0';
    return '$' + n.toFixed(4);
  }

  function esc(s) {
    if (s === null || s === undefined) return '';
    return String(s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }

  function setMsg(id, text, ok) {
    const box = el(id);
    if (!box) return;
    box.textContent = text || '';
    box.className = 'msg' + (ok ? ' ok' : '');
  }

  // ---------------- 认证 ----------------

  function showLogin() {
    token = '';
    sessionStorage.removeItem(TOKEN_KEY);
    document.querySelectorAll('.panel').forEach(function (p) {
      p.classList.remove('active');
    });
    el('panel-login').classList.add('active');
    el('auth-state').textContent = '未登录';
    const input = el('token-input');
    if (input) input.focus();
  }

  function doLogin() {
    const value = el('token-input').value.trim();
    if (!value) { setMsg('login-msg', '请输入令牌'); return; }
    api('POST', '/api/auth/login', { token: value }).then(function (data) {
      token = value;
      sessionStorage.setItem(TOKEN_KEY, token);
      el('auth-state').textContent = '已登录';
      el('panel-login').classList.remove('active');
      el('panel-' + currentTab).classList.add('active');
      loadTab(currentTab);
      setMsg('login-msg', '登录成功', true);
    }).catch(function (err) {
      setMsg('login-msg', err.message || '登录失败');
    });
  }

  function doLogout() {
    api('POST', '/api/auth/logout').catch(function () {}).finally(function () {
      showLogin();
    });
  }

  function checkAuth() {
    api('GET', '/api/auth/status').then(function (data) {
      if (data.authenticated) {
        el('auth-state').textContent = '已登录';
        el('panel-login').classList.remove('active');
        el('panel-' + currentTab).classList.add('active');
        loadTab(currentTab);
      } else {
        showLogin();
      }
    }).catch(function () { showLogin(); });
  }

  // ---------------- Tab 切换 ----------------

  function switchTab(name) {
    currentTab = name;
    document.querySelectorAll('.panel').forEach(function (p) {
      p.classList.remove('active');
    });
    document.querySelectorAll('.tab').forEach(function (t) {
      t.classList.toggle('active', t.dataset.tab === name);
    });
    const panel = el('panel-' + name);
    if (panel) panel.classList.add('active');
    loadTab(name);
  }

  function loadTab(name) {
    switch (name) {
      case 'overview': loadOverview(); break;
      case 'chat': loadSessions(); break;
      case 'config': loadConfig(); loadToolLevels(); loadSchema(); break;
      case 'model': loadModel(); break;
      case 'plugin': loadPlugins(); loadMCP(); break;
      case 'memory': loadMemoryStats(); break;
      case 'emoji': loadEmojiSummary(); loadEmoji(); loadExpressions(); loadJargons(); break;
      case 'logs': loadLogsRecent(); openLogSocket(); break;
      case 'delivery': loadDelivery(); loadResumable(); break;
    }
  }

  // ---------------- 概览 ----------------

  function loadOverview() {
    api('GET', '/api/statistics/overview').then(function (d) {
      el('ov-messages').textContent = fmt(d.messages);
      el('ov-replies').textContent = fmt(d.replies);
      el('ov-requests').textContent = fmt(d.model_requests);
      el('ov-tokens').textContent = fmt(d.total_tokens);
      el('ov-cost').textContent = fmtCost(d.total_cost);
      el('ov-latency').textContent = d.avg_response_time ? d.avg_response_time.toFixed(2) : '–';
      el('version-badge').textContent = 'v' + (d.version || '');
      const sys = [
        ['运行时长', d.uptime_seconds ? d.uptime_seconds.toFixed(0) + 's' : '–'],
        ['启动时间', d.started_at || '–'],
        ['Go 版本', d.go_version || '–'],
        ['数据库', d.db_path || '–'],
        ['实例目录', d.instance_dir || '–'],
        ['监听', d.http_addr || '–'],
      ];
      el('ov-system').innerHTML = sys.map(function (kv) {
        return '<div><b>' + esc(kv[0]) + '</b> ' + esc(kv[1]) + '</div>';
      }).join('');
    }).catch(function (err) { el('ov-system').textContent = err.message; });
    api('GET', '/api/statistics/model?days=30').then(function (d) {
      const tbody = el('ov-model-table').querySelector('tbody');
      tbody.innerHTML = (d.models || []).map(function (m) {
        return '<tr><td>' + esc(m.model_name) + '</td><td>' + fmt(m.request_count) + '</td><td>' +
          fmt(m.prompt_tokens) + '</td><td>' + fmt(m.completion_tokens) + '</td><td>' + fmtCost(m.cost) +
          '</td><td>' + (m.avg_response_time ? m.avg_response_time.toFixed(2) : '–') + '</td></tr>';
      }).join('');
    }).catch(function () {});
    api('GET', '/api/news').then(function (d) {
      const items = (d && d.items) || [];
      if (items.length === 0) { el('ov-news').textContent = '暂无资讯'; return; }
      el('ov-news').innerHTML = items.slice(0, 5).map(function (it) {
        return '<div><a href="' + esc(it.url) + '" target="_blank" rel="noopener">' + esc(it.title) + '</a></div>';
      }).join('');
    }).catch(function (err) { el('ov-news').textContent = err.message; });
  }

  // ---------------- 聊天 ----------------

  function loadSessions() {
    api('GET', '/api/chat/sessions?limit=200').then(function (d) {
      const list = el('session-list');
      list.innerHTML = (d.sessions || []).map(function (s) {
        const active = s.session_id === chat.sessionId ? ' active' : '';
        return '<li class="' + active + '" data-id="' + esc(s.session_id) + '">' +
          '<div class="name">' + esc(s.name) + '</div>' +
          '<div class="meta">' + esc(s.chat_type) + ' · ' + esc(s.platform) + '</div></li>';
      }).join('');
      list.querySelectorAll('li').forEach(function (li) {
        li.addEventListener('click', function () {
          selectSession(li.dataset.id, li.querySelector('.name').textContent);
        });
      });
    }).catch(function (err) { el('chat-title').textContent = err.message; });
  }

  function selectSession(id, name) {
    chat.sessionId = id;
    chat.page = 1;
    el('chat-title').textContent = name || id;
    loadMessages();
    document.querySelectorAll('#session-list li').forEach(function (li) {
      li.classList.toggle('active', li.dataset.id === id);
    });
  }

  function loadMessages() {
    if (!chat.sessionId) return;
    const url = '/api/chat/messages?session_id=' + encodeURIComponent(chat.sessionId) +
      '&page=' + chat.page + '&page_size=' + chat.pageSize;
    api('GET', url).then(function (d) {
      chat.total = d.total;
      const box = el('message-list');
      box.innerHTML = (d.messages || []).map(function (m) {
        const isSelf = m.reply_to !== null && m.reply_to !== undefined;
        return '<div class="msg-item' + (isSelf ? ' self' : '') + '">' +
          '<div class="head">' + esc(m.user_nickname || m.user_id) + ' · ' + esc(m.timestamp) + '</div>' +
          '<div class="body">' + esc(m.text || m.message_id) + '</div></div>';
      }).join('');
      box.scrollTop = box.scrollHeight;
      el('chat-pager').textContent = '第 ' + d.page + ' 页 / 共 ' + Math.max(1, Math.ceil(d.total / chat.pageSize)) + ' 页';
    }).catch(function (err) { el('message-list').textContent = err.message; });
  }

  function sendMessage() {
    if (!chat.sessionId) { alert('请先选择会话'); return; }
    const input = el('chat-send-input');
    const text = input.value.trim();
    if (!text) return;
    api('POST', '/api/chat/session/' + encodeURIComponent(chat.sessionId) + '/send', { text: text })
      .then(function (data) {
        input.value = '';
        setTimeout(loadMessages, 800);
      }).catch(function (err) { alert('发送失败：' + err.message); });
  }

  // ---------------- 配置 ----------------

  let lastConfig = null;

  function loadConfig() {
    api('GET', '/api/config').then(function (d) {
      lastConfig = d.config;
      el('config-json').value = JSON.stringify(d.config, null, 2);
      const sections = Object.keys(d.config || {});
      const sel = el('config-section');
      sel.innerHTML = sections.map(function (s) { return '<option>' + esc(s) + '</option>'; }).join('');
      el('version-badge').textContent = 'v' + (d.version || '');
    }).catch(function (err) { setMsg('config-msg', err.message); });
  }

  function loadSchema() {
    api('GET', '/api/config/schema').then(function (d) {
      el('config-schema').textContent = JSON.stringify(d.sections, null, 2);
    }).catch(function (err) { el('config-schema').textContent = err.message; });
  }

  function saveConfigAll() {
    let cfg;
    try { cfg = JSON.parse(el('config-json').value); }
    catch (e) { setMsg('config-msg', 'JSON 解析失败：' + e.message); return; }
    api('PATCH', '/api/config', cfg).then(function (d) {
      setMsg('config-msg', '已保存 ' + (d.applied ? d.applied.length : 0) + ' 项', true);
    }).catch(function (err) { setMsg('config-msg', err.message); });
  }

  function patchByPath() {
    const path = el('config-path').value.trim();
    const raw = el('config-value').value.trim();
    if (!path) { setMsg('config-msg', '请输入点号路径'); return; }
    let value;
    try { value = raw ? JSON.parse(raw) : null; }
    catch (e) { value = raw; }
    api('PATCH', '/api/config', { path: path, value: value }).then(function (d) {
      setMsg('config-msg', '已修改 ' + d.applied.join(', '), true);
    }).catch(function (err) { setMsg('config-msg', err.message); });
  }

  // ---------------- 工具权限级别（security.tool_levels 可视化编辑） ----------------

  // TOOL_LEVELS_HELP 是权限编辑器的口径说明（必须显示在页面上，
  // 尤其要讲清「模型看到的是可达名，登记用的是权限键」）。
  const TOOL_LEVELS_HELP = '这里编辑 security.tool_levels（写入 bot_config.toml，启动与热重载生效）。' +
    '键是权限判定键：内置工具用工具名（如 run_command），MCP 工具必须用完整权限键 <server>__<tool> —— ' +
    '模型看到的通常是可达名（裸名或消歧名），照可达名登记不会生效。级别：open / operator / admin；' +
    '删除某行后保存即回退到内置或运行时动态登记的默认级别。';

  const TOOL_LEVEL_VALUES = ['open', 'operator', 'admin'];
  let toolLevels = {};

  function loadToolLevels() {
    el('tool-levels-help').textContent = TOOL_LEVELS_HELP;
    api('GET', '/api/config?section=security').then(function (d) {
      const cfg = (d && d.config) || {};
      const raw = cfg.tool_levels || {};
      const next = {};
      Object.keys(raw).forEach(function (k) { next[k] = String(raw[k] || '').toLowerCase(); });
      toolLevels = next;
      renderToolLevels();
      setMsg('tool-levels-msg', '已读取 ' + Object.keys(toolLevels).length + ' 条覆盖项', true);
    }).catch(function (err) { setMsg('tool-levels-msg', err.message); });
  }

  function toolLevelOptions(selected) {
    return TOOL_LEVEL_VALUES.map(function (v) {
      return '<option value="' + v + '"' + (v === selected ? ' selected' : '') + '>' + v + '</option>';
    }).join('');
  }

  function renderToolLevels() {
    const tbody = el('tool-levels-table').querySelector('tbody');
    const keys = Object.keys(toolLevels).sort();
    if (keys.length === 0) {
      tbody.innerHTML = '<tr><td colspan="3" class="empty">暂无覆盖项（全部工具使用内置/动态默认级别）</td></tr>';
      return;
    }
    tbody.innerHTML = keys.map(function (k) {
      return '<tr><td><code>' + esc(k) + '</code></td>' +
        '<td><select data-level-key="' + esc(k) + '">' + toolLevelOptions(toolLevels[k]) + '</select></td>' +
        '<td><button class="small" data-level-remove="' + esc(k) + '">移除</button></td></tr>';
    }).join('');
    tbody.querySelectorAll('select[data-level-key]').forEach(function (sel) {
      sel.addEventListener('change', function () { toolLevels[sel.dataset.levelKey] = sel.value; });
    });
    tbody.querySelectorAll('button[data-level-remove]').forEach(function (btn) {
      btn.addEventListener('click', function () {
        delete toolLevels[btn.dataset.levelRemove];
        renderToolLevels();
      });
    });
  }

  function addToolLevel() {
    const key = el('tool-level-add-key').value.trim();
    const level = el('tool-level-add-level').value;
    if (!key) { setMsg('tool-levels-msg', '请输入工具名或权限键'); return; }
    if (TOOL_LEVEL_VALUES.indexOf(level) < 0) { setMsg('tool-levels-msg', '级别必须是 open/operator/admin'); return; }
    toolLevels[key] = level;
    el('tool-level-add-key').value = '';
    renderToolLevels();
  }

  function saveToolLevels() {
    // 整张 map 走既有的配置补丁接口：删除某行 = 保存一个不再包含该键的完整 map。
    api('PATCH', '/api/config', { path: 'security.tool_levels', value: toolLevels }).then(function () {
      setMsg('tool-levels-msg', '已保存工具权限级别（热重载生效）', true);
    }).catch(function (err) { setMsg('tool-levels-msg', err.message); });
  }

  // ---------------- 模型 ----------------

  function loadModel() {
    api('GET', '/api/model').then(function (d) {
      const cfg = d.config || {};
      const provBody = el('provider-table').querySelector('tbody');
      provBody.innerHTML = (cfg.api_providers || []).map(function (p) {
        return '<tr><td>' + esc(p.name) + '</td><td>' + esc(p.base_url) + '</td><td>' + esc(p.client_type) +
          '</td><td>' + esc(p.auth_type) + '</td><td><button class="small" data-test="' + esc(p.name) + '">测试</button></td></tr>';
      }).join('');
      provBody.querySelectorAll('button[data-test]').forEach(function (btn) {
        btn.addEventListener('click', function () { testProvider(btn.dataset.test); });
      });
      const modelBody = el('model-table').querySelector('tbody');
      modelBody.innerHTML = (cfg.models || []).map(function (m) {
        return '<tr><td>' + esc(m.name) + '</td><td>' + esc(m.model_identifier) + '</td><td>' + esc(m.model_type) +
          '</td><td>' + esc(m.api_provider) + '</td><td>' + (m.visual ? '是' : '否') +
          '</td><td>' + fmt(m.price_in) + ' / ' + fmt(m.price_out) + '</td></tr>';
      }).join('');
      const tasks = cfg.model_task_config || {};
      const taskBody = el('task-table').querySelector('tbody');
      taskBody.innerHTML = Object.keys(tasks).map(function (k) {
        const t = tasks[k];
        return '<tr><td>' + esc(k) + '</td><td>' + esc((t.model_list || []).join(', ')) + '</td><td>' +
          esc(t.selection_strategy) + '</td><td>' + fmt(t.temperature) + '</td><td>' + fmt(t.max_tokens) + '</td></tr>';
      }).join('');
    }).catch(function (err) { el('provider-table').querySelector('tbody').textContent = err.message; });
  }

  function testProvider(name) {
    api('POST', '/api/model/providers/' + encodeURIComponent(name) + '/test').then(function (d) {
      alert('连接成功，可用模型 ' + d.count + ' 个：\n' + (d.models || []).slice(0, 20).join('\n'));
    }).catch(function (err) { alert('连接失败：' + err.message); });
  }

  // ---------------- 插件 / MCP ----------------

  function loadPlugins() {
    api('GET', '/api/plugins').then(function (d) {
      const tbody = el('plugin-table').querySelector('tbody');
      tbody.innerHTML = (d.plugins || []).map(function (p) {
        const enabled = p.enabled ? '已启用' : '已禁用';
        const btn = p.enabled
          ? '<button class="small" data-disable="' + esc(p.id) + '">禁用</button>'
          : '<button class="small" data-enable="' + esc(p.id) + '">启用</button>';
        return '<tr><td>' + esc(p.id) + '</td><td>' + esc(p.name) + '</td><td>' + esc(p.version) +
          '</td><td>' + enabled + '</td><td>' + esc(p.status || '') + '</td><td>' + btn + '</td></tr>';
      }).join('');
      tbody.querySelectorAll('button[data-enable]').forEach(function (b) {
        b.addEventListener('click', function () { togglePlugin(b.dataset.enable, true); });
      });
      tbody.querySelectorAll('button[data-disable]').forEach(function (b) {
        b.addEventListener('click', function () { togglePlugin(b.dataset.disable, false); });
      });
    }).catch(function (err) { el('plugin-table').querySelector('tbody').textContent = err.message; });
  }

  function togglePlugin(id, enable) {
    api('POST', '/api/plugins/' + encodeURIComponent(id) + '/' + (enable ? 'enable' : 'disable'))
      .then(function () { loadPlugins(); })
      .catch(function (err) { alert(err.message); });
  }

  function loadMCP() {
    api('GET', '/api/mcp').then(function (d) {
      const cfg = d.config || {};
      const status = d.status || {};
      // ⚠️ config 段与 status 段的键名**曾经**不一样：
      //   config 段来自 internal/config 的结构体 ⇒ 现在统一用 **snake_case**
      //   （结构体带 json tag 了 ✓；兼容期内接口仍同时给老键，但前端只读新键 ✓
      //   ⇒ 兼容期结束后前端不用再改 ✓）；
      //   status 段来自 mcp.Status ⇒ 本来就是 snake_case ✓。
      const servers = cfg.servers || [];
      mcpState.servers = servers;
      const tbody = el('mcp-table').querySelector('tbody');
      const map = {};
      (status.servers || []).forEach(function (s) { map[s.name] = s; });
      tbody.innerHTML = servers.map(function (s) {
        const st = map[s.name] || {};
        return '<tr><td>' + esc(s.name) + '</td><td>' + (s.enabled ? '是' : '否') + '</td><td>' + esc(s.transport) +
          '</td><td>' + (st.connected ? '是' : '否') + '</td><td>' + esc(st.protocol_version || '') +
          '</td><td>' + fmt(st.tool_count) + '</td></tr>';
      }).join('');
      renderMCPToolTable(status.servers || []);
      loadMCPFilterOptions(servers);
    }).catch(function (err) { el('mcp-table').querySelector('tbody').textContent = err.message; });
  }

  // ---------------- MCP 工具清单与权限键 ----------------

  // MCP_AUTHZ_KEY_HELP 是"工具名 / 权限键"的口径说明。
  //
  // ⚠️ 这是**防运维事故**的一句话：模型看到的是工具名，登记用的是权限键 ⇒
  // 照着工具名登记 ⇒ 登记了却不生效 ✗ ⇒ 必须写清楚两者为什么不同 ✓。
  const MCP_AUTHZ_KEY_HELP = '模型看到的是『工具名』，登记用的是『权限键』；两者不同是故意的（因为裸名会与内置工具撞名字空间，一个叫 `reply` 的 MCP 工具不能继承内置 `reply` 的权限级别）';

  // renderMCPToolTable 渲染 MCP 工具清单（服务器 / 工具名 / 权限键）。
  //
  // 权限键**可一键复制** ✓ —— 手抄权限键最容易打错 ⇒ 登记了却不生效 ✗。
  function renderMCPToolTable(statusServers) {
    const tbody = el('mcp-tool-table').querySelector('tbody');
    const rows = [];
    (statusServers || []).forEach(function (server) {
      (server.tools || []).forEach(function (tool) {
        const key = tool.authz_key || '';
        rows.push('<tr><td>' + esc(tool.server || server.name || '') + '</td>' +
          '<td>' + esc(tool.name || '') + '</td>' +
          '<td><code>' + esc(key) + '</code> ' +
          '<button class="small" data-copy-authz="' + esc(key) + '">复制</button></td></tr>');
      });
    });
    tbody.innerHTML = rows.join('');
    tbody.querySelectorAll('button[data-copy-authz]').forEach(function (button) {
      button.addEventListener('click', function () {
        copyText(button.dataset.copyAuthz).then(function () {
          setMsg('mcp-tool-msg', '权限键已复制：' + button.dataset.copyAuthz, true);
        }).catch(function () {
          setMsg('mcp-tool-msg', '复制失败，请手动选中权限键复制');
        });
      });
    });
  }

  // copyText 复制文本到剪贴板（权限键一键复制用 ✓）。
  function copyText(text) {
    const value = String(text || '');
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(value);
    }
    // 老浏览器兜底：临时 textarea + execCommand。
    const area = document.createElement('textarea');
    area.value = value;
    document.body.appendChild(area);
    area.select();
    try {
      document.execCommand('copy');
    } finally {
      document.body.removeChild(area);
    }
    return Promise.resolve();
  }

  // ---------------- MCP 工具过滤 ----------------

  // MCP_FILTER_HELP 是工具过滤的口径说明。
  //
  // ⚠️ 这是**用户唯一能看到**的语义来源 ⇒ 白名单 / 黑名单 / 通配 / 空串 /
  // 生效时机，每一件都必须写清楚 —— 少一句，用户就只能靠猜
  // （或者配出"把工具全排掉"的效果 ✗）。
  const MCP_FILTER_HELP = 'include（白名单）：非空时只有命中的工具放行，留空 = 全部放行；' +
    'exclude（黑名单）：命中的直接排除，白名单里的也能被排除掉；' +
    '两者都支持通配（如 search_*）；空串等于没配（不会因为写了空项就把工具全排掉）；' +
    '保存后会自动重载 MCP 连接，但模型侧的工具清单是会话级快照 ⇒ 新会话或重启后才生效。';

  // parsePatternList 把用户输入的列表拆成模式数组。
  //
  // 空项**直接丢掉** —— 空串等于没配（既有实现的语义 ✓），
  // 不能因为输入框里多敲了一个逗号就把工具全排掉 ✗。
  function parsePatternList(raw) {
    return String(raw || '')
      .split(/[,，\s]+/)
      .map(function (s) { return s.trim(); })
      .filter(function (s) { return s !== ''; });
  }

  // loadMCPFilterOptions 重建服务器下拉框，并回填当前过滤。
  function loadMCPFilterOptions(servers) {
    const sel = el('mcp-filter-server');
    const current = sel.value;
    sel.innerHTML = servers.map(function (s) {
      return '<option value="' + esc(s.name) + '">' + esc(s.name) + '</option>';
    }).join('');
    if (current) sel.value = current;
    fillMCPFilterForm(servers);
  }

  // fillMCPFilterForm 把选中服务器当前的过滤填进表单。
  function fillMCPFilterForm(servers) {
    const name = el('mcp-filter-server').value;
    let server = null;
    for (let i = 0; i < servers.length; i++) {
      if (servers[i].name === name) { server = servers[i]; break; }
    }
    const filter = (server && server.tool_filter) || {};
    el('mcp-filter-include').value = (filter.include || []).join(', ');
    el('mcp-filter-exclude').value = (filter.exclude || []).join(', ');
  }

  // saveMCPFilter 保存过滤并重载 MCP。
  //
  // 复用**既有**的配置写入接口（PATCH /api/config 的点号路径），
  // 不另造一套 MCP 专用接口 ✓；随后调既有的重载端点让过滤真正生效 ✓。
  function saveMCPFilter() {
    const name = el('mcp-filter-server').value;
    if (!name) { setMsg('mcp-filter-msg', '请先选择服务器'); return; }
    const servers = mcpState.servers || [];
    let index = -1;
    for (let i = 0; i < servers.length; i++) {
      if (servers[i].name === name) { index = i; break; }
    }
    if (index < 0) { setMsg('mcp-filter-msg', '找不到该服务器'); return; }
    const include = parsePatternList(el('mcp-filter-include').value);
    const exclude = parsePatternList(el('mcp-filter-exclude').value);
    const patches = {};
    patches['mcp.servers[' + index + '].tool_filter.include'] = include;
    patches['mcp.servers[' + index + '].tool_filter.exclude'] = exclude;
    api('PATCH', '/api/config', { patches: patches }).then(function () {
      return api('POST', '/api/mcp/reload');
    }).then(function () {
      setMsg('mcp-filter-msg',
        '已保存并重载（模型侧工具清单是会话级快照，新会话或重启后才生效）', true);
      loadMCP();
    }).catch(function (err) { setMsg('mcp-filter-msg', err.message); });
  }

  function reloadMCP() {
    api('POST', '/api/mcp/reload').then(function (d) {
      alert('MCP 已重载');
      loadMCP();
    }).catch(function (err) { alert(err.message); });
  }

  function doWebSearch() {
    const q = el('ws-query').value.trim();
    if (!q) return;
    api('GET', '/api/web_search?q=' + encodeURIComponent(q)).then(function (d) {
      el('ws-result').textContent = JSON.stringify(d, null, 2);
    }).catch(function (err) { el('ws-result').textContent = err.message; });
  }

  // ---------------- 记忆 ----------------

  function loadMemoryStats() {
    api('GET', '/api/memory/stats').then(function (d) {
      el('memory-stats').textContent = JSON.stringify(d.stats, null, 2);
    }).catch(function (err) { el('memory-stats').textContent = err.message; });
    api('GET', '/api/memory/list?limit=20').then(function (d) {
      const tbody = el('paragraph-table').querySelector('tbody');
      tbody.innerHTML = (d.paragraphs || []).map(function (p) {
        return '<tr><td>' + esc(p.hash) + '</td><td>' + esc((p.content || '').slice(0, 80)) + '</td><td>' +
          esc(p.source) + '</td><td>' + esc(p.updated_at) +
          '</td><td><button class="small" data-del="' + esc(p.hash) + '">删除</button></td></tr>';
      }).join('');
      tbody.querySelectorAll('button[data-del]').forEach(function (b) {
        b.addEventListener('click', function () { deleteParagraph(b.dataset.del); });
      });
    }).catch(function (err) { el('paragraph-table').querySelector('tbody').textContent = err.message; });
  }

  function searchMemory() {
    const q = el('memory-query').value.trim();
    if (!q) { setMsg('memory-msg', '请输入关键词'); return; }
    const limit = el('memory-limit').value || 10;
    api('GET', '/api/memory/search?q=' + encodeURIComponent(q) + '&limit=' + limit).then(function (d) {
      const tbody = el('memory-table').querySelector('tbody');
      tbody.innerHTML = (d.results || []).map(function (r) {
        return '<tr><td>' + esc(r.id) + '</td><td>' + esc((r.content || '').slice(0, 120)) + '</td><td>' +
          esc(r.source) + '</td><td>' + esc(r.session_id) + '</td><td>' + fmt(r.score) + '</td></tr>';
      }).join('');
      setMsg('memory-msg', '命中 ' + d.total + ' 条', true);
    }).catch(function (err) { setMsg('memory-msg', err.message); });
  }

  function deleteParagraph(hash) {
    api('DELETE', '/api/memory/paragraph/' + encodeURIComponent(hash)).then(function () {
      loadMemoryStats();
    }).catch(function (err) { alert(err.message); });
  }

  // ---------------- 表情 / 表达 / 黑话 ----------------

  let emojiPage = 1;

  function loadEmojiSummary() {
    api('GET', '/api/emoji/stats/summary').then(function (d) {
      const parts = [
        ['总数', d.total], ['已注册', d.registered], ['已封禁', d.banned],
        ['无文件', d.no_file], ['使用次数', d.usage_count],
      ];
      el('emoji-summary').innerHTML = parts.map(function (kv) {
        return '<div><b>' + kv[0] + '</b> ' + fmt(kv[1]) + '</div>';
      }).join('');
    }).catch(function (err) { el('emoji-summary').textContent = err.message; });
  }

  function loadEmoji() {
    const q = el('emoji-search').value.trim();
    const reg = el('emoji-registered').value;
    let url = '/api/emoji?page=' + emojiPage + '&page_size=30';
    if (q) url += '&q=' + encodeURIComponent(q);
    if (reg) url += '&registered=' + reg;
    api('GET', url).then(function (d) {
      const tbody = el('emoji-table').querySelector('tbody');
      tbody.innerHTML = (d.data || []).map(function (e) {
        const del = '<button class="small" data-del="' + e.id + '">删除</button>';
        const ban = e.is_banned
          ? '<button class="small" data-unban="' + e.id + '">解禁</button>'
          : '<button class="small" data-ban="' + e.id + '">封禁</button>';
        return '<tr><td>' + e.id + '</td><td>' + esc(e.description) + '</td><td>' + esc(e.emoji_hash) +
          '</td><td>' + esc(e.status) + '</td><td>' + fmt(e.usage_count) + '</td><td>' +
          (e.is_registered ? '是' : '否') + '</td><td>' + del + ban + '</td></tr>';
      }).join('');
      const pages = Math.max(1, Math.ceil(d.total / 30));
      el('emoji-pager').textContent = '第 ' + emojiPage + ' / ' + pages + ' 页';
    }).catch(function (err) { el('emoji-table').querySelector('tbody').textContent = err.message; });
  }

  function emojiAction(id, action) {
    api('POST', '/api/emoji/' + id + '/' + action).then(function () { loadEmoji(); loadEmojiSummary(); })
      .catch(function (err) { alert(err.message); });
  }

  function emojiDelete(id) {
    api('DELETE', '/api/emoji/' + id).then(function () { loadEmoji(); loadEmojiSummary(); })
      .catch(function (err) { alert(err.message); });
  }

  function loadExpressions() {
    api('GET', '/api/expression?page_size=30').then(function (d) {
      const tbody = el('expr-table').querySelector('tbody');
      tbody.innerHTML = (d.data || []).map(function (e) {
        const btn = e.checked
          ? '<button class="small" data-uncheck="' + e.id + '">取消审核</button>'
          : '<button class="small" data-check="' + e.id + '">审核</button>';
        return '<tr><td>' + e.id + '</td><td>' + esc(e.situation) + '</td><td>' + esc(e.style) +
          '</td><td>' + esc((e.content_list || '').slice(0, 80)) + '</td><td>' + (e.checked ? '是' : '否') +
          '</td><td>' + btn + '</td></tr>';
      }).join('');
      tbody.querySelectorAll('button[data-check]').forEach(function (b) {
        b.addEventListener('click', function () { patchExpression(b.dataset.check, { checked: true }); });
      });
      tbody.querySelectorAll('button[data-uncheck]').forEach(function (b) {
        b.addEventListener('click', function () { patchExpression(b.dataset.uncheck, { checked: false }); });
      });
    }).catch(function (err) { el('expr-table').querySelector('tbody').textContent = err.message; });
  }

  function patchExpression(id, patch) {
    api('PATCH', '/api/expression/' + id, patch).then(function () { loadExpressions(); })
      .catch(function (err) { alert(err.message); });
  }

  function loadJargons() {
    api('GET', '/api/jargon?page_size=30').then(function (d) {
      const tbody = el('jargon-table').querySelector('tbody');
      tbody.innerHTML = (d.data || []).map(function (j) {
        return '<tr><td>' + j.id + '</td><td>' + esc(j.content) + '</td><td>' + esc((j.meaning || '').slice(0, 60)) +
          '</td><td>' + fmt(j.count) + '</td><td>' + (j.is_complete ? '是' : '否') +
          '</td><td><button class="small" data-del="' + j.id + '">删除</button></td></tr>';
      }).join('');
      tbody.querySelectorAll('button[data-del]').forEach(function (b) {
        b.addEventListener('click', function () {
          api('DELETE', '/api/jargon/' + b.dataset.del).then(function () { loadJargons(); })
            .catch(function (err) { alert(err.message); });
        });
      });
    }).catch(function (err) { el('jargon-table').querySelector('tbody').textContent = err.message; });
  }

  // ---------------- 投递记录 ----------------

  // DELIVERY_NOTE_FALLBACK 是口径说明的**兜底文案**。
  //
  // ⚠️ 为什么要有兜底：后端 note 是权威口径，但页面**必须**在任何情况下
  // 都把「sent 只代表交给了平台，不代表用户已看到」摆在明面上 ——
  // 少了它，用户会把 kind=sent 误读成「用户看到了」✗✗。
  const DELIVERY_NOTE_FALLBACK = 'kind=sent 只代表消息已交给平台，不代表用户已看到；' +
    'kind=failed_ambiguous 表示结果不确定（可能已送达，禁止自动重发）。';

  function deliveryKindBadge(kind) {
    const k = kind || '';
    if (k === 'sent') return '<span class="badge on">sent（已交给平台）</span>';
    if (k === 'failed_ambiguous') return '<span class="badge warn">failed_ambiguous（可能已送达）</span>';
    if (k === 'failed_definite') return '<span class="badge err">failed_definite（确定未送达）</span>';
    if (k === 'skipped') return '<span class="badge off">skipped（未投递）</span>';
    return '<span class="badge">' + esc(k) + '</span>';
  }

  function deliveryTime(v) {
    if (!v) return '–';
    const d = new Date(v);
    return isNaN(d.getTime()) ? String(v) : d.toLocaleString();
  }

  function loadDelivery() {
    api('GET', '/api/delivery/ambiguous?limit=50').then(function (d) {
      // 口径说明：后端给的优先，拿不到就用兜底文案（**必须显示**✓）。
      el('delivery-note').textContent = (d && d.note) ? d.note : DELIVERY_NOTE_FALLBACK;
      const tbody = el('delivery-table').querySelector('tbody');
      const entries = (d && d.entries) || [];
      if (entries.length === 0) {
        tbody.innerHTML = '<tr><td colspan="7" class="empty">没有结果不确定的投递 ✓</td></tr>';
        setMsg('delivery-msg', '');
        return;
      }
      tbody.innerHTML = entries.map(function (e) {
        return '<tr>' +
          '<td><a href="#" data-id="' + esc(e.delivery_id) + '">' + esc(e.delivery_id) + '</a></td>' +
          '<td>' + deliveryKindBadge(e.kind) + '</td>' +
          '<td>' + esc(e.target) + '</td>' +
          '<td>' + fmt(e.attempt) + '</td>' +
          '<td>' + fmt(e.segment) + '/' + fmt(e.total) + '</td>' +
          '<td>' + esc(e.reason) + '</td>' +
          '<td>' + esc(deliveryTime(e.at)) + '</td>' +
          '</tr>';
      }).join('');
      tbody.querySelectorAll('a[data-id]').forEach(function (a) {
        a.addEventListener('click', function (ev) {
          ev.preventDefault();
          el('delivery-lookup').value = a.dataset.id;
          lookupDelivery();
        });
      });
      setMsg('delivery-msg', '共 ' + fmt(d.total || entries.length) + ' 条结果不确定的投递', true);
    }).catch(function (err) {
      // 列表拿不到也**必须**显示口径说明（别让页面变成一片空白让人误读✓）。
      el('delivery-note').textContent = DELIVERY_NOTE_FALLBACK;
      setMsg('delivery-msg', err.message);
    });
  }

  // DELIVERY_RESUME_NOTE_FALLBACK 与后端 deliveryResumeNote 口径一致：
  // 续传只由人显式触发，且只发尚未送达的剩余分段。
  const DELIVERY_RESUME_NOTE_FALLBACK = '续传只由人显式触发（系统不会自动重发）；' +
    '只补发尚未送达的剩余分段，已送达的段不会重发；暂存缺失/过期/被淘汰时一条都不发。';

  function loadResumable() {
    el('delivery-resume-note').textContent = DELIVERY_RESUME_NOTE_FALLBACK;
    api('GET', '/api/delivery/resumable?limit=50').then(function (d) {
      el('delivery-resume-note').textContent = (d && d.note) ? d.note : DELIVERY_RESUME_NOTE_FALLBACK;
      const tbody = el('delivery-resumable-table').querySelector('tbody');
      const entries = (d && d.entries) || [];
      if (entries.length === 0) {
        tbody.innerHTML = '<tr><td colspan="7" class="empty">没有待人工续传的投递</td></tr>';
        setMsg('delivery-resumable-msg', '');
        return;
      }
      tbody.innerHTML = entries.map(function (e) {
        return '<tr>' +
          '<td>' + esc(e.delivery_id) + '</td>' +
          '<td>' + esc(e.session_id) + '</td>' +
          '<td>' + fmt(e.delivered) + '/' + fmt(e.total) + '</td>' +
          '<td>' + deliveryKindBadge(e.kind) + '</td>' +
          '<td>' + esc(e.reason) + '</td>' +
          '<td>' + esc(deliveryTime(e.at)) + '</td>' +
          '<td><button class="small" data-resume="' + esc(e.delivery_id) + '">续传剩余段</button></td>' +
          '</tr>';
      }).join('');
      tbody.querySelectorAll('button[data-resume]').forEach(function (btn) {
        btn.addEventListener('click', function () { resumeDelivery(btn.dataset.resume, btn); });
      });
      setMsg('delivery-resumable-msg', '共 ' + fmt(d.total || entries.length) + ' 条待续传', true);
    }).catch(function (err) {
      el('delivery-resume-note').textContent = DELIVERY_RESUME_NOTE_FALLBACK;
      setMsg('delivery-resumable-msg', err.message);
    });
  }

  function resumeDelivery(id, btn) {
    if (!id) return;
    if (!window.confirm('确认只补发该投递尚未送达的剩余分段？')) return;
    if (btn) btn.disabled = true;
    api('POST', '/api/delivery/' + encodeURIComponent(id) + '/resume').then(function (d) {
      const res = (d && d.result) || {};
      setMsg('delivery-resumable-msg',
        '已续传 ' + fmt(res.resumed_segments) + ' 段（新投递标识 ' + (res.delivery_id || '') + '）', true);
      loadResumable();
      loadDelivery();
    }).catch(function (err) {
      if (btn) btn.disabled = false;
      setMsg('delivery-resumable-msg', err.message);
    });
  }

  function lookupDelivery() {
    const id = el('delivery-lookup').value.trim();
    if (!id) { setMsg('delivery-msg', '请输入投递标识'); return; }
    api('GET', '/api/delivery/' + encodeURIComponent(id)).then(function (d) {
      el('delivery-note').textContent = (d && d.note) ? d.note : DELIVERY_NOTE_FALLBACK;
      const tbody = el('delivery-detail-table').querySelector('tbody');
      const entries = (d && d.entries) || [];
      if (entries.length === 0) {
        tbody.innerHTML = '<tr><td colspan="8" class="empty">没有记录</td></tr>';
        return;
      }
      tbody.innerHTML = entries.map(function (e) {
        return '<tr>' +
          '<td>' + esc(e.delivery_id) + '</td>' +
          '<td>' + deliveryKindBadge(e.kind) + '</td>' +
          '<td>' + esc(e.target) + '</td>' +
          '<td>' + fmt(e.attempt) + '</td>' +
          '<td>' + fmt(e.segment) + '/' + fmt(e.total) + '</td>' +
          '<td>' + esc(e.message_id) + '</td>' +
          '<td>' + esc(e.reason) + '</td>' +
          '<td>' + esc(deliveryTime(e.at)) + '</td>' +
          '</tr>';
      }).join('');
      setMsg('delivery-msg', '投递 ' + id + ' 共 ' + fmt(d.total || entries.length) + ' 次尝试', true);
    }).catch(function (err) {
      setMsg('delivery-msg', err.message);
    });
  }

  // ---------------- 日志 ----------------

  function loadLogsRecent() {
    api('GET', '/api/logs/recent?limit=200').then(function (d) {
      const box = el('log-stream');
      box.innerHTML = (d.entries || []).map(renderLogLine).join('');
      box.scrollTop = box.scrollHeight;
    }).catch(function (err) { el('log-stream').textContent = err.message; });
  }

  function renderLogLine(entry) {
    const lvl = (entry.level || 'INFO').toUpperCase();
    const time = entry.time ? new Date(entry.time).toLocaleTimeString() : '';
    return '<div class="log-line ' + lvl + '"><span class="t">[' + esc(time) + ']</span> ' +
      '<span class="lv">' + esc(lvl) + '</span> ' +
      '<span class="m">' + esc(entry.module) + '</span>: ' + esc(entry.message) + '</div>';
  }

  function openLogSocket() {
    if (logSocket) return;
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const url = proto + '//' + location.host + '/api/ws/logs?token=' + encodeURIComponent(token);
    try {
      logSocket = new WebSocket(url);
    } catch (e) { el('log-conn').textContent = '不支持'; return; }
    logSocket.onopen = function () { el('log-conn').textContent = '已连接'; el('log-conn').className = 'conn on'; };
    logSocket.onclose = function () {
      el('log-conn').textContent = '已断开';
      el('log-conn').className = 'conn';
      logSocket = null;
      setTimeout(function () { if (currentTab === 'logs') openLogSocket(); }, 3000);
    };
    logSocket.onmessage = function (ev) {
      try {
        const entry = JSON.parse(ev.data);
        appendLog(entry);
      } catch (e) {}
    };
  }

  function appendLog(entry) {
    const lvl = (entry.level || 'INFO').toUpperCase();
    const level = el('log-level').value;
    if (level && lvl !== level) return;
    const mod = el('log-module').value.trim();
    if (mod && (entry.module || '').indexOf(mod) < 0) return;
    const box = el('log-stream');
    const div = document.createElement('div');
    div.innerHTML = renderLogLine(entry);
    box.appendChild(div.firstChild);
    while (box.childNodes.length > 1000) box.removeChild(box.firstChild);
    box.scrollTop = box.scrollHeight;
  }

  // ---------------- 事件绑定 ----------------

  function bindEvents() {
    el('login-btn').addEventListener('click', doLogin);
    el('token-input').addEventListener('keydown', function (e) { if (e.key === 'Enter') doLogin(); });
    el('logout-btn').addEventListener('click', doLogout);
    document.querySelectorAll('.tab').forEach(function (t) {
      t.addEventListener('click', function () { switchTab(t.dataset.tab); });
    });
    el('chat-refresh').addEventListener('click', loadSessions);
    el('chat-send-btn').addEventListener('click', sendMessage);
    el('chat-send-input').addEventListener('keydown', function (e) { if (e.key === 'Enter') sendMessage(); });
    el('config-load').addEventListener('click', loadConfig);
    el('config-save').addEventListener('click', saveConfigAll);
    el('config-save-all').addEventListener('click', saveConfigAll);
    el('config-patch').addEventListener('click', patchByPath);
    el('tool-levels-help').textContent = TOOL_LEVELS_HELP;
    el('tool-level-add').addEventListener('click', addToolLevel);
    el('tool-levels-save').addEventListener('click', saveToolLevels);
    el('tool-levels-reload').addEventListener('click', loadToolLevels);
    el('plugin-refresh').addEventListener('click', loadPlugins);
    el('mcp-refresh').addEventListener('click', loadMCP);
    el('mcp-reload').addEventListener('click', reloadMCP);
    el('mcp-filter-save').addEventListener('click', saveMCPFilter);
    el('mcp-filter-server').addEventListener('change', function () {
      fillMCPFilterForm(mcpState.servers || []);
    });
    // 口径说明直接摆出来（不是等用户点了才出现）✓。
    el('mcp-filter-help').textContent = MCP_FILTER_HELP;
    // 工具名 / 权限键的口径说明同样直接摆出来 ✓。
    el('mcp-tool-authz-help').textContent = MCP_AUTHZ_KEY_HELP;
    el('ws-search').addEventListener('click', doWebSearch);
    el('memory-search').addEventListener('click', searchMemory);
    el('emoji-search-btn').addEventListener('click', function () { emojiPage = 1; loadEmoji(); });
    el('log-reload').addEventListener('click', loadLogsRecent);
    el('delivery-refresh').addEventListener('click', loadDelivery);
    el('delivery-resumable-refresh').addEventListener('click', loadResumable);
    el('delivery-resume-note').textContent = DELIVERY_RESUME_NOTE_FALLBACK;
    el('delivery-lookup-btn').addEventListener('click', lookupDelivery);
    el('delivery-lookup').addEventListener('keydown', function (e) { if (e.key === 'Enter') lookupDelivery(); });
  }

  // ---------------- 启动 ----------------

  document.addEventListener('DOMContentLoaded', function () {
    bindEvents();
    if (token) { checkAuth(); } else { showLogin(); }
  });
})();
