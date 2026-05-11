// HR Coaching Record · v0.5 prototype.
//
// Vanilla JS, no build step, no framework. Talks to the Go API on the
// same origin. Dev auth ships the actor UUID via X-Dev-Actor-Id header;
// the UUID is persisted in localStorage. No actor_id in request bodies.

const ACTOR_STORAGE_KEY = 'hr_dashboard_dev_actor';

const state = {
  actor: null,           // { id, displayName, role }
  contractors: { active: [], past: [] },
  currentContractorId: null,
  currentContractor: null,
  notes: [],
  correctionTargetId: null,
  redactionTargetId: null,
};

// --- API helpers -----------------------------------------------------

function getActorId() {
  return localStorage.getItem(ACTOR_STORAGE_KEY) || '';
}
function setActorId(uuid) {
  if (uuid) localStorage.setItem(ACTOR_STORAGE_KEY, uuid);
  else localStorage.removeItem(ACTOR_STORAGE_KEY);
}

async function api(method, path, body) {
  const headers = { 'Accept': 'application/json' };
  const actorId = getActorId();
  if (actorId) headers['X-Dev-Actor-Id'] = actorId;
  const opts = { method, headers };
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  let payload = null;
  try { payload = await res.json(); } catch (_) { /* empty body OK */ }
  if (!res.ok) {
    const err = new Error((payload && payload.message) || res.statusText);
    err.status = res.status;
    err.code = payload && payload.code;
    throw err;
  }
  return payload;
}

// --- DOM helpers -----------------------------------------------------

const $ = (sel) => document.querySelector(sel);
const $$ = (sel) => Array.from(document.querySelectorAll(sel));

function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k === 'className') node.className = v;
    else if (k === 'dataset') Object.assign(node.dataset, v);
    else if (k.startsWith('on') && typeof v === 'function') node.addEventListener(k.slice(2), v);
    else if (v === false || v == null) continue;
    else node.setAttribute(k, v);
  }
  for (const child of children) {
    if (child == null || child === false) continue;
    node.appendChild(typeof child === 'string' ? document.createTextNode(child) : child);
  }
  return node;
}

function formatDate(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  const yyyy = d.getFullYear();
  const mm = String(d.getMonth() + 1).padStart(2, '0');
  const dd = String(d.getDate()).padStart(2, '0');
  const hh = String(d.getHours()).padStart(2, '0');
  const mi = String(d.getMinutes()).padStart(2, '0');
  return `${yyyy}-${mm}-${dd} ${hh}:${mi}`;
}

function formatDateOnly(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
}

// --- Renders ---------------------------------------------------------

function renderActor() {
  const label = $('#actor-selector .actor-selector__label');
  if (state.actor) {
    label.textContent = `${state.actor.displayName}`;
  } else {
    label.textContent = 'No actor';
  }
}

function renderSidebar() {
  const activeUL = $('#sidebar-active');
  const pastUL = $('#sidebar-past');
  activeUL.innerHTML = '';
  pastUL.innerHTML = '';

  for (const c of state.contractors.active) {
    const li = el('li', {
      dataset: { id: c.id },
      onclick: () => selectContractor(c.id),
    },
      c.displayName,
      el('span', { className: 'sidebar__item-meta' }, `since ${formatDateOnly(c.relationshipSince)}`),
    );
    if (c.id === state.currentContractorId) li.classList.add('selected');
    activeUL.appendChild(li);
  }

  for (const c of state.contractors.past) {
    const li = el('li', {
      dataset: { id: c.id },
      onclick: () => selectContractor(c.id),
    },
      c.displayName,
      el('span', { className: 'sidebar__item-meta' },
        `${formatDateOnly(c.relationshipSince)} → ${formatDateOnly(c.relationshipEnded)}`),
    );
    if (c.id === state.currentContractorId) li.classList.add('selected');
    pastUL.appendChild(li);
  }

  $('.sidebar__section--past').style.display = state.contractors.past.length ? '' : 'none';
}

