// Central mutable client state. Every module mutates through the single
// exported object S (live-binding friendly, no setters needed). This module
// may only import from net.js — never from render/ws/sessions/input/approvals.
import { apiHeaders } from './net.js';

// Migrate legacy kode_* keys to odek_*
['history', 'model', 'theme'].forEach(k => {
  if (!localStorage.getItem('odek_' + k) && localStorage.getItem('kode_' + k)) {
    localStorage.setItem('odek_' + k, localStorage.getItem('kode_' + k));
    localStorage.removeItem('kode_' + k);
  }
});

// loadHistory reads the persisted prompt history defensively (F-B6): a
// corrupt odek_history value used to throw at module load and crash the
// whole client bundle. Corrupt (unparseable) or non-array values fall back
// to [] and the bad key is purged so the next write starts clean.
function loadHistory() {
  const raw = localStorage.getItem('odek_history');
  if (raw == null) return [];
  try {
    const parsed = JSON.parse(raw);
    if (Array.isArray(parsed)) return parsed;
  } catch { /* fall through to purge */ }
  localStorage.removeItem('odek_history');
  return [];
}

function migrateTheme(raw) {
  if (raw === 'light') return 'ember-light';
  if (raw === 'dark') return 'ember-dark';
  if (raw === 'classic') return 'ember-dark';
  if (raw === 'ember-dark' || raw === 'ember-light' || raw === 'midnight' || raw === 'high-contrast') return raw;
  return 'system';
}

export const S = {
  // ── Connection / session ──
  ws: null,
  sessionId: null,
  viewVersion: 0, // invalidates inspector requests across session changes
  sessionTokens: Object.create(null), // session id -> auth token
  busy: false,
  health: null,      // last server info snapshot (health.js)
  history: loadHistory(),
  historyIdx: 0, // set to history.length below
  attachedFiles: [], // {name, size, content}
  currentModel: localStorage.getItem('odek_model') || '',
  currentThinking: localStorage.getItem('odek_thinking') || '',
  availableModels: [], // GET /api/models (ListModels + configured)

  // ── Sessions sidebar (server-side search + pagination) ──
  sessionSearch: '',   // current server-side query
  sessionOffset: 0,    // next page offset
  sessionPages: [],    // accumulated sessions across pages
  sessionsExhausted: false,

  // ── Current run ──
  runStartedAt: 0,   // ms timestamp while a prompt is executing
  runIterations: 0,  // LLM iterations seen via usage events

  // ── Streaming ──
  streamBubbleEl: null,
  streamContentEl: null,
  streamBuffer: '',   // unflushed fragments awaiting the next rAF
  streamText: '',     // text of the current (unsealed) assistant row
  streamCursorEl: null,
  streamRAF: null,
  thinkingContentEl: null, // .thinking-content of the live collapsed reasoning block
  thinkingLineEl: null,    // current reasoning row inside that block
  turnStreamEl: null,      // sequential thinking + tool log for this turn

  // ── Tool call state ──
  currentToolBlock: null,
  // FIFO queues per tool name so parallel results route to the correct block.
  // Map<string, HTMLElement[]>
  toolBlockQueues: new Map(),
  // Whether the current turn has started a "tool calls" divider group.
  inToolGroup: false,
  // Timestamps for tool latency (name → start ms, queue-based like above).
  toolStartQueues: new Map(),

  // ── Sub-agent state ──
  subagentGroup: null,

  // ── Smart scroll / toast / loading indicator ──
  scrollRAF: null,
  toastTimer: null,
  loadingEl: null,
  loadingTimer: null,

  // ── Approvals ──
  approvalQueue: [],       // approvalRequest events, FIFO
  activeApprovalId: null,  // id of the request currently rendered
  activeApprovalCard: null,

  // ── Sessions sidebar ──
  allSessions: [],
  pendingDeleteId: null,
  sessionsSig: '',

  // ── @ / slash completion ──
  lastAtIdx: -1,
  lastCursor: -1,
  compQuery: '',
  compMode: '', // 'at' | 'slash'

  // ── Saved nodes for restoring the empty state after clearing ──
  savedEmptyStateNode: null,

  // ── Prompt queue (prompts held while a turn is running) ──
  promptQueue: [], // {id, text, attachments, model}

  // ── Theme: system (follows the OS) | ember-dark | ember-light | midnight | high-contrast ──
  theme: migrateTheme((() => { try { return localStorage.getItem('odek_theme'); } catch { return null; } })()),

  // ── Wake provenance (chip on the next assistant turn, not a system bubble) ──
  pendingWakeChip: null,

  // ── Desktop notifications (permission-gated; never carry raw args) ──
  notifyEnabled: localStorage.getItem('odek_notify') === '1',

  // ── Live turn / wake / jobs ──
  currentTurnId: null,
  currentTurnInitiated: 'operator',
  turnUnverified: false, // bulk answer carried the verification-failed marker
  jobs: [],          // latest /api/jobs or bg_job upserts
  plan: null,        // last adopted GET /api/sessions/{id}/plan snapshot
  planDirty: false,  // optimistic tool_call patch awaiting REST confirm
  planVer: 0,
  planAvail: 'unknown', // unknown | available | unavailable
  planSummary: '',   // compact plan chip text
  lastPrompt: '',    // for /retry
  lastFailedPrompt: '',

  // ── JIT tips already delivered this tab (sessionStorage-backed) ──
  hintsShown: loadHintsShown(),
  currentIntent: '',
};
S.historyIdx = S.history.length;

