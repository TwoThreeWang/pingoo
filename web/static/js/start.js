(function () {
  'use strict';
  function read(key) {
    try { return JSON.parse(localStorage.getItem(key)) || {}; } catch (_) { return {}; }
  }
  function save(key, value) {
    try { localStorage.setItem(key, JSON.stringify(value)); } catch (_) {}
  }

  const intro = document.querySelector('[data-demo-intro]');
  if (intro) {
    const key = 'pingoo.demo.dismissed';
    intro.hidden = !!read(key).hidden;
    intro.querySelector('[data-dismiss-tour]').onclick = () => {
      intro.hidden = true;
      save(key, { hidden: true });
    };
  }
  const practice = document.querySelector('[data-practice]');
  if (practice) {
    const boxes = Array.from(practice.querySelectorAll('input[type=checkbox]'));
    const submit = practice.querySelector('[data-import]');
    function show(i) {
      practice.querySelectorAll('section').forEach((el, j) => { el.hidden = i !== j; });
      practice.querySelector('section:not([hidden]) h2').setAttribute('tabindex', '-1');
      practice.querySelector('section:not([hidden]) h2').focus();
    }
    practice.querySelector('[data-test]').onclick = () => show(1);
    practice.onchange = () => { submit.disabled = !boxes.some(b => b.checked); };
    submit.onclick = () => {
      const names = boxes.filter(b => b.checked).map(b => b.value);
      practice.querySelector('[data-imported]').textContent = names.length + ' 个网站已完成模拟同步。' + names.join('、');
      show(2);
    };
    practice.querySelectorAll('[data-again]').forEach(btn => {
      btn.onclick = () => { boxes.forEach(b => { b.checked = true; }); submit.disabled = false; show(0); };
    });
  }

  document.addEventListener('click', event => {
    const link = event.target.closest('a[data-zoom]');
    if (!link || !window.HTMLDialogElement || event.ctrlKey || event.metaKey) return;
    event.preventDefault();
    const dialog = document.createElement('dialog');
    dialog.className = 'shot-dialog';
    const img = link.querySelector('img').cloneNode();
    img.hidden = false;
    img.loading = 'eager';
    const close = document.createElement('button');
    close.className = 'btn dark sm';
    close.textContent = '关闭 ×';
    dialog.append(close, img);
    document.body.append(dialog);
    dialog.onclick = () => dialog.close();
    dialog.onclose = () => dialog.remove();
    dialog.showModal();
  });

  const guide = document.querySelector('[data-walk]');
  if (!guide) return;
  const key = guide.dataset.progress;
  const stored = key ? read(key) : {};
  const steps = Array.from(guide.querySelectorAll('[data-step]'));
  const sources = Array.from(guide.querySelectorAll('input[name=source]'));
  const nav = guide.querySelector('.walk-index');
  const controls = guide.querySelector('.walk-controls');
  const prev = controls.querySelector('[data-prev]');
  const next = controls.querySelector('[data-next]');
  let source = sources.some(el => el.value === stored.source) ? stored.source : 'both';
  let active;
  sources.forEach(el => {
    el.checked = el.value === source;
    el.onchange = () => { source = el.value; render('ready'); };
  });

  function canImport() {
    if (!key) return;
    const saved = !!guide.querySelector('#google-box [hx-post="/settings/google/test"]');
    guide.querySelectorAll('[data-needs-key]').forEach(el => { el.disabled = !saved; });
    guide.querySelector('[data-no-key]').hidden = saved;
  }
  // 同步表自带轮询。只在该步骤挂载，离开时连同旧请求的目标一起移除。
  const sync = guide.querySelector('[data-sync]');
  function showSync(visible) {
    if (!sync) return;
    if (!visible) {
      if (sync.firstElementChild) {
        if (window.htmx) htmx.trigger(sync.firstElementChild, 'htmx:abort');
        sync.replaceChildren();
      }
    } else if (!sync.firstElementChild) {
      sync.append(guide.querySelector('[data-sync-template]').content.cloneNode(true));
      // 首次渲染早于 htmx 初始化，由它在 DOMContentLoaded 时扫描。
      if (window.htmx) htmx.process(sync);
    }
  }
  function render(id) {
    // 直接上传、历史记录和外部锚点都可能跳到当前筛选之外的步骤。
    if ((source === 'none' && id && id !== 'ready') ||
        (['ga', 'gsc'].includes(id) && source !== 'both' && source !== id)) {
      source = 'both';
      sources.find(el => el.value === source).checked = true;
    }
    const match = el => !el.dataset.source || source === 'both' || el.dataset.source === source;
    const visible = steps.filter(el => match(el) && (source !== 'none' || el.id === 'ready'));
    active = visible.find(el => el.id === id) || visible[0];
    const index = visible.indexOf(active);
    guide.querySelectorAll('[data-source]').forEach(el => { el.hidden = !match(el); });
    steps.forEach(el => { el.hidden = el !== active; });
    guide.querySelector('[data-prep]').hidden = source !== 'none';
    nav.querySelector('span').textContent = '第 ' + (index + 1) + ' 步，共 ' + visible.length + ' 步';
    const bar = nav.querySelector('progress');
    bar.max = visible.length;
    bar.value = index + 1;
    const links = visible.map((el, i) => {
      const a = document.createElement('a');
      a.href = '#' + el.id;
      a.textContent = (i + 1) + '　' + el.dataset.step;
      if (el === active) a.setAttribute('aria-current', 'step');
      return a;
    });
    nav.querySelector('div').replaceChildren(...links);
    controls.hidden = source === 'none';
    prev.disabled = index === 0;
    prev.onclick = () => { location.hash = visible[index - 1].id; };
    next.hidden = !!key && index === visible.length - 1;
    next.textContent = index === visible.length - 1 ? '开始设置 →' : key ? '下一步 →' : '继续阅读 →';
    next.onclick = () => {
      if (index === visible.length - 1) location.assign('/setup');
      else location.hash = visible[index + 1].id;
    };
    if (key) save(key, {source: source, step: active.id});
    canImport();
    showSync(active.id === 'sync');
    if (active.id !== 'upload') {
      const checks = guide.querySelector('[data-checks]');
      if (checks && active.id === 'ready') checks.remove();
    }
  }
  document.addEventListener('htmx:configRequest', event => {
    if (key && ['/settings/google/test', '/settings/import', '/settings/sites/0'].includes(event.detail.path.split('?')[0])) {
      event.detail.parameters.source = source;
    }
  });
  const initial = location.hash.slice(1) || stored.step ||
    (guide.dataset.sites === 'true' ? 'sync' : guide.dataset.credentials === 'true' ? 'upload' : 'ready');
  // 导入成功后用新 URL 重新加载同步列表，再恢复常规地址，方便连续添加。
  if (key && location.search === '?added=1') history.replaceState(null, '', location.pathname + location.hash);
  render(initial);
  window.addEventListener('hashchange', () => {
    render(location.hash.slice(1));
    active.scrollIntoView({block:'start'});
    const title = active.querySelector('h2');
    title.tabIndex = -1;
    title.focus({preventScroll:true});
  });
  document.addEventListener('htmx:afterSettle', event => {
    canImport();
    if (event.detail.target.id === 'google-box') {
      const test = guide.querySelector('#google-box [hx-post="/settings/google/test"]');
      if (test && !guide.querySelector('#google-box .err')) test.click();
    }
  });
})();
