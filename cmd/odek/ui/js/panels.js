// Inspector drawer: three workspaces (now / memory / ops). The session list
// lives in the topbar session rail, not in the inspector.
// Opened via the topbar button or ⌘. All data flows through js/api.js.
import { S, getSessionToken } from './state.js';
import { showToast, announce, escapeHtml, isDialogOpen, openDialog, plural } from './utils.js';
import {
  getMemory, previewMemory, applyMemoryPreview, addMemoryFact, removeMemoryFact, promoteEpisode, discardEpisode, consolidateMemory,
  getSkills, getTools, promoteSkill,
  listRuns, getRun, getSkill, cancelRun, answerRunApproval, getEvents,
  listJobs, getJobOutput, stopJob, listSubagents,
  getConfig, getMCPServers, getConnections, kickConnection, getUsage,
} from './api.js';
// Plan panel lives in its own module (session-switch hooks from sessions.js
// need it without dragging the whole drawer along); its lifecycle is wired
// into the tab dispatch here like every other panel.
import { refreshPlanPanel, startPlanPolling, stopPlanPolling } from './plan.js';
import { trustLabel } from './approvals.js';
import { renderResult } from './results.js';
import { promoteAvailability, promoteConfirmText, promoteErrorOutcome, promoteSuccessText, shortHash } from './episodes.js';
import { paintIntent } from './render.js';

const drawer = document.getElementById('panels');
const overlay = document.getElementById('panels-overlay');

// ── Drawer shell ──
function syncModal(){
 const modal=drawer.classList.contains('active') && !matchMedia('(min-width: 1100px)').matches;
 drawer.setAttribute('aria-modal',String(modal));drawer.setAttribute('role',modal?'dialog':'complementary');
 for(const id of ['main','topbar','session-rail']){const el=document.getElementById(id);if(el)el.inert=modal;}
}
if(typeof matchMedia==='function')matchMedia('(min-width: 1100px)').addEventListener?.('change',syncModal);

let panelOpener = null;
S.panelSurface = 'task';
S.setPanelSurface = surface => {
  S.panelSurface = surface;
  drawer.querySelectorAll('.ptab').forEach(tab => { tab.hidden = tab.dataset.surface !== surface; });
};
S.setPanelSurface('task');
export function togglePanels(force) {
  const wasOpen = drawer.classList.contains('active');
  const want = force != null ? force : !wasOpen;
  if(want && !wasOpen) panelOpener=document.activeElement;
  drawer.inert=!want;
  drawer.classList.toggle('active', want);
  document.body.classList.toggle('inspector-open', want);
  overlay.classList.toggle('active', want);
  drawer.setAttribute('aria-hidden', want ? 'false' : 'true');
  if(typeof matchMedia==='function')syncModal();
  const pbtn = document.getElementById('panels-btn');
  if (pbtn) pbtn.setAttribute('aria-expanded', String(want));
  if (want) {
    refreshActivePanel();
    const tab = drawer.querySelector('.ptab.active');
    if (tab && tab.focus) tab.focus();
  } else {
    stopRunPolling();
    stopPlanPolling();
    stopJobsPolling();
    stopAgentsPolling();
    // Only a drawer that was open hands focus back to its opener; closing
    // an already-closed inspector (session switches) leaves focus alone.
    if (wasOpen) { if (panelOpener?.isConnected && panelOpener.focus) panelOpener.focus(); else if(pbtn?.focus) pbtn.focus(); }
  }
}
S.closePanels = () => togglePanels(false);

function activeWorkspace() {
  const tab = drawer.querySelector('.ptab.active');
  return tab ? tab.dataset.tab : '';
}

export function badgeNow() {
  const tab = document.getElementById('ptab-now');
  if (!tab) return;
  const jobs = S.jobs || [];
  const live = !!S.busy || jobs.some((j) => j.status === 'running');
  tab.classList.toggle('live', live);
}

function workspaceOpen(name) {
  if (typeof document.hidden === 'boolean' && document.hidden) return false;
  if (!drawer || !drawer.classList.contains('active')) return false;
  const tab = drawer.querySelector('.ptab.active');
  return !!(tab && tab.dataset.tab === name);
}

function refreshActivePanel() {
  const name = activeWorkspace();
  if (!name) return;
  if (name !== 'now') {
    stopPlanPolling();
    stopJobsPolling();
    stopAgentsPolling();
  }
  if (name !== 'ops') stopRunPolling();
  if (name === 'now') {
    refreshPlanPanel();
    startPlanPolling();
    loadJobs();
    loadAgents();
    badgeNow();
  } else if (name === 'memory') {
    loadMemory();
    loadSkills();
  } else if (name === 'ops') {
    loadRuns();
    loadEvents();
    loadConfig();
    loadTools();
    S.loadManagement?.('ops');
  } else if (name === 'outputs') {
    S.loadArtifacts?.();
  }
}