function renderProfile() {
  if (!state.currentContractor) {
    $('#placeholder').hidden = false;
    $('#profile').hidden = true;
    return;
  }
  $('#placeholder').hidden = true;
  $('#profile').hidden = false;

  $('#profile-name').textContent = state.currentContractor.displayName;
  const stewardship = state.currentContractor.relationshipEnded
    ? `Past · ${formatDateOnly(state.currentContractor.relationshipSince)} → ${formatDateOnly(state.currentContractor.relationshipEnded)}`
    : `Active · since ${formatDateOnly(state.currentContractor.relationshipSince)}`;
  $('#profile-stewardship').textContent = stewardship;
}

function renderTimeline() {
  const tl = $('#timeline');
  tl.innerHTML = '';
  if (state.notes.length === 0) {
    tl.appendChild(el('p', { className: 'placeholder', style: 'height:auto;margin:24px 0' },
      'No notes yet for this contractor.'));
    return;
  }
  for (const n of state.notes) {
    tl.appendChild(renderNote(n));
  }
}

function kindBadge(note) {
  if (note.redacted) return el('span', { className: 'note__kind note__kind--redacted' }, 'Redacted');
  if (note.kind === 'shared') return el('span', { className: 'note__kind note__kind--shared' }, 'Shared');
  return el('span', { className: 'note__kind note__kind--private' }, 'Restricted');
}

function renderNote(note) {
  const wrap = el('article', {
    className: 'note' + (note.correctsId ? ' note--correction' : '') + (note.redacted ? ' note--redacted' : ''),
  });

  if (note.correctsId) {
    wrap.appendChild(el('code', {}, '#' + note.correctsId.slice(0, 8)));
  }

  wrap.appendChild(el('div', { className: 'note__header' },
    el('div', {},
      kindBadge(note),
      el('span', { className: 'note__author' }, note.authorName || '—'),
    ),
    el('span', { className: 'note__time' }, formatDate(note.createdAt)),
  ));

  if (note.redacted) {
    // Tombstone shows date, reviewer, and a high-level reason category
    // only — never the original body or the encrypted justification.
    const metaPieces = [];
    if (note.redactedAt) metaPieces.push(`Redacted ${formatDateOnly(note.redactedAt)}`);
    if (note.redactedByName) metaPieces.push(`by ${note.redactedByName}`);
    if (note.redactedReasonCategory) metaPieces.push(`category: ${note.redactedReasonCategory.replace(/_/g, ' ')}`);
    const metaText = metaPieces.length
      ? metaPieces.join(' · ')
      : 'Redaction details available via policy review.';
    wrap.appendChild(el('p', { className: 'note__tombstone' },
      'This note was redacted. The body is no longer surfaced on this record.',
      el('span', { className: 'note__tombstone-meta' }, metaText),
    ));
  } else {
    wrap.appendChild(el('p', { className: 'note__body' }, note.body || ''));
  }

  // Pending redaction request banner.
  if (note.pendingRedaction) {
    wrap.appendChild(el('div', { className: 'note__pending' },
      el('strong', {}, 'Redaction requested'),
      ' · category ', el('em', {}, note.pendingRedaction.reasonCategory.replace(/_/g, ' ')),
      ` by ${note.pendingRedaction.requestedByName}`,
      el('span', { className: 'note__pending-when' }, formatDate(note.pendingRedaction.requestedAt)),
    ));
  }

  // Footer with actions.
  const footer = el('div', { className: 'note__footer' });
  footer.appendChild(el('span', { className: 'note__footer-visibility' },
    note.redacted ? 'Tombstone preserved · body retained for retention policy'
                  : note.kind === 'shared' ? 'Visible to assigned lead · eligible for future subject view'
                  : 'Visible to assigned lead only · subject export requires policy review',
  ));
  // Action group on the right.
  const actions = el('div', { style: 'display:flex;gap:10px' });
  if (!note.redacted && !note.pendingRedaction) {
    actions.appendChild(el('button', {
      type: 'button', className: 'note__redact-btn',
      onclick: () => openRedactionModal(note.id),
    }, 'Request redaction'));
    actions.appendChild(el('button', {
      type: 'button', className: 'note__redact-btn',
      onclick: () => startCorrection(note.id),
    }, 'Write correction'));
  }
  footer.appendChild(actions);
  wrap.appendChild(footer);

  return wrap;
}

