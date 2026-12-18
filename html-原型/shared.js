/* Tone × DS Bot Shared Prototype Runtime (window.ToneProto) */
(function () {
  const STORAGE_KEY = 'tone_prd_annotations_v1';
  const CUSTOM_NODES_KEY = 'tone_prd_custom_nodes_v1';
  const THEME_KEY = 'tone_proto_theme';

  const DECISION_META = {
    keep: { label: '已确认', actionLabel: '保留', cls: 'state-keep' },
    modify: { label: '需修改', actionLabel: '需修改', cls: 'state-modify' },
    add: { label: '需新增', actionLabel: '需新增', cls: 'state-add' },
    cut: { label: '砍掉', actionLabel: '砍掉', cls: 'state-cut' }
  };

  function currentPageFile() {
    const path = window.location.pathname || '';
    const file = path.split('/').pop() || 'index.html';
    return decodeURIComponent(file);
  }

  function currentPageName() {
    return document.body.getAttribute('data-page-name') || document.title || currentPageFile();
  }

  function readStore() {
    try {
      const raw = localStorage.getItem(STORAGE_KEY);
      if (!raw) return { items: {} };
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && parsed.items) return parsed;
      if (parsed && typeof parsed === 'object') return { items: parsed };
    } catch (e) {
      // ignore corrupt storage
    }
    return { items: {} };
  }

  function writeStore(store) {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(store));
    try {
      if (window.parent && window.parent !== window) {
        window.parent.postMessage({ type: 'anno-updated' }, '*');
      }
    } catch (e) {
      // cross-origin safe ignore
    }
    window.dispatchEvent(new CustomEvent('tone:anno-updated'));
  }

  function getAnnotations() {
    const store = readStore();
    return Object.values(store.items || {}).sort((a, b) => (b.updatedAt || 0) - (a.updatedAt || 0));
  }

  function getAnnotation(id) {
    const store = readStore();
    return (store.items && store.items[id]) || null;
  }

  function saveAnnotation(entry) {
    const store = readStore();
    if (!store.items) store.items = {};
    const id = entry.id || ('global-' + Date.now());
    store.items[id] = {
      id: id,
      title: entry.title || id,
      page: entry.page || currentPageName(),
      pageFile: entry.pageFile || currentPageFile(),
      decision: entry.decision || 'modify',
      note: (entry.note || '').trim(),
      updatedAt: Date.now()
    };
    writeStore(store);
    refreshAnnoPills();
    return store.items[id];
  }

  function deleteAnnotation(id) {
    const store = readStore();
    if (store.items && store.items[id]) {
      delete store.items[id];
      writeStore(store);
      refreshAnnoPills();
    }
  }

  function addGlobalAnnotation(title, decision, note) {
    return saveAnnotation({
      id: 'global-' + Date.now(),
      title: title || '全局新增需求',
      page: '全局批注',
      pageFile: 'index.html',
      decision: decision || 'add',
      note: note || ''
    });
  }

  function getCustomNodes() {
    try {
      const raw = localStorage.getItem(CUSTOM_NODES_KEY);
      return raw ? JSON.parse(raw) : [];
    } catch (e) {
      return [];
    }
  }

  function exportMarkdown() {
    const list = getAnnotations();
    const customNodes = getCustomNodes();
    const lines = [
      '# Tone × DS Bot 原型评审批注汇总',
      '',
      '> 导出时间：' + new Date().toLocaleString('zh-CN'),
      '> 批注总数：' + list.length + (customNodes.length ? (' · 树内新增子功能：' + customNodes.length) : ''),
      ''
    ];

    if (!list.length && !customNodes.length) {
      lines.push('暂无批注记录。');
      return lines.join('\n');
    }

    const byPage = {};
    list.forEach(item => {
      const key = item.page || item.pageFile || '未分组';
      if (!byPage[key]) byPage[key] = [];
      byPage[key].push(item);
    });

    Object.keys(byPage).forEach(pageName => {
      lines.push('## ' + pageName);
      lines.push('');
      byPage[pageName].forEach(item => {
        const meta = DECISION_META[item.decision] || DECISION_META.modify;
        lines.push('- **[' + meta.label + ']** `' + item.title + '` (`' + item.id + '`)');
        if (item.note) {
          lines.push('  - 意见：' + item.note.replace(/\n/g, ' '));
        }
      });
      lines.push('');
    });

    if (customNodes.length) {
      lines.push('## PRD 功能树内新增子功能');
      lines.push('');
      customNodes.forEach(n => {
        lines.push('- **[新增]** 归属 `' + n.parentTitle + '` → **' + n.title + '**（方向：' + n.dir + '）' + (n.desc ? '：' + n.desc : ''));
      });
      lines.push('');
    }

    return lines.join('\n');
  }

  function exportJSON() {
    return JSON.stringify({
      exportedAt: new Date().toISOString(),
      annotations: getAnnotations(),
      customTreeNodes: getCustomNodes()
    }, null, 2);
  }

  /* Toast */
  let toastTimer = null;
  function toast(msg) {
    let el = document.getElementById('tone-proto-toast');
    if (!el) {
      el = document.createElement('div');
      el.id = 'tone-proto-toast';
      el.className = 'bt-toast';
      el.setAttribute('role', 'status');
      document.body.appendChild(el);
    }
    el.textContent = msg;
    el.classList.add('show');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => {
      el.classList.remove('show');
    }, 2600);
  }

  /* Theme Sync */
  function syncTheme() {
    const saved = localStorage.getItem(THEME_KEY);
    const isDark = saved === 'dark';
    if (isDark) {
      document.body.setAttribute('data-ds-dark-theme', '');
    } else {
      document.body.removeAttribute('data-ds-dark-theme');
    }
    return isDark;
  }

  function setTheme(isDark) {
    localStorage.setItem(THEME_KEY, isDark ? 'dark' : 'light');
    syncTheme();
    document.querySelectorAll('iframe').forEach(frame => {
      try {
        frame.contentWindow.postMessage({ type: 'theme-sync', dark: isDark }, '*');
      } catch (e) {
        // ignore
      }
    });
  }

  /* Navigation */
  function navigate(pageFile, hash) {
    const targetHash = hash ? (hash.startsWith('#') ? hash : '#' + hash) : '';
    if (window.parent && window.parent !== window) {
      try {
        window.parent.postMessage({ type: 'navigate', page: pageFile, hash: targetHash }, '*');
        return;
      } catch (e) {
        // fallback to local navigation
      }
    }
    window.location.href = pageFile + targetHash;
  }

  /* Annotation Modal */
  let activeModal = null;

  function closeAnnoModal() {
    if (activeModal) {
      activeModal.remove();
      activeModal = null;
    }
  }

  function openAnnoModal(annoId, annoTitle, opts) {
    closeAnnoModal();
    const options = opts || {};
    const existing = getAnnotation(annoId);
    let selectedDec = (existing && existing.decision) || options.defaultDecision || 'modify';

    const bg = document.createElement('div');
    bg.className = 'anno-modal-bg';
    bg.setAttribute('role', 'dialog');
    bg.setAttribute('aria-modal', 'true');

    const decButtonsHtml = ['keep', 'modify', 'add', 'cut'].map(k => {
      const m = DECISION_META[k];
      const cls = selectedDec === k ? 'anno-dec-btn active' : 'anno-dec-btn';
      return '<button type="button" class="' + cls + '" data-dec="' + k + '">' + m.actionLabel + '</button>';
    }).join('');

    bg.innerHTML = [
      '<div class="anno-modal">',
      '  <div class="bt-modal-head">',
      '    <div>',
      '      <div style="font-size:14px;font-weight:600;">评审批注</div>',
      '      <div style="font-size:12px;color:var(--bt-ink-2);margin-top:2px;">' + escapeHtml(annoTitle) + '</div>',
      '    </div>',
      '    <button type="button" class="bt-btn sm ghost" data-close aria-label="关闭">✕</button>',
      '  </div>',
      '  <div class="bt-modal-body">',
      '    <div class="bt-field-label" style="margin-bottom:6px;">评审结论</div>',
      '    <div class="anno-decisions">' + decButtonsHtml + '</div>',
      '    <div class="bt-field">',
      '      <label class="bt-field-label" for="tone-anno-note">批注说明</label>',
      '      <textarea id="tone-anno-note" class="bt-textarea" aria-label="批注说明">' + escapeHtml((existing && existing.note) || '') + '</textarea>',
      '    </div>',
      '  </div>',
      '  <div class="bt-modal-foot" style="justify-content:space-between;">',
      existing ? '<button type="button" class="bt-btn sm danger" data-delete>删除批注</button>' : '<span></span>',
      '    <div class="bt-flex">',
      '      <button type="button" class="bt-btn sm" data-close>取消</button>',
      '      <button type="button" class="bt-btn sm pri" data-save>保存批注</button>',
      '    </div>',
      '  </div>',
      '</div>'
    ].join('');

    bg.addEventListener('click', e => {
      if (e.target === bg || e.target.closest('[data-close]')) {
        closeAnnoModal();
        return;
      }
      const decBtn = e.target.closest('.anno-dec-btn');
      if (decBtn) {
        selectedDec = decBtn.getAttribute('data-dec');
        bg.querySelectorAll('.anno-dec-btn').forEach(b => {
          b.classList.toggle('active', b === decBtn);
        });
        return;
      }
      if (e.target.closest('[data-save]')) {
        const noteEl = bg.querySelector('#tone-anno-note');
        saveAnnotation({
          id: annoId,
          title: annoTitle,
          page: options.page || currentPageName(),
          pageFile: options.pageFile || currentPageFile(),
          decision: selectedDec,
          note: noteEl ? noteEl.value : ''
        });
        closeAnnoModal();
        toast('已保存批注：' + annoTitle);
        return;
      }
      if (e.target.closest('[data-delete]')) {
        deleteAnnotation(annoId);
        closeAnnoModal();
        toast('已删除批注');
      }
    });

    document.body.appendChild(bg);
    activeModal = bg;
    const ta = bg.querySelector('#tone-anno-note');
    if (ta) ta.focus();
  }

  function escapeHtml(str) {
    return String(str || '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  }

  function updatePillEl(target, pill) {
    const id = target.getAttribute('data-anno-id');
    const rec = getAnnotation(id);
    pill.className = 'anno-pill';
    if (rec) {
      const meta = DECISION_META[rec.decision] || DECISION_META.modify;
      pill.classList.add('has-anno', meta.cls);
      pill.textContent = meta.label + (rec.note ? ' (1)' : '');
      pill.title = rec.note ? (meta.label + '：' + rec.note) : meta.label;
      target.setAttribute('data-anno-state', rec.decision);
    } else {
      pill.textContent = '+ 批注';
      pill.title = '添加评审批注';
      target.removeAttribute('data-anno-state');
    }
  }

  function scanAnnotations(root) {
    const container = root || document;
    const targets = container.querySelectorAll('[data-anno-id]');
    targets.forEach(target => {
      target.classList.add('anno-target');
      const id = target.getAttribute('data-anno-id');
      const title = target.getAttribute('data-anno-title') || id;
      let pill = null;
      for (let i = 0; i < target.children.length; i++) {
        if (target.children[i].classList && target.children[i].classList.contains('anno-pill')) {
          pill = target.children[i];
          break;
        }
      }
      if (!pill) {
        pill = document.createElement('button');
        pill.type = 'button';
        pill.className = 'anno-pill';
        pill.setAttribute('aria-label', '评审批注：' + title);
        pill.addEventListener('click', e => {
          e.preventDefault();
          e.stopPropagation();
          openAnnoModal(id, title);
        });
        target.appendChild(pill);
      }
      updatePillEl(target, pill);
    });
  }

  function refreshAnnoPills() {
    document.querySelectorAll('[data-anno-id]').forEach(target => {
      for (let i = 0; i < target.children.length; i++) {
        if (target.children[i].classList && target.children[i].classList.contains('anno-pill')) {
          updatePillEl(target, target.children[i]);
          break;
        }
      }
    });
  }

  /* Message & Storage Listeners */
  window.addEventListener('message', e => {
    if (!e.data || typeof e.data !== 'object') return;
    if (e.data.type === 'theme-sync') {
      if (e.data.dark) {
        document.body.setAttribute('data-ds-dark-theme', '');
      } else {
        document.body.removeAttribute('data-ds-dark-theme');
      }
    } else if (e.data.type === 'anno-updated') {
      refreshAnnoPills();
    }
  });

  window.addEventListener('storage', e => {
    if (e.key === THEME_KEY) syncTheme();
    if (e.key === STORAGE_KEY) refreshAnnoPills();
  });

  window.addEventListener('keydown', e => {
    if (e.key === 'Escape' && activeModal) {
      closeAnnoModal();
    }
  });

  document.addEventListener('DOMContentLoaded', () => {
    syncTheme();
    scanAnnotations();
  });

  window.ToneProto = {
    navigate: navigate,
    toast: toast,
    getAnnotations: getAnnotations,
    getAnnotation: getAnnotation,
    saveAnnotation: saveAnnotation,
    deleteAnnotation: deleteAnnotation,
    addGlobalAnnotation: addGlobalAnnotation,
    exportMarkdown: exportMarkdown,
    exportJSON: exportJSON,
    syncTheme: syncTheme,
    setTheme: setTheme,
    scanAnnotations: scanAnnotations,
    openAnnoModal: openAnnoModal,
    DECISION_META: DECISION_META
  };
})();