drawer.querySelectorAll('.ptab').forEach(btn => {
  btn.addEventListener('click', () => {
    drawer.querySelectorAll('.ptab').forEach(b => {
      b.classList.toggle('active', b === btn);
      b.setAttribute('aria-selected', String(b === btn));
      b.tabIndex = b === btn ? 0 : -1;
    });
    drawer.querySelectorAll('.ppanel').forEach(p => {
      const on = p.dataset.panel === btn.dataset.tab;
      p.classList.toggle('active', on);
      p.hidden = !on;
      p.setAttribute('aria-hidden', String(!on));
    });
    btn.scrollIntoView?.({block:'nearest',inline:'nearest'});
    refreshActivePanel();
  });
});
const tabsEl = document.getElementById('panels-tabs');
if (tabsEl) {
  tabsEl.addEventListener('keydown', (e) => {
    const tabs = Array.from(drawer.querySelectorAll('.ptab')).filter(tab => !tab.hidden);
    const i = tabs.indexOf(document.activeElement);
    if (i < 0) return;
    let next = -1;
    if (e.key === 'ArrowRight') next = (i + 1) % tabs.length;
    else if (e.key === 'ArrowLeft') next = (i - 1 + tabs.length) % tabs.length;
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = tabs.length - 1;
    if (next < 0) return;
    e.preventDefault();
    tabs[next].click();
    if (tabs[next].focus) tabs[next].focus();
  });
}
document.addEventListener('keydown',e=>{
  if(!drawer.classList.contains('active') || isDialogOpen())return;
  const prefs=document.getElementById('prefs-popover');
  if(prefs&&!prefs.hidden)return;
  if(e.key==='Escape'){e.preventDefault();togglePanels(false);return;}
  if(e.key!=='Tab' || (typeof matchMedia==='function' && matchMedia('(min-width: 1100px)').matches))return;
  const items=Array.from(drawer.querySelectorAll('button,input,select,textarea,[tabindex="0"]')).filter(el=>!el.disabled && !el.hidden && el.tabIndex!==-1 && !el.closest('[hidden]'));
  const first=items[0],last=items[items.length-1];
  if(e.shiftKey && (document.activeElement===first || !drawer.contains(document.activeElement))){e.preventDefault();last?.focus();}
  else if(!e.shiftKey && (document.activeElement===last || !drawer.contains(document.activeElement))){e.preventDefault();first?.focus();}
});
document.getElementById('panels-close').addEventListener('click', () => togglePanels(false));
overlay.addEventListener('click', () => togglePanels(false));

// ── Memory panel ──
S.refreshKnowledge=()=>{if(workspaceOpen('memory')){loadMemory();loadSkills();}};
async function loadMemory() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const userList = document.getElementById('mf-user-list');
  const envList = document.getElementById('mf-env-list');
  const pendingList = document.getElementById('mf-pending-list');
  try {
    const mem = await getMemory();
    if (!current()) return;
    renderFacts(userList, (mem.facts && mem.facts.user) || [], 'user');
    renderFacts(envList, (mem.facts && mem.facts.env) || [], 'env');
    const uc = document.getElementById('mf-user-count');
    const ec = document.getElementById('mf-env-count');
    if (uc) uc.textContent = ((mem.facts && mem.facts.user) || []).length + '/' + (mem.fact_limits ? mem.fact_limits.user : '—');
    if (ec) ec.textContent = ((mem.facts && mem.facts.env) || []).length + '/' + (mem.fact_limits ? mem.fact_limits.env : '—');
    renderPending(pendingList, (mem.episodes && mem.episodes.pending) || []);
    S.knowledgeNeedsReview=!!mem.episodes?.pending?.length;
    S.refreshSupervision?.();
  } catch (err) {
    if (!current()) return;
    userList.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}

function renderFacts(container, facts, target) {
  container.textContent = '';
  if (!facts.length) {
    const el = document.createElement('div');
    el.className = 'mf-empty';
    el.textContent = 'no facts yet';
    container.appendChild(el);
    return;
  }
  facts.forEach(fact => {
    const row = document.createElement('div');
    row.className = 'mf-fact';
    const text = document.createElement('span');
    text.className = 'mf-fact-text';
    text.textContent = fact;
    const del = document.createElement('button');
    del.className = 'mf-fact-del';
    del.title = 'Remove fact';
    del.textContent = '✕';
    del.addEventListener('click', async () => {
      del.disabled = true;
      try {
        await removeMemoryFact(target, fact);
        showToast('fact removed');
        loadMemory();
      } catch (err) {
        del.disabled = false;
        showToast('remove failed: ' + err.message);
      }
    });
    row.append(text, del);
    container.appendChild(row);
  });
}