// --- Actions ---------------------------------------------------------

async function loadActor() {
  const id = getActorId();
  if (!id) {
    state.actor = null;
    renderActor();
    return false;
  }
  try {
    const me = await api('GET', '/api/me');
    state.actor = { id, displayName: me.displayName, role: me.role };
    renderActor();
    return true;
  } catch (err) {
    state.actor = null;
    renderActor();
    return false;
  }
}

async function loadContractors() {
  state.contractors = await api('GET', '/api/contractors');
  renderSidebar();
  // Auto-select the first active contractor on initial load so the
  // lead lands on a populated workspace rather than the placeholder.
  // Server sorts by started_at ASC, so this picks the longest-
  // tenured relationship.
  if (!state.currentContractorId && state.contractors.active.length > 0) {
    await selectContractor(state.contractors.active[0].id);
  }
}

async function selectContractor(id) {
  state.currentContractorId = id;
  state.correctionTargetId = null;
  await refreshTimeline();
  renderSidebar();
}

async function refreshTimeline() {
  if (!state.currentContractorId) return;
  try {
    const resp = await api('GET', `/api/contractors/${state.currentContractorId}/timeline`);
    state.currentContractor = resp.contractor;
    state.notes = resp.notes || [];
    state.canWrite = resp.canWrite !== false; // default to true if absent
    renderProfile();
    renderTimeline();
    renderComposerState();
  } catch (err) {
    // Surface the error in the UI rather than silently leaving the
    // user on the placeholder. Network errors, API 4xx/5xx, or JS
    // exceptions inside the renders all land here.
    console.error('refreshTimeline failed:', err);
    state.currentContractor = null;
    state.notes = [];
    state.canWrite = false;
    renderProfile();
    renderTimeline();
    const ph = document.querySelector('#placeholder');
    if (ph) {
      ph.textContent = 'Could not load this contractor: ' + (err && err.message ? err.message : String(err));
    }
  }
}

async function submitNote() {
  const errEl = $('#composer-error');
  errEl.hidden = true; errEl.textContent = '';
  const body = $('#composer-body').value.trim();
  if (!body) {
    showComposerError('Note body is required.');
    return;
  }
  const kind = (document.querySelector('input[name=kind]:checked') || {}).value || 'shared';
  const payload = {
    subjectId: state.currentContractorId,
    body,
    kind,
  };
  if (state.correctionTargetId) payload.correctsId = state.correctionTargetId;

  const btn = $('#composer-submit');
  btn.disabled = true;
  try {
    await api('POST', '/api/coaching-notes', payload);
    $('#composer-body').value = '';
    state.correctionTargetId = null;
    renderComposerState();
    await refreshTimeline();
  } catch (err) {
    showComposerError(err.message);
  } finally {
    btn.disabled = false;
  }
}

function showComposerError(msg) {
  const errEl = $('#composer-error');
  errEl.hidden = false;
  errEl.textContent = msg;
}