// Every session id the tab displays is recorded at the point it is assigned
// (whichever path sets it), so late frames naming a session the tab has since
// left can be recognised. The set is bounded; the oldest ids fall out first.
const DISPLAYED_SESSIONS_MAX = 64;
const displayedSessions = new Set();
let currentSessionId = S.sessionId;
Object.defineProperty(S, 'sessionId', {
  enumerable: true,
  get() { return currentSessionId; },
  set(v) {
    currentSessionId = v;
    if (!v) return;
    displayedSessions.delete(v);
    displayedSessions.add(v);
    if (displayedSessions.size > DISPLAYED_SESSIONS_MAX) displayedSessions.delete(displayedSessions.values().next().value);
  },
});
export function wasSessionDisplayed(id) { return displayedSessions.has(id); }

function loadHintsShown() {
  try {
    const raw = sessionStorage.getItem('odek_hints');
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    return parsed && typeof parsed === 'object' ? parsed : {};
  } catch {
    return {};
  }
}

// ── Session token persistence (odek_* localStorage keys) ──

export function getSessionToken(sid) {
  if (!sid) return '';
  return S.sessionTokens[sid] || localStorage.getItem('odek_session_token_' + sid) || '';
}

export function setSessionToken(sid, token) {
  if (!sid || !token) return;
  S.sessionTokens[sid] = token;
  localStorage.setItem('odek_session_token_' + sid, token);
}

export function clearSessionToken(sid) {
  if (!sid) return;
  delete S.sessionTokens[sid];
  localStorage.removeItem('odek_session_token_' + sid);
}

// ensureSessionToken returns a stored token for sid, bootstrapping one from
// the server (GET /api/sessions/<id>) when missing. Used by session REST
// mutations (rename/delete) whose tokens may predate this browser. Returns
// '' on failure — the server will answer 401 if a token was required.
export async function ensureSessionToken(sid) {
  let token = getSessionToken(sid);
  if (token) return token;
  try {
    const bootstrap = await fetch('/api/sessions/' + encodeURIComponent(sid), {
      headers: apiHeaders()
    });
    if (bootstrap.ok) {
      const bs = await bootstrap.json();
      token = bootstrap.headers.get('X-Session-Token') || bs.auth_token;
      if (token) setSessionToken(sid, token);
    }
  } catch { /* continue — server will return 401 if token required */ }
  return token || '';
}