function renderPending(container, pending) {
  container.textContent = '';
  const count = document.getElementById('mf-pending-count');
  if (count) count.textContent = String(pending.length);
  if (!pending.length) {
    const el = document.createElement('div');
    el.className = 'mf-empty';
    el.textContent = 'no episodes pending review';
    container.appendChild(el);
    return;
  }
  pending.forEach(ep => {
    const row = document.createElement('div');
    row.className = 'mf-episode';
    const body = document.createElement('div');
    body.className = 'mf-episode-body';
    const meta = document.createElement('div');
    meta.className = 'mf-episode-meta';
    meta.textContent = (ep.session_id || '').slice(0, 12) + ' · ' + plural(ep.turns || 0, 'turn') +
      (ep.created_at ? ' · ' + new Date(ep.created_at).toLocaleString() : '') +
      (ep.summary_sha256 ? ' · sha256 ' + shortHash(ep.summary_sha256) : '');
    const summary = document.createElement('div');
    summary.className = 'mf-episode-summary';
    summary.textContent = ep.summary || '';
    body.append(meta, summary);
    if (ep.provenance && ep.provenance.sources && ep.provenance.sources.length) {
      const src = document.createElement('div');
      src.className = 'mf-episode-sources';
      src.textContent = 'sources: ' + ep.provenance.sources.join(', ');
      body.appendChild(src);
    }
    const promote = document.createElement('button');
    promote.className = 'mf-promote';
    promote.textContent = 'promote';
    const avail = promoteAvailability(ep);
    promote.title = avail.ok
      ? 'Mark this episode as trusted — it becomes recallable in future sessions'
      : 'Cannot promote: ' + avail.reason;
    promote.disabled = !avail.ok;
    if (!avail.ok) {
      // Disabled buttons show no tooltip on touch devices and some browsers;
      // the reason is visible text tied to the button for screen readers.
      const why = document.createElement('div');
      why.className = 'mf-episode-sources';
      why.id = 'mf-promote-why-' + Math.random().toString(36).slice(2);
      why.textContent = 'cannot promote here: ' + avail.reason;
      body.appendChild(why);
      promote.setAttribute('aria-describedby', why.id);
    }
    promote.addEventListener('click', async () => {
      if (!promoteAvailability(ep).ok) return;
      promote.disabled = true;
      if (!window.confirm(promoteConfirmText(ep))) {
        promote.disabled = false;
        return;
      }
      try {
        const result = await promoteEpisode(ep.session_id, ep.summary_sha256);
        showToast(promoteSuccessText(result));
        announce('Episode promoted');
        loadMemory();
      } catch (err) {
        const outcome = promoteErrorOutcome(err);
        showToast(outcome.message);
        announce(outcome.message);
        if (outcome.reload) {
          await loadMemory();
          // A successful reload re-renders the list and detaches this row;
          // if it is still attached the reload failed, so keep it usable.
          if (promote.isConnected) promote.disabled = false;
        } else {
          promote.disabled = false;
        }
      }
    });
    const discard = document.createElement('button');
    discard.className = 'mf-discard';
    discard.textContent = 'discard';
    discard.title = 'Remove this episode permanently — it is never recalled';
    discard.addEventListener('click', async () => {
      discard.disabled = true;
      if (!window.confirm('Discard this episode permanently? It is removed from memory and never recalled.')) {
        discard.disabled = false;
        return;
      }
      try {
        await discardEpisode(ep.session_id);
        showToast('episode discarded');
        announce('Episode discarded');
        loadMemory();
      } catch (err) {
        discard.disabled = false;
        showToast('discard failed: ' + err.message);
      }
    });
    row.append(body, promote, discard);
    container.appendChild(row);
  });
}

// Fact add rows (user + env)
function wireFactAdd(inputId, btnId, target) {
  const input = document.getElementById(inputId);
  const btn = document.getElementById(btnId);
  const commit = async () => {
    const content = input.value.trim();
    if (!content) return;
    btn.disabled = true;
    try {
      await addMemoryFact(target, content);
      input.value = '';
      showToast('fact added');
      loadMemory();
    } catch (err) {
      showToast('add failed: ' + err.message);
    } finally {
      btn.disabled = false;
    }
  };
  btn.addEventListener('click', commit);
  input.addEventListener('keydown', (e) => {
    e.stopPropagation();
    if (e.key === 'Enter') { e.preventDefault(); commit(); }
  });
}
wireFactAdd('mf-user-input', 'mf-user-add', 'user');
wireFactAdd('mf-env-input', 'mf-env-add', 'env');

function wireConsolidate(btnId, target) {
  const btn = document.getElementById(btnId);
  if (!btn) return;
  btn.addEventListener('click', async () => {
    const version = S.viewVersion;
    btn.disabled = true;
    try {
      const preview = await previewMemory(target);
      if (version !== S.viewVersion) return;
      const card=document.createElement('section');card.className='management-card';card.dataset.memoryPreview='true';
      const title=document.createElement('h4');title.textContent='Review proposed memory changes';card.appendChild(title);
      renderResult(card,{name:'diff',output:'--- Current facts\n+++ Proposed facts\n'+(preview.before||[]).map(x=>'- '+x).join('\n')+'\n'+(preview.after||[]).map(x=>'+ '+x).join('\n')});
      const apply=document.createElement('button');apply.type='button';apply.className='management-action';apply.textContent='Apply reviewed changes';
      apply.addEventListener('click',async()=>{apply.disabled=true;try{await applyMemoryPreview(target,preview);card.remove();loadMemory();showToast('Memory updated');}catch(e){showToast(e.message);apply.disabled=false;}});
      const cancel=document.createElement('button');cancel.type='button';cancel.className='management-action';cancel.textContent='Discard';cancel.addEventListener('click',()=>card.remove());card.append(apply,cancel);btn.insertAdjacentElement('afterend',card);
    } catch (err) {
      showToast('consolidate failed: ' + err.message);
    } finally {
      btn.disabled = false;
    }
  });
}
wireConsolidate('mf-user-consolidate', 'user');
wireConsolidate('mf-env-consolidate', 'env');