function renderComposerState() {
  const corrEl = $('#composer-correction');
  if (state.correctionTargetId) {
    $('#composer-correction-target').textContent = '#' + state.correctionTargetId.slice(0, 8);
    corrEl.hidden = false;
  } else {
    corrEl.hidden = true;
  }

  // Toggle the composer's blocked/paused state based on canWrite from
  // the timeline response. When blocked: disable inputs and submit,
  // show neutral copy. When active: re-enable.
  const composer = $('#composer');
  const submit = $('#composer-submit');
  const bodyTA = $('#composer-body');
  const heading = composer.querySelector('.composer__heading');
  let blockedNotice = composer.querySelector('.composer__blocked');

  if (state.canWrite === false) {
    submit.disabled = true;
    bodyTA.disabled = true;
    composer.querySelectorAll('input[name=kind]').forEach(r => r.disabled = true);
    if (!blockedNotice) {
      blockedNotice = el('div', { className: 'composer__blocked' },
        el('strong', {}, 'Coaching notes paused for this contractor.'),
        el('p', {},
          'New notes can’t be added right now. Existing entries remain in the record.',
        ),
      );
      composer.insertBefore(blockedNotice, heading.nextSibling);
    }
    heading.textContent = 'Composer paused';
  } else {
    submit.disabled = false;
    bodyTA.disabled = false;
    composer.querySelectorAll('input[name=kind]').forEach(r => r.disabled = false);
    if (blockedNotice) blockedNotice.remove();
    heading.textContent = 'Add to the record';
  }
}

function startCorrection(noteId) {
  state.correctionTargetId = noteId;
  renderComposerState();
  $('#composer-body').focus();
}

// --- Redaction modal ---

function openRedactionModal(noteId) {
  state.redactionTargetId = noteId;
  $('#redaction-error').hidden = true;
  $('#redaction-justification').value = '';
  $('#redaction-category').value = 'inaccurate';
  $('#redaction-modal').hidden = false;
}
function closeRedactionModal() {
  state.redactionTargetId = null;
  $('#redaction-modal').hidden = true;
}
async function submitRedaction() {
  const reasonCategory = $('#redaction-category').value;
  const justification = $('#redaction-justification').value;
  const errEl = $('#redaction-error');
  errEl.hidden = true;
  try {
    await api('POST', `/api/coaching-notes/${state.redactionTargetId}/redaction-requests`, {
      reasonCategory, justification: justification || undefined,
    });
    closeRedactionModal();
    await refreshTimeline();
  } catch (err) {
    errEl.hidden = false;
    errEl.textContent = err.message;
  }
}

// --- Actor modal ---

function openActorModal() {
  $('#actor-uuid').value = getActorId() || '';
  $('#actor-error').hidden = true;
  $('#actor-modal').hidden = false;
}
function closeActorModal() { $('#actor-modal').hidden = true; }
async function submitActor() {
  const v = $('#actor-uuid').value.trim();
  if (!v) { setActorId(''); state.actor = null; renderActor(); closeActorModal(); return; }
  setActorId(v);
  const ok = await loadActor();
  if (!ok) {
    $('#actor-error').hidden = false;
    $('#actor-error').textContent = 'Could not verify actor. Check the UUID and that DEV_AUTH_ENABLED=true on the server.';
    return;
  }
  closeActorModal();
  await loadContractors();
}

// --- Init ------------------------------------------------------------

async function init() {
  // Wire static handlers.
  $('#actor-selector-btn').addEventListener('click', openActorModal);
  $('#actor-submit').addEventListener('click', submitActor);
  $$('[data-close-actor-modal]').forEach(b => b.addEventListener('click', closeActorModal));
  $$('[data-close-modal]').forEach(b => b.addEventListener('click', closeRedactionModal));
  $('#redaction-submit').addEventListener('click', submitRedaction);
  $('#composer-submit').addEventListener('click', submitNote);
  $('#composer-correction-clear').addEventListener('click', () => {
    state.correctionTargetId = null;
    renderComposerState();
  });
  $('#past-toggle').addEventListener('click', (e) => {
    const list = $('#sidebar-past');
    const expanded = e.currentTarget.getAttribute('aria-expanded') === 'true';
    e.currentTarget.setAttribute('aria-expanded', String(!expanded));
    list.hidden = expanded;
  });

  // Attempt to load actor from localStorage.
  const ok = await loadActor();
  if (ok) {
    await loadContractors();
  } else {
    openActorModal();
  }
}

document.addEventListener('DOMContentLoaded', init);
