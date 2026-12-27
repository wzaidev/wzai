// 本文件提供 /desktop-pet 内嵌页面。
//
// Python 版使用 pywebview 加载 pet_window.py 的本地页面；Go 版把页面
// 直接内嵌为字符串，由浏览器渲染，轮询 JSON 接口刷新状态。

package desktoppet

// petPageHTML 是桌宠页面的静态 HTML。
const petPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>麦麦桌宠</title>
<style>
  :root { color-scheme: light dark; }
  body { margin: 0; font-family: system-ui, -apple-system, "Segoe UI", sans-serif;
         background: linear-gradient(160deg, #fdf6e3, #e8f3ff); color: #24303c;
         min-height: 100vh; display: flex; justify-content: center; }
  main { width: min(720px, 94vw); padding: 24px 0 40px; }
  .pet { text-align: center; margin: 12px 0 20px; }
  .pet .face { font-size: 72px; line-height: 1; }
  .pet .bubble { display: inline-block; margin-top: 12px; padding: 10px 16px;
                 border-radius: 14px; background: #fff; box-shadow: 0 6px 18px rgba(0,0,0,.08);
                 min-height: 20px; max-width: 100%; word-break: break-word; }
  .cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); gap: 12px; }
  .card { background: #fff; border-radius: 14px; padding: 14px; box-shadow: 0 6px 18px rgba(0,0,0,.06); }
  .card h3 { margin: 0 0 8px; font-size: 14px; color: #5b6b7c; font-weight: 600; }
  .card .value { font-size: 24px; font-weight: 700; }
  section { margin-top: 22px; background: #fff; border-radius: 16px; padding: 16px;
            box-shadow: 0 6px 18px rgba(0,0,0,.06); }
  section h2 { margin: 0 0 12px; font-size: 16px; }
  form { display: flex; gap: 8px; margin-bottom: 12px; }
  input[type=text] { flex: 1; padding: 9px 11px; border: 1px solid #cdd8e3; border-radius: 9px; font-size: 14px; }
  button { padding: 9px 14px; border: 0; border-radius: 9px; background: #3b82f6; color: #fff;
           font-size: 14px; cursor: pointer; }
  button.ghost { background: #eef3f8; color: #334155; }
  ul { list-style: none; margin: 0; padding: 0; }
  li { display: flex; align-items: center; gap: 10px; padding: 9px 0; border-bottom: 1px solid #edf1f5; }
  li:last-child { border-bottom: 0; }
  li .text { flex: 1; }
  li.done .text { text-decoration: line-through; color: #94a3b8; }
  .empty { color: #94a3b8; font-size: 14px; }
</style>
</head>
<body>
<main>
  <div class="pet">
    <div class="face" id="face">🐱</div>
    <div class="bubble" id="bubble">麦麦正在看着你。</div>
  </div>

  <div class="cards">
    <div class="card"><h3>运行状态</h3><div class="value" id="running">-</div></div>
    <div class="card"><h3>当前皮肤</h3><div class="value" id="skin">-</div></div>
    <div class="card"><h3>待办数量</h3><div class="value" id="todo-count">-</div></div>
    <div class="card"><h3>已完成</h3><div class="value" id="done-count">-</div></div>
  </div>

  <section>
    <h2>待办</h2>
    <form id="add-form">
      <input type="text" id="todo-text" maxlength="200" placeholder="添加一条待办…" />
      <button type="submit">添加</button>
    </form>
    <ul id="todo-list"><li class="empty">暂无待办</li></ul>
  </section>
</main>
<script>
async function loadState() {
  try {
    const res = await fetch('/desktop-pet/state', {cache: 'no-store'});
    const state = await res.json();
    document.getElementById('running').textContent = state.running ? '运行中' : '已停止';
    document.getElementById('skin').textContent = state.skin_id || 'builtin';
    document.getElementById('todo-count').textContent = state.todo_count ?? 0;
    document.getElementById('done-count').textContent = state.completed_count ?? 0;
    if (state.last_message) {
      document.getElementById('bubble').textContent = state.last_message;
    }
  } catch (err) {
    document.getElementById('running').textContent = '离线';
  }
}

async function loadTodos() {
  const list = document.getElementById('todo-list');
  try {
    const res = await fetch('/desktop-pet/todos', {cache: 'no-store'});
    const data = await res.json();
    const todos = data.todos || [];
    if (!todos.length) {
      list.innerHTML = '<li class="empty">暂无待办</li>';
      return;
    }
    list.innerHTML = '';
    for (const todo of todos) {
      const li = document.createElement('li');
      li.className = todo.completed ? 'done' : '';
      const text = document.createElement('span');
      text.className = 'text';
      text.textContent = todo.text;
      const done = document.createElement('button');
      done.className = 'ghost';
      done.textContent = todo.completed ? '恢复' : '完成';
      done.onclick = () => updateTodo(todo.id, !todo.completed);
      const del = document.createElement('button');
      del.className = 'ghost';
      del.textContent = '删除';
      del.onclick = () => deleteTodo(todo.id);
      li.append(text, done, del);
      list.appendChild(li);
    }
  } catch (err) {
    list.innerHTML = '<li class="empty">待办加载失败</li>';
  }
}

async function addTodo(text) {
  await fetch('/desktop-pet/todos', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({text})
  });
  await Promise.all([loadState(), loadTodos()]);
}

async function updateTodo(id, completed) {
  await fetch('/desktop-pet/todos', {
    method: 'PATCH',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({id, completed})
  });
  await Promise.all([loadState(), loadTodos()]);
}

async function deleteTodo(id) {
  await fetch('/desktop-pet/todos?id=' + encodeURIComponent(id), {method: 'DELETE'});
  await Promise.all([loadState(), loadTodos()]);
}

document.getElementById('add-form').addEventListener('submit', (event) => {
  event.preventDefault();
  const input = document.getElementById('todo-text');
  const text = input.value.trim();
  if (!text) return;
  input.value = '';
  addTodo(text);
});

loadState();
loadTodos();
setInterval(() => { loadState(); loadTodos(); }, 5000);
</script>
</body>
</html>
`