// ── Skills panel ──
async function loadSkills() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const list = document.getElementById('skills-list');
  try {
    const data = await getSkills();
    if (!current()) return;
    const skills = (data && data.skills) || [];
    list.textContent = '';
    if (!skills.length) {
      const el = document.createElement('div');
      el.className = 'mf-empty';
      el.textContent = 'no skills discovered';
      list.appendChild(el);
      return;
    }
    skills.forEach(sk => {
      const row = document.createElement('div');
      row.className = 'sk-row';
      const head = document.createElement('div');
      head.className = 'sk-head';
      const name = document.createElement('span');
      name.className = 'sk-name';
      name.textContent = sk.name;
      head.appendChild(name);
      if (sk.needs_review) {
        const b = document.createElement('span');
        b.className = 'sk-badge warn';
        b.title = 'Pinned NeedsReview — excluded from trigger matching until promoted with `odek skill promote`';
        b.textContent = 'needs review';
        head.appendChild(b);
      }
      if (sk.untrusted) {
        const b = document.createElement('span');
        b.className = 'sk-badge danger';
        b.title = 'Originating session ingested external content';
        b.textContent = 'untrusted';
        head.appendChild(b);
      }
      if (sk.auto_load) {
        const b = document.createElement('span');
        b.className = 'sk-badge ok';
        b.textContent = 'auto';
        head.appendChild(b);
      }
      if (sk.usage_count > 0) {
        const b = document.createElement('span');
        b.className = 'sk-badge';
        b.textContent = '×' + sk.usage_count;
        head.appendChild(b);
      }
      const desc = document.createElement('div');
      desc.className = 'sk-desc';
      desc.textContent = sk.description || '';
      const src = document.createElement('div');
      src.className = 'sk-src';
      src.textContent = sk.source || '';
      row.append(head, desc, src);
      const review = document.createElement('details'); review.className = 'skill-review';
      const summary = document.createElement('summary'); summary.textContent = 'Review content and provenance'; review.appendChild(summary);
      review.addEventListener('toggle', async () => { if (!review.open || review.dataset.loaded) return; try {const full = await getSkill(sk.name); const body = document.createElement('pre');body.className='skill-body';body.textContent=full.body || '';const provenance=document.createElement('pre');provenance.className='skill-body';provenance.textContent=JSON.stringify(full.provenance || {},null,2);review.append(body,provenance);review.dataset.path=(full.source && full.source.path) || '';review.dataset.sha256=full.sha256 || '';review.dataset.loaded='1';}catch(e){showToast(e.message);} });
      row.appendChild(review);
      if (sk.needs_review) {
        const actions = document.createElement('div');
        actions.className = 'sk-actions';
        const promo = document.createElement('button');
        promo.className = 'sk-promote';
        promo.textContent = sk.requires_force ? 'force promote' : 'promote';
        promo.addEventListener('click', async () => {
          if (!review.dataset.loaded || !review.open) { review.open = true; showToast('Review the skill content before promoting it'); return; }
          if (!review.dataset.path || !review.dataset.sha256) { showToast('The review did not identify the skill file; reload the panel'); return; }
          if (sk.requires_force && !window.confirm('This skill comes from a project directory or an untrusted source. Promote it with force so it can load without review?')) return;
          promo.disabled = true;
          try {
            // Bound to the reviewed file: the server promotes that copy only
            // while its content still matches what was shown.
            await promoteSkill(sk.name, !!sk.requires_force, { path: review.dataset.path, sha256: review.dataset.sha256 });
            showToast('skill promoted');
            loadSkills();
          } catch (err) {
            if (!current()) return;
            promo.disabled = false;
            showToast('promote failed: ' + err.message);
          }
        });
        actions.appendChild(promo);
        row.appendChild(actions);
      }
      list.appendChild(row);
    });
  } catch (err) {
    if (!current()) return;
    list.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}

// ── Tools panel ──
async function loadTools() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const list = document.getElementById('tools-list');
  try {
    const data = await getTools();
    if (!current()) return;
    const tools = (data && data.tools) || [];
    list.textContent = '';
    const header = document.createElement('div');
    header.className = 'tools-summary';
    header.textContent = tools.filter(t => t.enabled).length + ' of ' + tools.length +
      ' enabled' + (data && data.mcp_servers ? ' · ' + plural(data.mcp_servers, 'MCP server') : '');
    list.appendChild(header);
    const query=(document.getElementById('tools-search')?.value || '').toLowerCase();
    tools.filter(t=>!query||(t.name+' '+(t.description||'')).toLowerCase().includes(query)).forEach(t => {
      const row = document.createElement('div');
      row.className = 'tool-row' + (t.enabled ? '' : ' off');
      const name = document.createElement('span');
      name.className = 'tool-name';
      name.textContent = t.name;
      const state = document.createElement('span');
      state.className = 'tool-state ' + (t.enabled ? 'ok' : 'off');
      state.textContent = t.enabled ? 'on' : 'off';
      const info = document.createElement('details'); info.className = 'tool-catalog-detail';
      const summary = document.createElement('summary');summary.textContent = 'Details';info.appendChild(summary);
      const desc = document.createElement('p');desc.textContent=t.description || 'Description unavailable';
      const schema = document.createElement('pre');schema.textContent=JSON.stringify(t.schema || {},null,2);
      info.append(desc,schema);if(t.reason){const reason=document.createElement('p');reason.textContent=t.reason;info.appendChild(reason);}
      row.append(name, state, info);
      list.appendChild(row);
    });
  } catch (err) {
    if (!current()) return;
    list.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}


// ── Runs panel ─────────────────────────────────────────────────────────
// Polls /api/runs while the tab is visible. Pending approvals render with
// approve/deny/trust actions wired to the REST approval bridge.

let runsPollTimer = null;

function stopRunPolling() {
  if (runsPollTimer) clearInterval(runsPollTimer);
  runsPollTimer = null;
}

async function loadRuns() {
  const version = S.viewVersion;
  stopRunPolling();
  await refreshRuns();
  if (version !== S.viewVersion || !workspaceOpen('ops')) return;
  runsPollTimer = setInterval(refreshRuns, 3000);
}

const RUN_STATUS_CLASS = {
  running: 'run-st-run',
  waiting_approval: 'run-st-wait',
  completed: 'run-st-done',
  failed: 'run-st-fail',
  cancelled: 'run-st-cancel',
};

let lastRunsSig = '';
async function refreshRuns() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const list = document.getElementById('runs-list');
  if (!workspaceOpen('ops')) {
    stopRunPolling();
    return;
  }
  try {
    const data = await listRuns(30);
    if (!current()) return;
    const runs = (data && data.runs) || [];
    // Flicker guard: skip the rebuild when nothing changed.
    const sig = JSON.stringify(runs.map(r => [
      r.id,
      r.status,
      r.error || '',
      r.ended_at || r.updated_at || r.finished_at || '',
      (r.pending_approvals || []).map(a => a.id),
      r.input_tokens || 0,
      r.output_tokens || 0,
      (r.result || '').length,
    ]));
    if (sig === lastRunsSig && list && list.children.length) return;
    lastRunsSig = sig;
    const preserved=new Map();
    list.querySelectorAll('.run-row').forEach(row=>{const detail=row.querySelector('.run-detail');if(detail?.open)preserved.set(row.dataset.runId,detail);});
    list.textContent = '';
    const header = document.createElement('div');
    header.className = 'tools-summary';
    header.textContent = plural(runs.length, 'run') + ' · ' + ((data && data.active) || 0) + ' active';
    list.appendChild(header);
    if (!runs.length) {
      const el = document.createElement('div');
      el.className = 'mf-empty';
      el.textContent = 'no runs yet — POST /api/prompt or prompt from the chat';
      list.appendChild(el);
      return;
    }
    runs.forEach(run => {const row=renderRunRow(run);const detail=preserved.get(run.id);if(detail){row.querySelector('.run-detail')?.remove();row.appendChild(detail);}list.appendChild(row);});
  } catch (err) {
    if (!current()) return;
    lastRunsSig = '';
    list.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}

function renderRunRow(run) {
  const row = document.createElement('div');
  row.className = 'run-row';
  row.dataset.runId=run.id;

  const head = document.createElement('div');
  head.className = 'run-head';
  const status = document.createElement('span');
  status.className = 'run-status ' + (RUN_STATUS_CLASS[run.status] || '');
  status.textContent = run.status || '?';
  const idEl = document.createElement('span');
  idEl.className = 'run-id';
  idEl.textContent = run.task || (run.id || '').slice(0, 14);idEl.title=run.id || '';
  const when = document.createElement('span');
  when.className = 'run-when';
  when.textContent = run.started_at ? new Date(run.started_at).toLocaleTimeString() : '';
  const metaBits = [];
  if (run.input_tokens > 0) metaBits.push('⇥ ' + run.input_tokens);
  if (run.output_tokens > 0) metaBits.push('↦ ' + run.output_tokens);
  const meta = document.createElement('span');
  meta.className = 'run-meta';
  meta.textContent = metaBits.join(' · ');
  head.append(status, idEl, meta, when);

  const body = document.createElement('div');
  body.className = 'run-body';
  const sess = document.createElement('div');
  sess.className = 'run-session';
  sess.textContent = run.session_id ? 'session ' + run.session_id.slice(0, 8) : 'new session';
  body.appendChild(sess);

  if (run.result) {
    const res = document.createElement('div');
    res.className = 'run-result';
    res.textContent = run.result.length > 300 ? run.result.slice(0, 300) + '…' : run.result;
    body.appendChild(res);
  }
  if (run.error) {
    const errEl = document.createElement('div');
    errEl.className = 'run-error';
    errEl.textContent = run.error;
    body.appendChild(errEl);
  }

  const details = document.createElement('details');
  details.className = 'run-detail';
  const summary = document.createElement('summary'); summary.textContent = 'Full run details'; details.appendChild(summary);
  const detailBody = document.createElement('div');
  const refreshDetail = document.createElement('button');
  refreshDetail.type = 'button'; refreshDetail.className = 'management-action'; refreshDetail.textContent = 'Refresh details';
  const loadDetail = async () => {
    refreshDetail.disabled = true;
    try {
      const full = await getRun(run.id);
      detailBody.textContent = '';
      renderResult(detailBody, {name:'run', output:full.result || full.error || 'Run still in progress'});
      details.dataset.loaded = '1';
    } catch(e) { showToast(e.message); }
    finally { refreshDetail.disabled = false; }
  };
  refreshDetail.addEventListener('click', loadDetail);
  details.append(refreshDetail, detailBody);
  details.addEventListener('toggle', () => { if (details.open && !details.dataset.loaded) loadDetail(); });
  if (run.session_id) { const open = document.createElement('button'); open.type = 'button'; open.className = 'management-action'; open.textContent = 'Open session'; open.addEventListener('click', async () => { const {loadAndRenderSession} = await import('./sessions.js'); await loadAndRenderSession(run.session_id); }); body.appendChild(open); }
  row.append(head, body, details);

  // Pending approvals — inline approve/deny/trust.
  const pending = run.pending_approvals || [];
  pending.forEach(ap => {
    const card = document.createElement('div');
    card.className = 'run-approval';
    const cmd = document.createElement('pre');
    cmd.className = 'run-approval-cmd';
    cmd.textContent = ap.risk + ': ' + (ap.command || '');
    const actions = document.createElement('div');
    actions.className = 'run-approval-actions';
    const feedback=document.createElement('p');feedback.className='management-note';feedback.setAttribute('role','status');
    let pending=false;
    let confirmationInput;
    if(ap.friction || ap.requires_confirmation){const label=document.createElement('label');label.className='management-field';label.textContent='Type approve to confirm';confirmationInput=document.createElement('input');confirmationInput.className='ac-friction-input';label.appendChild(confirmationInput);card.appendChild(label);card.dataset.shownAt=String(Date.now());}
    const mk = (label, action, cls) => {
      const b = document.createElement('button');
      b.className = 'run-approval-btn ' + cls;
      b.textContent = label;
      if (action === 'trust' && ap.allow_trust === false) b.style.display = 'none';
      b.addEventListener('click', async () => {
        if(pending)return;
        let confirmation;
        if(confirmationInput && action!=='deny'){
          confirmation=confirmationInput.value.trim();
          if(confirmation!=='approve' || (ap.friction && Date.now()-Number(card.dataset.shownAt)<1500)){feedback.textContent='Type approve and pause before submitting.';confirmationInput.focus();return;}
          confirmation=action;
        }
        pending=true;actions.querySelectorAll('button').forEach(button=>{button.disabled=true;});feedback.textContent='Sending decision…';
        try {
          await answerRunApproval(run.id, ap.id, action, confirmation);
          feedback.textContent='Decision accepted by server.';S.recordDecision?.({id:ap.id,kind:'approval',command:ap.command,risk:ap.risk,action,state:'accepted'});
          refreshRuns();
        } catch (e) {
          pending=false;actions.querySelectorAll('button').forEach(button=>{button.disabled=false;});feedback.textContent='Decision not confirmed.';
          showToast('approval failed: ' + e.message);
        }
      });
      return b;
    };
    actions.append(mk('deny', 'deny', 'deny'), mk(trustLabel(ap.risk).replace('until disconnect','for this run'), 'trust', 'trust'), mk('approve', 'approve', 'approve'));
    card.append(cmd, actions, feedback);
    row.appendChild(card);
  });

  // Cancel for live runs.
  if (run.status === 'running' || run.status === 'waiting_approval') {
    const cancel = document.createElement('button');
    cancel.className = 'run-cancel';
    cancel.textContent = 'cancel';
    cancel.addEventListener('click', async () => {
      cancel.disabled = true;
      try {
        await cancelRun(run.id);
        refreshRuns();
      } catch (e) {
        cancel.disabled = false;
        showToast('cancel failed: ' + e.message);
      }
    });
    row.appendChild(cancel);
  }
  return row;
}

// ── Events panel ───────────────────────────────────────────────────────

async function loadEvents() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const list = document.getElementById('events-list');
  if (document.getElementById('events-session-filter')?.checked && !sid) {
    list.textContent = 'No events in this new session.'; return;
  }
  try {
    const data = await getEvents({ limit: 100, sessionId: document.getElementById('events-session-filter')?.checked ? S.sessionId || '' : '' });
    if (!current()) return;
    const evs = (data && data.events) || [];
    list.textContent = '';
    const header = document.createElement('div');
    header.className = 'tools-summary';
    header.textContent = plural(evs.length, 'recent event') + ' — newest last';
    list.appendChild(header);
    if (!evs.length) {
      const el = document.createElement('div');
      el.className = 'mf-empty';
      el.textContent = 'no runtime events yet — run a prompt';
      list.appendChild(el);
      return;
    }
    const query=(document.getElementById('events-search')?.value || '').toLowerCase();
    evs.filter(ev=>!query||JSON.stringify(ev).toLowerCase().includes(query)).forEach(ev => {
      const row = document.createElement('div');
      row.className = 'event-row';
      const t = document.createElement('span');
      t.className = 'event-type';
      t.textContent = ev.type || '?';
      const when = document.createElement('span');
      when.className = 'event-when';
      when.textContent = ev.timestamp ? new Date(ev.timestamp).toLocaleTimeString() : '';
      const ctx = document.createElement('span');
      ctx.className = 'event-ctx';
      const bits = [];
      if (ev.iteration) bits.push('iter ' + ev.iteration);
      if (ev.tool) bits.push(ev.tool);
      if (ev.run_id) bits.push((ev.run_id || '').slice(0, 12));
      ctx.textContent = bits.join(' · ');
      row.append(t, ctx, when);
      const details=document.createElement('details');details.className='event-details';const summary=document.createElement('summary');summary.textContent='Details';const body=document.createElement('pre');body.textContent=JSON.stringify(ev,null,2);details.append(summary,body);row.appendChild(details);
      list.appendChild(row);
    });
  } catch (err) {
    if (!current()) return;
    list.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}

// ── Jobs / agents / config ────────────────────────────────────────────
// lastRunsSig is reset in refreshRuns' error path, not here — this catch
// belongs to loadEvents, which has its own render cycle.

let jobsPollTimer = null;
let agentsPollTimer = null;
let lastJobsSig = '';

function stopJobsPolling() {
  if (jobsPollTimer) clearInterval(jobsPollTimer);
  jobsPollTimer = null;
}
function stopAgentsPolling() {
  if (agentsPollTimer) clearInterval(agentsPollTimer);
  agentsPollTimer = null;
}

async function loadJobs() {
  const version = S.viewVersion;
  stopJobsPolling();
  await refreshJobs();
  if (version !== S.viewVersion || !workspaceOpen('now')) return;
  jobsPollTimer = setInterval(refreshJobs, 3000);
}

async function refreshJobs() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const list = document.getElementById('jobs-list');
  if (!list) return;
  if (!workspaceOpen('now')) { stopJobsPolling(); return; }
  if (!S.sessionId) {
    S.jobs = [];
    paintIntent();
    list.textContent = '';
    const el = document.createElement('div');
    el.className = 'mf-empty';
    el.textContent = 'no session — jobs are session-scoped';
    list.appendChild(el);
    return;
  }
  try {
    const data = await listJobs(sid, getSessionToken(sid) || undefined);
    if (!current()) return;
    const jobs = (data && data.jobs) || [];
    S.jobs = jobs;
    paintIntent();
    // Flicker guard: skip the rebuild when nothing changed.
    const sig = JSON.stringify(jobs.map(j => [j.id, j.status, j.exit_code, j.runtime_s]));
    if (sig === lastJobsSig && list.children.length) return;
    lastJobsSig = sig;
    const preserved=new Map();list.querySelectorAll('.job-row').forEach(row=>{const output=row.querySelector('.job-output');if(output)preserved.set(row.dataset.jobId,output);});
    list.textContent = '';
    const header = document.createElement('div');
    header.className = 'tools-summary';
    header.textContent = plural(jobs.length, 'job');
    list.appendChild(header);
    if (!jobs.length) {
      const el = document.createElement('div');
      el.className = 'mf-empty';
      el.textContent = 'no background jobs in this session';
      list.appendChild(el);
      badgeNow();
      return;
    }
    jobs.forEach((j) => {const row=renderJobRow(j);if(preserved.has(j.id))row.appendChild(preserved.get(j.id));list.appendChild(row);});
    badgeNow();
  } catch (err) {
    if (!current()) return;
    lastJobsSig = '';
    list.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}

function renderJobRow(job) {
  const row = document.createElement('div');
  row.className = 'job-row';
  row.dataset.jobId=job.id;
  const head = document.createElement('div');
  head.className = 'job-head';
  const st = document.createElement('span');
  st.className = 'job-status job-st-' + (job.status || 'unknown');
  st.textContent = job.status || '?';
  const cmd = document.createElement('span');
  cmd.className = 'job-cmd';
  cmd.textContent = job.command || job.id;
  head.append(st, cmd);
  row.appendChild(head);
  const meta = document.createElement('div');
  meta.className = 'job-meta';
  meta.textContent = [
    job.id,
    job.runtime_s != null ? Number(job.runtime_s).toFixed(1) + 's' : '',
    job.exit_code != null ? 'exit ' + job.exit_code : '',
  ].filter(Boolean).join(' · ');
  row.appendChild(meta);
  const actions = document.createElement('div');
  actions.className = 'job-actions';
  const out = document.createElement('button');
  out.className = 'job-out';
  out.textContent = 'output';
  out.addEventListener('click', () => showJobOutput(job.id, row));
  actions.appendChild(out);
  if (job.status === 'running') {
    const stop = document.createElement('button');
    stop.className = 'job-stop';
    stop.textContent = 'stop';
    stop.addEventListener('click', async () => {
      if (!confirm('Stop this background job?')) return;
      stop.disabled = true;
      try {
        const token = getSessionToken(S.sessionId) || undefined;
        if (!S.sessionId) { showToast('No active session'); return; }
        await stopJob(job.id, S.sessionId, token);
        refreshJobs();
      } catch (err) {
        stop.disabled = false;
        showToast('stop failed: ' + err.message);
      }
    });
    actions.appendChild(stop);
  }
  row.appendChild(actions);
  return row;
}

async function showJobOutput(id, row) {
  let pre = row.querySelector('.job-output');
  if (pre) { pre.remove(); return; }
  pre = document.createElement('div');
  pre.className = 'job-output';
  pre.textContent = 'loading…';
  row.appendChild(pre);
  try {
    if (!S.sessionId) { showToast('No active session'); return; }
    const data = await getJobOutput(id, S.sessionId, getSessionToken(S.sessionId) || undefined);
    pre.textContent = '';
    renderResult(pre, {name:'bg_output',output:(data && data.output) || '(empty)'});
  } catch (err) {
    pre.textContent = err.message;
  }
}

async function loadAgents() {
  const version = S.viewVersion;
  stopAgentsPolling();
  await refreshAgents();
  if (version !== S.viewVersion || !workspaceOpen('now')) return;
  agentsPollTimer = setInterval(refreshAgents, 3000);
}

async function refreshAgents() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const list = document.getElementById('agents-list');
  if (!list) return;
  if (!workspaceOpen('now')) { stopAgentsPolling(); return; }
  if (!sid) { list.textContent = 'No sub-agents in this new session.'; return; }
  try {
    const data = await listSubagents(sid, getSessionToken(sid) || undefined);
    if (!current()) return;
    const entries = (data && data.entries) || [];
    list.textContent = '';
    const header = document.createElement('div');
    header.className = 'tools-summary';
    header.textContent = plural(entries.length, 'sub-agent');
    list.appendChild(header);
    if (!entries.length) {
      const el = document.createElement('div');
      el.className = 'mf-empty';
      el.textContent = 'no recent sub-agents';
      list.appendChild(el);
      return;
    }
    entries.forEach((a) => {
      const row = document.createElement('div');
      row.className = 'agent-row';
      const phase = document.createElement('span');
      phase.className = 'agent-phase agent-ph-' + (a.phase || 'unknown');
      phase.textContent = a.phase || '?';
      const goal = document.createElement('div');
      goal.className = 'agent-goal';
      goal.textContent = a.goal || a.task_id || '';
      const meta = document.createElement('div');
      meta.className = 'agent-meta';
      meta.textContent = [
        a.status,
        a.step,
        a.iterations != null ? 'it ' + a.iterations : '',
        a.tokens_used != null ? formatTok(a.tokens_used) : '',
        a.last_tool,
      ].filter(Boolean).join(' · ');
      row.append(phase, goal, meta);
      const trace=document.createElement('button');trace.type='button';trace.className='management-action';trace.textContent='Show conversation trace';
      trace.addEventListener('click',()=>{const card=[...document.querySelectorAll('.subagent-card')].find(c=>c.dataset.taskId===a.task_id);if(card){togglePanels(false);card.scrollIntoView({block:'center'});const head=card.querySelector('.sa-top');if(head?.getAttribute('aria-expanded')!=='true')head?.click();}else showToast('This agent trace is not in the current conversation.');});row.appendChild(trace);
      if (a.phase === 'started' || a.phase === 'active') {
        const stop = document.createElement('button');
        stop.className = 'agent-stop';
        stop.textContent = 'stop';
        stop.addEventListener('click', () => {
          if (!confirm('Stop this sub-agent?')) return;
          if (S.onSubagentStop && a.task_id) S.onSubagentStop(a.task_id);
        });
        row.appendChild(stop);
      }
      list.appendChild(row);
    });
  } catch (err) {
    if (!current()) return;
    list.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}

function formatTok(n) {
  n = Number(n) || 0;
  return n >= 1000 ? (n / 1000).toFixed(1) + 'k tok' : n + ' tok';
}

async function loadConfig() {
  const version = S.viewVersion;
  const sid = S.sessionId;
  const current = () => version === S.viewVersion && sid === S.sessionId;
  const list = document.getElementById('config-list');
  if (!list) return;
  try {
    const [cfg, mcp, conns, usage] = await Promise.all([
      getConfig(),
      getMCPServers().catch(() => null),
      getConnections().catch(() => null),
      getUsage().catch(() => null),
    ]);
    if (!current()) return;
    list.textContent = '';
    const dump = document.createElement('pre');
    dump.className = 'cfg-dump';
    dump.textContent = JSON.stringify(cfg, null, 2);
    list.appendChild(dump);

    if (mcp) {
      const servers = mcp.servers || (Array.isArray(mcp) ? mcp : []);
      if (servers.length) {
        const h = document.createElement('div');
        h.className = 'tools-summary';
        h.textContent = 'MCP servers';
        list.appendChild(h);
        servers.forEach((s) => {
          const row = document.createElement('div');
          row.className = 'mcp-row';
          row.textContent = (s.name || s.command || 'mcp') + (s.project ? ' · project' : '');
          list.appendChild(row);
        });
      }
    }

    if (usage) {
      const h = document.createElement('div');
      h.className = 'tools-summary';
      h.textContent = 'lifetime usage';
      list.appendChild(h);
      const u = document.createElement('div');
      u.className = 'cfg-usage';
      u.textContent = (usage.prompts_completed || 0) + '/' + (usage.prompts_started || 0) +
        ' prompts · ' + (usage.tokens_in || 0) + ' in · ' + (usage.tokens_out || 0) + ' out' +
        ((usage.plans_created || usage.plans_updated || usage.plans_blocked)
          ? ' · plan ' + (usage.plans_created || 0) + '/' + (usage.plans_updated || 0) + '/' + (usage.plans_blocked || 0)
          : '');
      list.appendChild(u);
    }

    const ch = document.createElement('div');
    ch.className = 'tools-summary';
    ch.textContent = 'connections';
    list.appendChild(ch);
    const connections = (conns && conns.connections) || [];
    if (!connections.length) {
      const el = document.createElement('div');
      el.className = 'mf-empty';
      el.textContent = 'no live connections';
      list.appendChild(el);
    }
    connections.forEach((c) => {
      const row = document.createElement('div');
      row.className = 'conn-row';
      const info = document.createElement('span');
      info.className = 'conn-info';
      info.textContent = (c.id || '') + ' · ' + (c.session_id || '—') + (c.busy ? ' · busy' : '');
      const kick = document.createElement('button');
      kick.className = 'conn-kick';
      kick.textContent = 'kick';
      kick.addEventListener('click', async () => {
        if (kick.dataset.armed !== '1') {
          list.querySelectorAll('.conn-kick').forEach((other) => {
            if (other === kick) return;
            other.dataset.armed = '';
            other.classList.remove('armed');
            other.textContent = 'kick';
          });
          kick.dataset.armed = '1';
          kick.classList.add('armed');
          kick.textContent = 'confirm kick';
          setTimeout(() => {
            if (kick.dataset.armed === '1') {
              kick.dataset.armed = '';
              kick.classList.remove('armed');
              kick.textContent = 'kick';
            }
          }, 4000);
          return;
        }
        kick.dataset.armed = '';
        kick.classList.remove('armed');
        try {
          await kickConnection(c.id);
          showToast('kicked');
          loadConfig();
        } catch (err) {
    if (!current()) return;
          showToast('kick failed: ' + err.message);
        }
      });
      row.append(info, kick);
      list.appendChild(row);
    });

    const shut = document.createElement('button');
    shut.className = 'cfg-shutdown';
    shut.textContent = 'shut down serve';
    shut.addEventListener('click', () => {
      const o = document.getElementById('shutdown-overlay');
      if (o) openDialog(o);
      const inp = document.getElementById('shutdown-input');
      const btn = document.getElementById('shutdown-confirm');
      if (inp) { inp.value = ''; inp.focus(); }
      if (btn) btn.disabled = true;
    });
    list.appendChild(shut);
  } catch (err) {
    if (!current()) return;
    list.innerHTML = '<div class="mf-empty">failed to load: ' + escapeHtml(err.message) + '</div>';
  }
}

document.getElementById('events-search')?.addEventListener('input', loadEvents);
document.getElementById('events-session-filter')?.addEventListener('change', loadEvents);

document.getElementById('tools-search')?.addEventListener('input', loadTools);

// Invalidate visible and hidden inspector contents together. Closing the drawer
// alone leaves old forms, expanded details, and polling responses alive.
S.resetPanels = () => {
  lastRunsSig = '';
  stopRunPolling(); stopJobsPolling(); stopAgentsPolling(); stopPlanPolling();
  S.resetManagement?.();
  for (const id of ['jobs-list', 'agents-list', 'runs-list', 'events-list', 'config-list',
    'mf-user-list', 'mf-env-list', 'mf-pending-list', 'skills-list', 'tools-list']) {
    const node = document.getElementById(id);
    if (node) node.textContent = '';
  }
  for (const id of ['tools-search', 'events-search', 'run-create-prompt', 'mf-user-input', 'mf-env-input']) {
    const node = document.getElementById(id); if (node) node.value = '';
  }
  for (const id of ['mf-user-count', 'mf-env-count', 'mf-pending-count']) {
    const node = document.getElementById(id); if (node) node.textContent = '';
  }
  drawer.querySelectorAll('[data-memory-preview]').forEach(node => node.remove());
  document.getElementById('ptab-now')?.classList.remove('live');
};
