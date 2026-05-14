// dolphin pod.
// (formerly "HR Coaching Record"; backend pulse_* names + Go
// package names + DB tables are intentionally unchanged — the
// UX follow-up pass renamed only user-visible surface text.)
//
// Vanilla JS, no build step, no framework. Talks to the Go API on the
// same origin.
//
// Auth flow (Step 8.1):
//   1. On load, fetch /auth/info to learn which sign-in paths the
//      server offers (Google + dev actor).
//   2. Fetch /api/me. 200 → render dashboard. 401 → render sign-in.
//   3. Google sign-in is a server-side OAuth flow: the button just
//      links to /auth/login?return_to=/. No tokens ever live in JS.
//   4. The dev actor path is only available when authInfo.devAuthEnabled
//      is true. The UUID is persisted in localStorage and attached as
//      X-Dev-Actor-Id on subsequent API calls. Never in request bodies.
//   5. Logout POSTs /auth/logout and reloads the page (drops the
//      cookie + any local state).

const ACTOR_STORAGE_KEY = 'hr_dashboard_dev_actor';
const MEETINGS_PAGE_SIZE = 5;

// M3.4.1 follow-up: minimum transcript-sentence count to attempt
// evidence-anchored coaching prep. Below this floor the UI shows
// a dedicated "thin transcript" empty state explaining WHY the
// model returned nothing — distinguishes signal from noise vs.
// the valid-but-empty case. UI-only threshold; the service
// doesn't refuse generation under it (a future hardening slice
// could surface this in the posture file alongside temperature
// + max-tokens so vendor swaps adjust declaratively).
const LEAD_PREP_THIN_SENTENCE_FLOOR = 20;

const authInfo = {
  googleEnabled: false,
  devAuthEnabled: false,
};

const state = {
  actor: null,           // { displayName, role, email, devAuth }
  csrfToken: '',         // attached as X-CSRF-Token on state-changing requests
  contractors: { active: [], past: [] },
  currentContractorId: null,
  currentContractor: null,
  notes: [],
  correctionTargetId: null,
  redactionTargetId: null,
  sourceTargetNoteId: null, // which note the add-source modal is acting on
  meetings: [],            // M3.1a — populated by refreshMeetings
  meetingsVisibleCount: MEETINGS_PAGE_SIZE, // Profile list shows 5, then +5 per click.
  meetingsSyncStatus: null, // M3.5 — { lastSyncedAt, visibleMeetingCount, freshness }
  stagedNotePickup: null,   // M3.4.1 Stage 3 — { text, contractorId } from sessionStorage
  // M3.4.1 follow-up: transcript-sentence count for the meeting
  // currently being rendered, set after Stage 3 transcript loads.
  // null means "unknown" (transcript not yet loaded OR a different
  // meeting was loaded last) — in that state the lead-prep panel
  // classifies empty artifacts as "valid empty" rather than
  // guessing at the thin-transcript path.
  meetingDetailTranscriptCount: null,
  // UX follow-up pass: the Messages container shows the FIRST
  // 5 timeline notes by default; clicking Show more expands to
  // the full list. The flag is per-teammate — selectContractor()
  // resets it to false so switching teammates doesn't carry an
  // expanded thread across.
  messagesExpanded: false,
};

// UX follow-up pass: how many timeline notes show in the
// Messages section before the Show more affordance appears.
// Kept as a module-level constant rather than user-tweakable
// so the contract is testable and the JS stays self-explanatory.
const MESSAGES_DEFAULT_VISIBLE = 5;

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
  // Only attach X-Dev-Actor-Id when the server has confirmed dev auth
  // is on. Otherwise stale localStorage from a previous dev session
  // would leak the header onto a real production request — harmless
  // (the server ignores it) but noisy.
  if (authInfo.devAuthEnabled) {
    const actorId = getActorId();
    if (actorId) headers['X-Dev-Actor-Id'] = actorId;
  }
  // CSRF: server-side middleware enforces this only on state-changing
  // methods. Attach the token whenever we have one — empty/wrong tokens
  // are rejected with 403, so the GET-write distinction is a server
  // decision, not a client decision.
  if (state.csrfToken && method !== 'GET' && method !== 'HEAD') {
    headers['X-CSRF-Token'] = state.csrfToken;
  }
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
    err.reason = payload && payload.reason;
    throw err;
  }
  return payload;
}

async function loadAuthInfo() {
  try {
    const r = await fetch('/auth/info', { headers: { 'Accept': 'application/json' } });
    if (!r.ok) return;
    const data = await r.json();
    authInfo.googleEnabled = !!data.googleEnabled;
    authInfo.devAuthEnabled = !!data.devAuthEnabled;
  } catch (_) {
    // Network error: leave defaults. The sign-in view will be
    // unhelpful but the user can refresh.
  }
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

// --- Accessibility helpers ------------------------------------------
//
// Modal focus management (M2.7 pass 1).
//
// openModal captures the element that triggered the modal, moves
// focus to the first focusable inside the modal, and installs a
// keydown handler that (a) wraps Tab / Shift+Tab so focus can't
// leave the modal, (b) treats ESC as a close intent. closeModal
// uninstalls the handler and restores focus to the opener.
//
// All four modals (actor selector, redaction request, attach
// source, source detail) flow through these two functions. The
// invariant "focus is always somewhere meaningful" holds across
// open and close.

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'button:not([disabled])',
  'input:not([disabled])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  '[tabindex]:not([tabindex="-1"])',
].join(',');

const modalState = {
  active: null,   // { el, opener, keydownHandler, onEscape }
};

function focusablesIn(modalEl) {
  return Array.from(modalEl.querySelectorAll(FOCUSABLE_SELECTOR))
    .filter(el => !el.hasAttribute('hidden') && el.offsetParent !== null);
}

function openModal(modalEl, opts = {}) {
  if (!modalEl) return;
  // If another modal is open, close it first — the stack of two
  // open modals is a known accessibility footgun.
  if (modalState.active) closeModal();

  // Caller may pass an explicit opener — useful when there's an
  // async gap (e.g. await fetch) between the click and the modal
  // appearing, by which time activeElement has drifted.
  const opener = opts.opener || document.activeElement;
  modalEl.hidden = false;

  // Move focus to the configured initial target, or the first
  // focusable element, or the modal panel itself as a fallback.
  let target = null;
  if (opts.initialFocus) {
    target = modalEl.querySelector(opts.initialFocus);
  }
  if (!target) {
    const focusables = focusablesIn(modalEl);
    target = focusables[0] || modalEl.querySelector('.modal__panel');
  }
  if (target && typeof target.focus === 'function') {
    target.focus();
  }

  const onKeydown = (e) => {
    if (e.key === 'Escape' && opts.escapeCloses !== false) {
      e.preventDefault();
      closeModal();
      if (typeof opts.onEscape === 'function') opts.onEscape();
      return;
    }
    if (e.key === 'Tab') {
      const focusables = focusablesIn(modalEl);
      if (focusables.length === 0) {
        e.preventDefault();
        return;
      }
      const first = focusables[0];
      const last = focusables[focusables.length - 1];
      if (e.shiftKey && document.activeElement === first) {
        e.preventDefault();
        last.focus();
      } else if (!e.shiftKey && document.activeElement === last) {
        e.preventDefault();
        first.focus();
      }
    }
  };
  document.addEventListener('keydown', onKeydown);
  modalState.active = { el: modalEl, opener, keydownHandler: onKeydown };
}

function closeModal() {
  const s = modalState.active;
  if (!s) return;
  document.removeEventListener('keydown', s.keydownHandler);
  s.el.hidden = true;
  modalState.active = null;
  // Restore focus to the opener if it still exists in the document.
  if (s.opener && document.contains(s.opener) && typeof s.opener.focus === 'function') {
    s.opener.focus();
  }
}

// announce writes msg to the polite live region. Used for
// result/submit announcements (e.g. "redaction request submitted").
// Static state on initial load should NOT go through this — only
// state changes that the user triggered or that arrive
// asynchronously.
function announce(msg) {
  const region = document.getElementById('live-status');
  if (!region) return;
  // Briefly blank then set so AT re-announces even if the same
  // message fires twice in a row.
  region.textContent = '';
  // Schedule the actual write to the next microtask so the empty
  // string lands first.
  Promise.resolve().then(() => { region.textContent = msg; });
}

// --- Renders ---------------------------------------------------------

function renderActor() {
  const selector = $('#actor-selector');
  const label = $('#actor-selector-label');
  const devPill = $('#actor-selector-dev-pill');
  const switchBtn = $('#actor-switch-btn');
  if (!state.actor) {
    selector.hidden = true;
    return;
  }
  selector.hidden = false;
  // UX follow-up pass: chrome shows the display name only — the
  // email address used to ride along here for dev-session
  // disambiguation, but the chrome pill now reads as identity,
  // not as an audit-style mailto. The DEV AUTH chip next to the
  // name still signals when the X-Dev-Actor-Id header is in use,
  // which is the dev-disambiguation case the email previously
  // covered.
  label.textContent = state.actor.displayName;
  // The DEV AUTH pill + "Switch actor" button only make sense when
  // the X-Dev-Actor-Id header is actually being honoured.
  devPill.hidden = !state.actor.devAuth;
  switchBtn.hidden = !authInfo.devAuthEnabled;
}

function renderSignInView() {
  $('#signin-view').hidden = false;
  $('#layout').hidden = true;
  $('#actor-selector').hidden = true;

  // Google button: show only when the server has OAuth configured;
  // otherwise show a clear "not configured" notice so the user isn't
  // staring at an empty card wondering what's wrong.
  $('#signin-google').hidden = !authInfo.googleEnabled;
  $('#signin-google-unavailable').hidden = authInfo.googleEnabled;

  // Dev path: only when DEV_AUTH_ENABLED.
  $('#signin-dev').hidden = !authInfo.devAuthEnabled;
}

function renderDashboardView() {
  $('#signin-view').hidden = true;
  $('#layout').hidden = false;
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

  // UX simplification pass — "Previous teammates" is lead-only.
  // Even if the contractor list endpoint ever surfaced past rows
  // to a non-lead actor, the section stays hidden.
  const isLead = state.actor && state.actor.role === 'lead';
  $('.sidebar__section--past').style.display =
    (state.contractors.past.length && isLead) ? '' : 'none';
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
  // UX simplification pass — the profile header no longer renders
  // the four-cell governance dl (Stewardship/Retention/Visibility/
  // Subject access). The #profile-stewardship element is now a
  // hidden span; we still set its textContent so anything
  // listening on a future-restored dl finds the value, and so
  // dev tooling that inspects the element doesn't see a stale
  // "—" placeholder.
  const stewardship = state.currentContractor.relationshipEnded
    ? `Past · ${formatDateOnly(state.currentContractor.relationshipSince)} → ${formatDateOnly(state.currentContractor.relationshipEnded)}`
    : `Active · since ${formatDateOnly(state.currentContractor.relationshipSince)}`;
  const stewardshipEl = $('#profile-stewardship');
  if (stewardshipEl) stewardshipEl.textContent = stewardship;

  // M4.2 slice E — Bio link to the contractor's read-only
  // M4.2 profile page. The href carries the current
  // contractor id so a lead clicking the link lands on
  // /dashboard/contractors/{id}/profile.
  const bioLink = $('#profile-bio-link');
  if (bioLink && state.currentContractor.id) {
    bioLink.href = '/dashboard/contractors/' + state.currentContractor.id + '/profile';
    bioLink.hidden = false;
  }
}

// UX follow-up pass: renderTimeline now paints into the
// Messages container and respects state.messagesExpanded.
//
//   * 0 notes  → friendly placeholder, Show more hidden.
//   * 1–5 notes → all notes rendered, Show more hidden.
//   * >5 notes  → first 5 rendered with a Show more button
//     (which expands the rest in place); a Show less reverts.
//
// We re-wire the Show more click handler each render because
// renderTimeline() reassigns innerHTML on the timeline section
// but NOT on the show-more button row (which lives outside
// #timeline). The button itself is stable, so its handler
// only needs to be attached once; we guard with a dataset flag.
function renderTimeline() {
  const tl = $('#timeline');
  const showMoreRow = $('#messages-show-more-row');
  const showMoreBtn = $('#messages-show-more');
  tl.innerHTML = '';

  if (state.notes.length === 0) {
    tl.appendChild(el('p', { className: 'placeholder', style: 'height:auto;margin:24px 0' },
      'No notes yet for this teammate.'));
    if (showMoreRow) showMoreRow.hidden = true;
    return;
  }

  const total = state.notes.length;
  const expanded = state.messagesExpanded === true;
  const visibleCount = expanded
    ? total
    : Math.min(total, MESSAGES_DEFAULT_VISIBLE);

  for (let i = 0; i < visibleCount; i++) {
    tl.appendChild(renderNote(state.notes[i]));
  }

  if (showMoreRow && showMoreBtn) {
    if (total > MESSAGES_DEFAULT_VISIBLE) {
      showMoreRow.hidden = false;
      if (expanded) {
        showMoreBtn.textContent = 'Show less';
        showMoreBtn.setAttribute('aria-expanded', 'true');
      } else {
        const hidden = total - MESSAGES_DEFAULT_VISIBLE;
        showMoreBtn.textContent = 'Show more (' + hidden + ' more)';
        showMoreBtn.setAttribute('aria-expanded', 'false');
      }
      // Wire-once guard. The button lives in the static HTML,
      // so attaching the listener on first render is enough.
      if (!showMoreBtn.dataset.wired) {
        showMoreBtn.dataset.wired = '1';
        showMoreBtn.addEventListener('click', () => {
          state.messagesExpanded = !state.messagesExpanded;
          renderTimeline();
        });
      }
    } else {
      showMoreRow.hidden = true;
    }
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

  // Sources strip. Always rendered (even empty) on non-redacted
  // notes so the add-source affordance is reachable; on redacted
  // notes we only show existing source chips.
  if (note.sources && note.sources.length > 0) {
    wrap.appendChild(renderSourcesStrip(note));
  } else if (!note.redacted) {
    wrap.appendChild(renderSourcesStrip(note));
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
  // Calls /api/me to learn the current session state. Two outcomes:
  //   * 200 → bind state.actor and return true.
  //   * 401 → clear state.actor and return false. Caller will render
  //     the sign-in view.
  try {
    const me = await api('GET', '/api/me');
    state.actor = {
      personId: me.personId || '',
      displayName: me.displayName,
      role: me.role,
      email: me.email || '',
      devAuth: !!me.devAuth,
    };
    // CSRF token only exists for real session-cookie sessions; dev
    // auth returns an empty string and the server skips CSRF for
    // that path.
    state.csrfToken = me.csrfToken || '';
    renderActor();
    return true;
  } catch (err) {
    state.actor = null;
    state.csrfToken = '';
    renderActor();
    if (err.status === 401) return false;
    // Anything else (500, network) — still treat as unauthenticated so
    // the user sees a useful screen. The error gets logged for
    // diagnosis.
    console.error('loadActor failed:', err);
    return false;
  }
}

async function logout() {
  try {
    await api('POST', '/auth/logout');
  } catch (err) {
    // /auth/logout always returns 204 — but be defensive anyway.
    console.warn('logout request failed:', err);
  }
  // Drop the dev actor too: if we were running on dev auth, the user
  // explicitly clicked "Sign out" so we shouldn't bounce them back
  // into the same dev actor on reload.
  setActorId('');
  // Reload to clear all in-memory state and re-run init() against the
  // now-unauthenticated server.
  window.location.assign('/');
}

async function loadContractors() {
  state.contractors = await api('GET', '/api/contractors');
  renderSidebar();
  // M3.4.1 Stage 3 — if a transcript staged a note before the
  // navigation back to /, prefer the staged contractor id over
  // the default auto-selection so the staged text lands in the
  // right composer. Falls back to the longest-tenured contractor
  // when no staging is pending or the staged contractor isn't in
  // the lead's active list (e.g., relationship ended between the
  // transcript view and the dashboard load).
  let preselectId = null;
  const stagedPickup = readStagedNotePickup();
  if (stagedPickup) {
    // Stash the payload in state so renderComposerState can
    // apply it when the composer is rendered (and unlocked).
    state.stagedNotePickup = stagedPickup;
    if (stagedPickup.contractorId) {
      const inActive = state.contractors.active.some(c => c.id === stagedPickup.contractorId);
      if (inActive) preselectId = stagedPickup.contractorId;
    }
  }
  if (!state.currentContractorId) {
    if (preselectId) {
      await selectContractor(preselectId);
    } else if (state.contractors.active.length > 0) {
      // Server sorts by started_at ASC; longest-tenured first.
      await selectContractor(state.contractors.active[0].id);
    }
  }
}

// readStagedNotePickup pulls (and clears) the staged-note payload
// from sessionStorage. Called once per dashboard load. Returns
// null when no staging is pending OR the payload is malformed.
// The pickup is intentionally one-shot — calling twice on the
// same dashboard load returns the payload once, then null.
function readStagedNotePickup() {
  try {
    const raw = sessionStorage.getItem(STAGED_NOTE_KEY);
    if (!raw) return null;
    sessionStorage.removeItem(STAGED_NOTE_KEY);
    // Two payload shapes are supported:
    //   - JSON object: {text, contractorId} (transcript stage)
    //   - Plain string: just the text (legacy / sessionStorage fallback)
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && parsed.text) {
        return parsed;
      }
    } catch (_) { /* not JSON, treat as plain text */ }
    if (typeof raw === 'string' && raw.length > 0) {
      return { text: raw, contractorId: null };
    }
    return null;
  } catch (e) {
    console.warn('staged-note pickup failed:', e);
    return null;
  }
}

// state.stagedNotePickup is set during init() and consumed once
// by renderComposerState. We hold the payload until the composer
// is actually visible so the textarea exists to receive it.
function applyStagedNotePickup() {
  if (!state.stagedNotePickup) return;
  const bodyTA = document.getElementById('composer-body');
  if (!bodyTA || bodyTA.disabled) return;
  bodyTA.value = state.stagedNotePickup.text;
  // The locked nudge per M3.4.1 §7e + amendment 8. Show it
  // inline below the textarea so the lead sees it before they
  // press Save. Cleared automatically once the lead edits or
  // submits.
  showStagedNoteNudge('Review and rewrite in your own words before saving.');
  state.stagedNotePickup = null;
  bodyTA.focus();
  // Move caret to end so the lead can immediately edit.
  const len = bodyTA.value.length;
  bodyTA.setSelectionRange(len, len);
}

function showStagedNoteNudge(text) {
  const composer = document.getElementById('composer');
  if (!composer) return;
  let nudge = composer.querySelector('.composer__staged-nudge');
  if (!nudge) {
    nudge = document.createElement('p');
    nudge.className = 'composer__staged-nudge';
    const submit = document.getElementById('composer-submit');
    if (submit && submit.parentNode) {
      submit.parentNode.insertBefore(nudge, submit);
    } else {
      composer.appendChild(nudge);
    }
  }
  nudge.textContent = text;
  // Clear the nudge once the lead starts editing — they've seen
  // it; keeping it pinned past the first keystroke is nagging.
  const bodyTA = document.getElementById('composer-body');
  if (bodyTA) {
    const clearOnce = () => {
      if (nudge && nudge.parentNode) nudge.parentNode.removeChild(nudge);
      bodyTA.removeEventListener('input', clearOnce);
    };
    bodyTA.addEventListener('input', clearOnce);
  }
}

async function selectContractor(id) {
  state.currentContractorId = id;
  state.correctionTargetId = null;
  // UX follow-up pass: Messages thread collapses back to the
  // first-5 view each time the user picks a different teammate
  // so a long expand from a previous teammate doesn't carry
  // visual context across.
  state.messagesExpanded = false;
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
    renderReviewSummary();     // M3.3 — recompute counts after the timeline refresh
    renderComposerContext();   // M3.3 — read-only chips above the textarea
    // Meetings + pulses load in parallel — they're sibling
    // surfaces, not part of the timeline response shape. A failure
    // in either should NOT take the timeline down with it, so we
    // catch separately.
    refreshMeetings();
    refreshPulses();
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

async function refreshMeetings() {
  if (!state.currentContractorId) return;
  const listEl = $('#meetings-list');
  if (!listEl) return;
  // M3.5: fetch the per-contractor list AND the lead-scoped sync
  // status in parallel. The sync status is lead-wide (not
  // contractor-scoped) so it could be cached across profile
  // switches, but a fresh fetch on each profile load is cheap and
  // keeps the indicator honest if a sync ran while the lead was
  // browsing.
  const [listResult, statusResult] = await Promise.allSettled([
    api('GET', `/api/contractors/${state.currentContractorId}/meetings`),
    api('GET', `/api/meetings/sync-status`),
  ]);
  if (listResult.status === 'fulfilled') {
    state.meetings = (listResult.value && listResult.value.meetings) || [];
    state.meetingsVisibleCount = MEETINGS_PAGE_SIZE;
  } else {
    // Don't blow up the profile if /meetings fails — log + render
    // empty state. The lead's primary surface (the timeline) is
    // independent of meeting intelligence in M3.1a.
    console.error('refreshMeetings list failed:', listResult.reason);
    state.meetings = [];
    state.meetingsVisibleCount = MEETINGS_PAGE_SIZE;
  }
  if (statusResult.status === 'fulfilled') {
    state.meetingsSyncStatus = statusResult.value || null;
  } else {
    console.error('refreshMeetings sync-status failed:', statusResult.reason);
    state.meetingsSyncStatus = null;
  }
  renderMeetings();
  renderMeetingsSyncStatus();
  // M3.3 — recompute the review summary now that meetings are loaded.
  renderReviewSummary();
  renderComposerContext();
}

// renderMeetingsSyncStatus paints the M3.5 freshness badge in the
// Meeting intelligence section header AND the empty-state copy
// when the per-contractor list is empty. The two are coordinated
// here because the empty-state copy depends on the global
// freshness ("no Fireflies meetings visible for this profile yet"
// vs "no Fireflies meetings matched this contractor in the latest
// sync"). See docs/M3.5-fireflies-sync-status-design.md §9.
//
// IMPORTANT — copy discipline: the indicator never claims global
// sync health. It only describes what RLS-scoped data can prove:
// "this lead can see meetings synced at T" or "this lead has no
// visible meetings yet." The secondary helper line on the
// no-visible state explicitly names all three plausible causes
// (no matches, no sync, no verified-email match) so the reader is
// not led to a single conclusion the data does not support.
function renderMeetingsSyncStatus() {
  const wrapEl = $('#meetings-sync-status');
  const dotEl = $('#meetings-sync-dot');
  const textEl = $('#meetings-sync-text');
  const emptyEl = $('#meetings-empty');
  const emptyPrimaryEl = $('#meetings-empty-primary');
  const emptySecondaryEl = $('#meetings-empty-secondary');
  if (!wrapEl || !dotEl || !textEl) return;

  const status = state.meetingsSyncStatus;
  // If the sync-status fetch failed we hide the badge entirely —
  // a half-rendered indicator is worse than no indicator. The
  // empty-state still renders below if the per-contractor list
  // happens to be empty.
  if (!status || !status.freshness) {
    wrapEl.hidden = true;
    dotEl.className = 'meetings__sync-dot';
    textEl.textContent = '';
    if (emptyEl) {
      emptyEl.hidden = state.meetings.length > 0;
      if (emptyPrimaryEl) emptyPrimaryEl.textContent = 'No Fireflies meetings for this contractor.';
      if (emptySecondaryEl) emptySecondaryEl.hidden = true;
    }
    return;
  }

  // Header badge: dot + primary text. The dot's variant class
  // drives the colour (fresh = green, stale = amber,
  // no_visible_meetings_yet = grey). CSS owns the actual colours.
  dotEl.className = 'meetings__sync-dot meetings__sync-dot--' + status.freshness;
  let headerText;
  switch (status.freshness) {
    case 'fresh':
      headerText = 'Fireflies last synced ' + relativeAgo(status.lastSyncedAt);
      break;
    case 'stale':
      headerText = 'Fireflies last synced ' + relativeAgo(status.lastSyncedAt);
      break;
    case 'no_visible_meetings_yet':
      headerText = 'No Fireflies meetings visible for this profile yet.';
      break;
    default:
      // Future-proofing: an unknown freshness value renders
      // neutrally rather than crashing the UI.
      headerText = '';
  }
  textEl.textContent = headerText;
  wrapEl.hidden = false;

  // Empty-state copy — only relevant when the per-contractor list
  // is empty.
  if (!emptyEl || !emptyPrimaryEl || !emptySecondaryEl) return;
  if (state.meetings.length > 0) {
    emptyEl.hidden = true;
    return;
  }
  emptyEl.hidden = false;
  if (status.freshness === 'no_visible_meetings_yet') {
    emptyPrimaryEl.textContent = 'No Fireflies meetings visible for this profile yet.';
    emptySecondaryEl.textContent = 'This can mean no matched meetings, no sync yet, or meetings not matched by verified email.';
    emptySecondaryEl.hidden = false;
  } else {
    // freshness=fresh OR stale + per-contractor list empty:
    // the sync ran (recently or not) and this contractor had no
    // matches. Copy must not blame the contractor.
    emptyPrimaryEl.textContent = 'No Fireflies meetings matched this contractor in the latest sync.';
    emptySecondaryEl.textContent = '';
    emptySecondaryEl.hidden = true;
  }
}

// relativeAgo produces a short "X ago" string for the M3.5
// freshness badge. Cap precision at days so the badge does not
// imply seconds-level accuracy of a sync run. Returns "just now"
// for anything under a minute and "30+ days ago" beyond a month
// to avoid spurious specificity on stale rows.
function relativeAgo(isoString) {
  if (!isoString) return '';
  const then = Date.parse(isoString);
  if (!isFinite(then)) return '';
  const diffMs = Date.now() - then;
  if (diffMs < 0) return 'just now';
  const sec = Math.floor(diffMs / 1000);
  if (sec < 60) return 'just now';
  const min = Math.floor(sec / 60);
  if (min < 60) return min + 'm ago';
  const hr = Math.floor(min / 60);
  if (hr < 24) return hr + 'h ago';
  const day = Math.floor(hr / 24);
  if (day < 30) return day + 'd ago';
  return '30+ days ago';
}

function renderMeetings() {
  const listEl = $('#meetings-list');
  if (!listEl) return;
  const paginationEl = $('#meetings-pagination');
  const countEl = $('#meetings-pagination-count');
  const loadMoreBtn = $('#meetings-load-more');
  const meetings = state.meetings || [];
  const visibleCount = Math.min(state.meetingsVisibleCount || MEETINGS_PAGE_SIZE, meetings.length);

  listEl.innerHTML = '';
  for (const m of meetings.slice(0, visibleCount)) {
    listEl.appendChild(renderMeetingCard(m));
  }

  if (!paginationEl || !countEl || !loadMoreBtn) return;
  if (meetings.length <= MEETINGS_PAGE_SIZE) {
    paginationEl.hidden = true;
    countEl.textContent = '';
    loadMoreBtn.hidden = true;
    return;
  }

  paginationEl.hidden = false;
  countEl.textContent = `Showing ${visibleCount} of ${meetings.length}`;
  loadMoreBtn.hidden = visibleCount >= meetings.length;
  loadMoreBtn.disabled = visibleCount >= meetings.length;
}

function renderMeetingCard(m) {
  // M3.4.1 — the card body becomes a link to the internal meeting
  // detail page. The contractor id in the URL is REQUIRED for the
  // route's cid==subject_person_id assertion; it comes from the
  // current profile context, NOT from the meeting payload (the
  // backend doesn't echo subject_person_id on the list endpoint
  // and the design's route-encoded scope makes it the URL's job
  // to carry that context, not the API response's).
  //
  // The existing "Open in Fireflies" affordance stays as a SECOND
  // click target inside the card — separate button, separate
  // event handler — so a lead who wants to bypass the internal
  // page and go straight to Fireflies still can. The external
  // path is never replaced (M3.4.1 §6c, binding).
  const detailHref = state.currentContractorId
    ? `/contractors/${encodeURIComponent(state.currentContractorId)}/meetings/${encodeURIComponent(m.id)}`
    : null;

  const wrap = el(detailHref ? 'a' : 'article', {
    className: 'meeting' + (detailHref ? ' meeting--link' : ''),
    'aria-label': `Meeting: ${m.title || 'Untitled'} — open meeting detail`,
    ...(detailHref ? { href: detailHref } : {}),
  });

  // Header: title, type pill, time.
  // M3.6 — when availabilityStatus is "unavailable", add a
  // small neutral "Unavailable" badge next to the type pill.
  // Card body remains clickable (amendment 5): the preserved
  // metadata is the tombstone's value; disabling the click
  // would hide it.
  const titleRow = el('div', { className: 'meeting__title-row' },
    el('h3', { className: 'meeting__title' }, m.title || '(untitled)'),
    meetingTypeBadge(m.meetingType),
  );
  if (m.availabilityStatus === 'unavailable') {
    titleRow.appendChild(el('span', {
      className: 'meeting__unavailable-badge',
      'aria-label': 'This meeting is no longer available in Fireflies',
      title: 'No longer available in Fireflies',
    }, 'Unavailable'));
  }
  const header = el('div', { className: 'meeting__header' },
    titleRow,
    el('span', { className: 'meeting__time' }, formatMeetingTime(m.startedAt, m.durationMinutes)),
  );
  wrap.appendChild(header);

  // Meta line: organizer + participant count.
  const metaPieces = [];
  if (m.organizerName) {
    metaPieces.push(`Organised by ${m.organizerName}`);
  } else if (m.organizerEmail) {
    metaPieces.push(`Organised by ${m.organizerEmail}`);
  }
  if (typeof m.participantCount === 'number') {
    const noun = m.participantCount === 1 ? 'participant' : 'participants';
    metaPieces.push(`${m.participantCount} ${noun}`);
  }
  if (metaPieces.length > 0) {
    wrap.appendChild(el('p', { className: 'meeting__meta' }, metaPieces.join(' · ')));
  }

  // Open in Fireflies. Same audited-interstitial pattern as source
  // links — never render a raw href to the external URL. Click on
  // this button stops propagation so the card's link to the
  // internal detail page does NOT fire (the lead chose to bypass
  // the internal page on purpose).
  //
  // M3.6: when the meeting is unavailable, the button becomes a
  // dead control (amendment 4): disabled attribute, no onclick,
  // neutral tooltip, does NOT route to /api/meetings/{id}/open.
  const cardUnavailable = m.availabilityStatus === 'unavailable';
  const openBtn = el('button', {
    type: 'button',
    className: 'meeting__open' + (cardUnavailable ? ' meeting__open--disabled' : ''),
    'aria-label': cardUnavailable
      ? `"${m.title || 'untitled'}" is no longer available in Fireflies`
      : `Open meeting "${m.title || 'untitled'}" in Fireflies (audited)`,
    ...(cardUnavailable
      ? {
          disabled: true,
          'aria-disabled': 'true',
          title: 'Not available — meeting is no longer in Fireflies.',
        }
      : {}),
    onclick: cardUnavailable
      ? (e) => { e.stopPropagation(); e.preventDefault(); }
      : (e) => {
          e.stopPropagation();
          e.preventDefault();
          window.open(
            `/api/meetings/${encodeURIComponent(m.id)}/open`,
            '_blank',
            'noopener,noreferrer',
          );
        },
  }, 'Open in Fireflies');
  wrap.appendChild(el('div', { className: 'meeting__actions' }, openBtn));

  return wrap;
}

function meetingTypeBadge(meetingType) {
  const label = {
    one_on_one: '1:1',
    internal: 'Internal',
    client_call: 'Client call',
    unknown: 'Unclassified',
  }[meetingType] || meetingType;
  return el('span', {
    className: `meeting__type meeting__type--${meetingType || 'unknown'}`,
  }, label);
}

function formatMeetingTime(iso, durationMinutes) {
  const base = formatDate(iso);
  if (durationMinutes && durationMinutes > 0) {
    return `${base} · ${durationMinutes} min`;
  }
  return base;
}

// --- Pulse (M3.2a) -------------------------------------------------
//
// Descriptive-only metrics per Amendment 4 — no score / sentiment /
// risk / benchmark surface. The renderer is intentionally a
// numbers-and-text affair; if a future change adds a colour-banded
// "health" pill here, that's the regression to catch in code review.

async function refreshPulses() {
  if (!state.currentContractorId) return;
  const wrap = $('#pulse-metrics');
  const empty = $('#pulse-empty');
  if (!wrap) return;
  try {
    state.pulseMetrics = await api('GET', `/api/contractors/${state.currentContractorId}/pulse`);
  } catch (err) {
    console.error('refreshPulses failed:', err);
    state.pulseMetrics = null;
  }
  // M3.3 — also load the invitation list so the strip's "recent
  // pulses" count knows the denominator. List fetch failure is
  // isolated; the metrics card is still rendered.
  try {
    const resp = await api('GET', `/api/contractors/${state.currentContractorId}/pulse/invitations`);
    state.pulseInvitations = (resp && resp.invitations) || [];
  } catch (err) {
    console.error('refreshPulses (invitations) failed:', err);
    state.pulseInvitations = [];
  }
  renderPulses();
  const m = state.pulseMetrics || {};
  const hasAny =
    (m.responseRate && (m.responseRate.sent || m.responseRate.responded)) ||
    (m.trendSeries && m.trendSeries.length) ||
    (m.latestFreeText && m.latestFreeText.length) ||
    (m.eventFeedback && m.eventFeedback.length);
  empty.hidden = !!hasAny;
  // M3.3 — recompute the review summary + composer context now that
  // pulse data is loaded.
  renderReviewSummary();
  renderComposerContext();
}

function renderPulses() {
  const wrap = $('#pulse-metrics');
  if (!wrap) return;
  wrap.innerHTML = '';
  const m = state.pulseMetrics;
  if (!m) return;

  // Stat row: latest avg + response rate.
  const statRow = el('dl', { className: 'pulse__stat-row' });
  const latestText = (m.latestAverageRating == null || m.latestAverageRating === undefined)
    ? '—'
    : Number(m.latestAverageRating).toFixed(1);
  statRow.appendChild(el('div', { className: 'pulse__stat' },
    el('dt', {}, 'Latest vibe'),
    el('dd', {}, latestText),
  ));
  const rr = m.responseRate || { responded: 0, sent: 0, windowDays: 90 };
  statRow.appendChild(el('div', { className: 'pulse__stat' },
    el('dt', {}, `Replies (${rr.windowDays}d)`),
    el('dd', {}, rr.sent === 0 ? '—' : `${rr.responded}/${rr.sent}`),
  ));
  wrap.appendChild(statRow);

  // Trend sparkline — simple flex of bars. No moving average,
  // no smoothing. Empty placeholder when there's nothing.
  if (m.trendSeries && m.trendSeries.length > 0) {
    const trendWrap = el('div', { className: 'pulse__trend',
      'aria-label': 'Trend of latest average ratings, oldest to most recent.',
    });
    const max = 5; // likert_1_5 max
    for (const p of m.trendSeries) {
      const h = Math.max(2, Math.round((Number(p.averageRating) / max) * 32));
      trendWrap.appendChild(el('div', {
        className: 'pulse__trend-bar',
        style: `height:${h}px`,
        title: `${formatDate(p.submittedAt)} · avg ${Number(p.averageRating).toFixed(1)}`,
      }));
    }
    wrap.appendChild(trendWrap);
  } else {
    wrap.appendChild(el('p', { className: 'pulse__trend-empty' },
      'No trend yet — needs at least one reply.'));
  }

  // Latest free-text — verbatim.
  if (m.latestFreeText && m.latestFreeText.length > 0) {
    wrap.appendChild(el('h3', { className: 'pulse__subhead' }, 'Latest replies'));
    const list = el('div', { className: 'pulse__list' });
    for (const e of m.latestFreeText) {
      list.appendChild(renderPulseFreeText(e));
    }
    wrap.appendChild(list);
  }

  // Event-based feedback (if any). Dated by event_date.
  if (m.eventFeedback && m.eventFeedback.length > 0) {
    wrap.appendChild(el('h3', { className: 'pulse__subhead' }, 'Event-specific feedback'));
    const list = el('div', { className: 'pulse__list' });
    for (const ev of m.eventFeedback) {
      const item = el('div', { className: 'pulse__entry' });
      item.appendChild(el('p', { className: 'pulse__entry-head' },
        el('span', {}, ev.eventLabel || '(no label)'),
        el('span', {}, ev.eventDate),
      ));
      if (ev.freeText && ev.freeText.length > 0) {
        for (const f of ev.freeText) {
          item.appendChild(el('p', { className: 'pulse__entry-prompt' }, f.questionPrompt));
          item.appendChild(el('p', { className: 'pulse__entry-body' }, f.body));
        }
      }
      list.appendChild(item);
    }
    wrap.appendChild(list);
  }
}

function renderPulseFreeText(entry) {
  const item = el('div', { className: 'pulse__entry' });
  item.appendChild(el('p', { className: 'pulse__entry-head' },
    el('span', { className: 'pulse__entry-prompt' }, entry.questionPrompt || ''),
    el('span', {}, formatDate(entry.submittedAt)),
  ));
  item.appendChild(el('p', { className: 'pulse__entry-body' }, entry.body || ''));
  return item;
}

// --- Review summary strip (M3.3) -----------------------------------
//
// Counts-only, descriptive-only. The strip's value is to surface
// "what changed recently" without forcing the lead to scan the
// whole profile. It is NEVER a dashboard:
//
//   * No qualitative labels.
//   * No threshold colour bands.
//   * No rank / cohort comparison.
//   * No computed health flag.
//
// Every chip's styling is identical across the full value range.
// "—" renders when the underlying data is missing.

function renderReviewSummary() {
  const meetingsEl = $('#review-summary-meetings-value');
  const pulsesEl = $('#review-summary-pulses-value');
  const ratingEl = $('#review-summary-rating-value');
  if (!meetingsEl) return; // strip not in DOM yet

  // Recent meetings: 14d window over state.meetings (already
  // loaded by refreshMeetings). The API returns startedAt as
  // ISO-8601 UTC; compare against now() minus 14 days.
  const meetings = Array.isArray(state.meetings) ? state.meetings : null;
  if (meetings === null) {
    meetingsEl.textContent = '—';
  } else {
    const cutoff = Date.now() - 14 * 24 * 60 * 60 * 1000;
    let n = 0;
    for (const m of meetings) {
      const t = Date.parse(m.startedAt || '');
      if (!isNaN(t) && t >= cutoff) n++;
    }
    meetingsEl.textContent = String(n);
  }

  // Recent pulses: 30d window over the pulse invitations list.
  // We count both responded and sent — non-response is participation
  // data, not performance data (M3.2 Amendment), but it IS still
  // "a pulse was sent in the window."
  const invitations = Array.isArray(state.pulseInvitations) ? state.pulseInvitations : null;
  if (invitations === null) {
    pulsesEl.textContent = '—';
  } else {
    const cutoff = Date.now() - 30 * 24 * 60 * 60 * 1000;
    let n = 0;
    for (const i of invitations) {
      const t = Date.parse(i.sentAt || '');
      if (!isNaN(t) && t >= cutoff) n++;
    }
    pulsesEl.textContent = String(n);
  }

  // Latest pulse rating: pulled straight from the metrics endpoint.
  // One decimal. Never labelled. Identical styling at any value.
  const m = state.pulseMetrics;
  if (m && (m.latestAverageRating !== null && m.latestAverageRating !== undefined)) {
    ratingEl.textContent = Number(m.latestAverageRating).toFixed(1);
  } else {
    ratingEl.textContent = '—';
  }

  // The governance counters were intentionally removed from the
  // lead-facing dashboard. Keep this renderer scoped to the three
  // friendly summary chips that still exist in the DOM.
}

// --- Composer contextual reminders (M3.3) --------------------------
//
// READ-ONLY chips above the textarea showing the most recent
// meeting + most recent pulse. The panel is a memory aid:
//
//   * No "attach" / "cite" / "link" affordance. The composer's
//     only attach surface remains the existing M2.3 source modal
//     (the "+ Add source" button on each note in the timeline).
//   * No autofill from any chip into the note text.
//   * No URL or id of a pulse response or another note copied
//     into the composer body.
//
// Removing this panel must not change any data the system
// collects — it is purely a UI nudge.

function renderComposerContext() {
  const wrap = $('#composer-context-chips');
  if (!wrap) return;
  wrap.innerHTML = '';

  // Most recent meeting.
  const meeting = mostRecentMeeting();
  if (meeting) {
    wrap.appendChild(renderContextChip(
      'Recent meeting',
      `${formatDate(meeting.startedAt)} · ${meeting.title || '(untitled)'}`,
    ));
  }

  // Most recent pulse — sent or responded.
  const pulse = mostRecentPulseInvitation();
  if (pulse) {
    wrap.appendChild(renderContextChip(
      'Recent pulse',
      `${formatDate(pulse.sentAt)} · ${pulse.status || 'sent'}`,
    ));
  }

  // Pending-redaction reminder when the composer is in
  // correction mode for a note that's already in pending state.
  if (state.correctionTargetId) {
    const target = (state.notes || []).find(n => n.id === state.correctionTargetId);
    if (target && target.pendingRedaction) {
      wrap.appendChild(renderContextChip(
        'Note state',
        'Pending redaction request',
      ));
    }
  }
}

function renderContextChip(label, value) {
  const chip = el('div', {
    className: 'composer__context-chip',
    'aria-readonly': 'true',
  });
  chip.appendChild(el('span', { className: 'composer__context-chip-label' }, label));
  chip.appendChild(el('span', { className: 'composer__context-chip-value' }, value));
  return chip;
}

function mostRecentMeeting() {
  const ms = state.meetings;
  if (!Array.isArray(ms) || ms.length === 0) return null;
  // The API already orders meetings most-recent first.
  return ms[0];
}

function mostRecentPulseInvitation() {
  const is = state.pulseInvitations;
  if (!Array.isArray(is) || is.length === 0) return null;
  // The API already orders invitations most-recent first.
  return is[0];
}

// --- Pulse send modal ---

function openPulseSendModal() {
  const modal = $('#pulse-send-modal');
  const err = $('#pulse-send-error');
  const preview = $('#pulse-send-preview');
  if (err) { err.hidden = true; err.textContent = ''; }
  if (preview) preview.hidden = true;
  // Reset event fields visibility based on the currently-selected template.
  updatePulseSendEventFieldsVisibility();
  if (modal && typeof openModal === 'function') {
    openModal(modal);
  } else if (modal) {
    modal.hidden = false;
  }
}

function closePulseSendModal() {
  if (typeof closeModal === 'function') closeModal();
  const modal = $('#pulse-send-modal');
  if (modal) modal.hidden = true;
}

function updatePulseSendEventFieldsVisibility() {
  const sel = $('#pulse-send-template');
  const ev = $('#pulse-send-event');
  if (!sel || !ev) return;
  // Cadence is encoded in the template option's text; the heuristic
  // is "the option label includes 'event-based'". Cleaner would be
  // a per-option data attribute, but the seeded set is tiny.
  const isEvent = (sel.selectedOptions[0] || {}).text.toLowerCase().includes('event');
  ev.hidden = !isEvent;
}

async function submitPulseSend() {
  const err = $('#pulse-send-error');
  err.hidden = true; err.textContent = '';
  const templateId = $('#pulse-send-template').value;
  const isEvent = !$('#pulse-send-event').hidden;
  const body = {
    contractorId: state.currentContractorId,
    templateId,
  };
  if (isEvent) {
    const label = $('#pulse-send-event-label').value.trim();
    const date = $('#pulse-send-event-date').value;
    if (!label || !date) {
      err.hidden = false;
      err.textContent = 'Event label and date are required for event-based templates.';
      return;
    }
    body.eventLabel = label;
    body.eventDate = date;
  }
  let resp;
  try {
    resp = await api('POST', '/api/pulse/invitations', body);
  } catch (e) {
    err.hidden = false;
    err.textContent = (e && e.message) ? e.message : 'Failed to create pulse.';
    return;
  }
  if (resp && resp.previewUrl) {
    $('#pulse-send-preview-url').textContent = resp.previewUrl;
    $('#pulse-send-preview').hidden = false;
    if (typeof announce === 'function') {
      announce('Vibe check sent. Dev preview link is shown below the form.');
    }
  } else if (typeof announce === 'function') {
    announce('Vibe check sent. Your teammate will get an email.');
    closePulseSendModal();
  } else {
    closePulseSendModal();
  }
  // Refresh metrics so the lead sees the new "sent" tick.
  refreshPulses();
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
  // M3.4.1 Stage 3 — apply any staged-note payload from
  // sessionStorage (set by the transcript "Use in note" path).
  // Runs after the textarea is unlocked above; no-op when
  // nothing is staged or the composer is paused.
  applyStagedNotePickup();
}

function startCorrection(noteId) {
  state.correctionTargetId = noteId;
  renderComposerState();
  $('#composer-body').focus();
}

// --- Sources (M2.3) -------------------------------------------------

function renderSourcesStrip(note) {
  const strip = el('div', { className: 'note__sources' });
  for (const src of (note.sources || [])) {
    strip.appendChild(renderSourceChip(src));
  }
  if (!note.redacted) {
    strip.appendChild(el('button', {
      type: 'button', className: 'note__add-source',
      onclick: () => openSourceModal(note.id),
    }, '+ Add source'));
  }
  return strip;
}

function renderSourceChip(src) {
  if (src.redacted) {
    // Render as a disabled-shaped <button> so screen-reader tooling
    // treats it as a non-actionable control rather than inert text.
    // aria-disabled communicates the state; the onclick is a no-op.
    return el('button', {
      type: 'button',
      className: 'source-chip source-chip--redacted',
      'aria-disabled': 'true',
      'aria-label': `Source redacted (${src.kind}). Not available.`,
      title: 'Source redacted; not available.',
      onclick: (e) => e.preventDefault(),
    },
      el('span', { className: 'source-chip__kind' }, src.kind),
      ' redacted source',
    );
  }
  // Click behaviour depends on kind:
  //   link        → window.open('/api/sources/{id}/open') so the
  //                 audited interstitial lands in a new tab. The raw
  //                 URL is NEVER rendered as an <a href="https://…">
  //                 — that would skip the audit + leak the URL.
  //   excerpt/observation → audited GET /api/sources/{id} then show
  //                 the detail modal with the decrypted body.
  const label = src.label || `(${src.kind})`;
  const ariaLabel = src.kind === 'link'
    ? `Open external link source: ${label}`
    : `View source ${label} (${src.kind})`;
  return el('button', {
    type: 'button', className: 'source-chip',
    'aria-label': ariaLabel,
    onclick: () => activateSource(src),
  },
    el('span', { className: 'source-chip__kind' }, src.kind),
    el('span', {}, label),
  );
}

function activateSource(src) {
  // Policy_owner always lands in the detail modal — that's the
  // surface where the Redact action lives, and skipping straight
  // to the link would hide the redaction affordance behind a
  // browser nav. Leads keep the original direct-open behaviour
  // for link kinds.
  const isPolicyOwner = state.actor && state.actor.role === 'policy_owner';
  if (src.kind === 'link' && !isPolicyOwner) {
    // Open in a new tab via the audited endpoint. Browser issues a
    // GET, server audits, server 302s to the URL. Never a direct
    // href to the external site.
    window.open(`/api/sources/${encodeURIComponent(src.id)}/open`, '_blank', 'noopener,noreferrer');
    return;
  }
  openSourceDetail(src.id);
}

// --- Add-source modal ---

function openSourceModal(noteId) {
  state.sourceTargetNoteId = noteId;
  $('#source-error').hidden = true;
  $('#source-error').textContent = '';
  $('#source-label').value = '';
  $('#source-url').value = '';
  $('#source-body').value = '';
  // Default to link kind.
  document.querySelectorAll('input[name=source-kind]').forEach(r => { r.checked = (r.value === 'link'); });
  updateSourceModalKind();
  openModal($('#source-modal'), { initialFocus: '#source-label' });
}

function closeSourceModal() {
  state.sourceTargetNoteId = null;
  closeModal();
}

function updateSourceModalKind() {
  const kind = (document.querySelector('input[name=source-kind]:checked') || {}).value || 'link';
  const urlField = $('#source-url-field');
  const bodyField = $('#source-body-field');
  const bodyLabel = $('#source-body-label');
  const bodyTA = $('#source-body');
  if (kind === 'link') {
    urlField.hidden = false;
    bodyField.hidden = true;
  } else {
    urlField.hidden = true;
    bodyField.hidden = false;
    if (kind === 'excerpt') {
      bodyLabel.textContent = 'Excerpt';
      bodyTA.placeholder = 'Paste the text fragment. Encrypted at rest.';
    } else {
      bodyLabel.textContent = 'Observation (human-authored)';
      bodyTA.placeholder = 'Your direct observation. Encrypted at rest.';
    }
  }
}

async function submitSource() {
  const errEl = $('#source-error');
  errEl.hidden = true; errEl.textContent = '';
  if (!state.sourceTargetNoteId) return;
  const kind = (document.querySelector('input[name=source-kind]:checked') || {}).value || 'link';
  const label = $('#source-label').value.trim();
  const url = $('#source-url').value.trim();
  const body = $('#source-body').value.trim();
  const payload = { kind };
  if (label) payload.label = label;
  if (kind === 'link') {
    if (!url) { showSourceError('URL is required for a link source.'); return; }
    payload.url = url;
  } else {
    if (!body) { showSourceError('Content is required for excerpt or observation.'); return; }
    payload.body = body;
  }
  try {
    await api('POST', `/api/coaching-notes/${state.sourceTargetNoteId}/sources`, payload);
    closeSourceModal();
    await refreshTimeline();
  } catch (err) {
    showSourceError(err.message || 'Could not attach source.');
  }
}

function showSourceError(msg) {
  const errEl = $('#source-error');
  errEl.hidden = false;
  errEl.textContent = msg;
}

// --- Source detail modal (excerpt / observation) ---

async function openSourceDetail(sourceId) {
  const opener = document.activeElement;
  $('#source-detail-error').hidden = true;
  $('#source-detail-error').textContent = '';
  try {
    const resp = await api('GET', `/api/sources/${encodeURIComponent(sourceId)}`);
    const meta = $('#source-detail-meta');
    meta.innerHTML = '';
    const rows = [
      ['Kind', resp.kind],
      ['Label', resp.label || '(no label)'],
      ['Author', resp.authorName || '(unknown)'],
      ['Created', formatDate(resp.createdAt)],
    ];
    if (resp.redacted) {
      rows.push(['Status', 'Redacted']);
      if (resp.redactedAt) rows.push(['Redacted', formatDate(resp.redactedAt)]);
      if (resp.redactedByName) rows.push(['Redacted by', resp.redactedByName]);
    }
    for (const [k, v] of rows) {
      meta.appendChild(el('dt', {}, k));
      meta.appendChild(el('dd', {}, v));
    }
    $('#source-detail-body').textContent = resp.redacted
      ? ''
      : (resp.body || '');

    // Redact affordance: policy_owner only, and only when the
    // source isn't already redacted.
    const canRedact = state.actor && state.actor.role === 'policy_owner' && !resp.redacted;
    $('#source-detail-redact').hidden = !canRedact;
    const btn = $('#source-detail-redact-btn');
    btn.hidden = !canRedact;
    btn.disabled = false;
    btn.dataset.sourceId = sourceId;
    $('#source-detail-redact-reason').value = '';

    openModal($('#source-detail-modal'), {
      opener,
      initialFocus: canRedact ? '#source-detail-redact-reason' : '#source-detail-modal .modal__cancel',
    });
  } catch (err) {
    console.error('openSourceDetail failed:', err);
    // Tiny inline error: the user will retry. We deliberately don't
    // re-show a banner; the chip just doesn't open.
  }
}

function closeSourceDetail() { closeModal(); }

async function submitSourceRedact() {
  const btn = $('#source-detail-redact-btn');
  const sourceId = btn.dataset.sourceId;
  if (!sourceId) return;
  const reason = $('#source-detail-redact-reason').value.trim();
  const errEl = $('#source-detail-error');
  errEl.hidden = true; errEl.textContent = '';
  btn.disabled = true;
  try {
    const payload = {};
    if (reason) payload.reason = reason;
    await api('POST', `/api/sources/${encodeURIComponent(sourceId)}/redact`, payload);
    closeSourceDetail();
    // Refresh whichever surface we're on so the chip becomes a
    // tombstone immediately.
    if (queueState.currentDetail) {
      await openQueueDetail(queueState.currentDetail.item.id);
    } else if (state.currentContractorId) {
      await refreshTimeline();
    }
  } catch (err) {
    errEl.hidden = false;
    errEl.textContent = err.message || 'Could not redact source.';
    btn.disabled = false;
  }
}

// --- Redaction modal ---

function openRedactionModal(noteId) {
  state.redactionTargetId = noteId;
  $('#redaction-error').hidden = true;
  $('#redaction-justification').value = '';
  $('#redaction-category').value = 'inaccurate';
  openModal($('#redaction-modal'), { initialFocus: '#redaction-category' });
}
function closeRedactionModal() {
  state.redactionTargetId = null;
  closeModal();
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
    announce('Redaction request submitted. Pending policy review.');
  } catch (err) {
    errEl.hidden = false;
    errEl.textContent = err.message;
  }
}

// --- Actor modal (dev-only) ---

function openActorModal() {
  if (!authInfo.devAuthEnabled) return; // safety: should never be reachable
  $('#actor-uuid').value = getActorId() || '';
  $('#actor-error').hidden = true;
  openModal($('#actor-modal'), { initialFocus: '#actor-uuid' });
}
function closeActorModal() { closeModal(); }
async function submitActor() {
  const v = $('#actor-uuid').value.trim();
  if (!v) {
    setActorId('');
    closeActorModal();
    return;
  }
  setActorId(v);
  const ok = await loadActor();
  if (!ok) {
    $('#actor-error').hidden = false;
    $('#actor-error').textContent = 'Could not verify actor. Check the UUID is one the server knows about.';
    return;
  }
  closeActorModal();
  // Reset any sticky state from a previous actor, then route by role.
  state.currentContractorId = null;
  state.currentContractor = null;
  await routeByRole();
}

// routeByRole picks the right top-level view for the now-bound actor.
// Called from both init() (first load) and submitActor() (actor swap).
async function routeByRole() {
  if (state.actor && state.actor.role === 'policy_owner') {
    renderQueueView();
    await loadQueue();
    return;
  }
  // M4.2 slice D — contractor root view.
  //
  // Contractors landing on /dashboard see the new three-card
  // surface (My Profile / My Clients / Team-placeholder)
  // instead of the lead-shell + "Select a contractor to view
  // their coaching record." placeholder. Closes M4.3 follow-up
  // #7 from the E smoke.
  if (state.actor && state.actor.role === 'contractor') {
    await renderContractorDashboardRoot();
    return;
  }
  renderDashboardView();
  await loadContractors();
  // M4.3 commit C — probe the Clients-tab flag for leads and
  // surface the sidebar nav entry if M4_CLIENTS_ENABLED is on.
  // Background work; doesn't block the dashboard paint.
  wireClientsTabNav();
  // M4.3 commit E — probe the contractor surface for
  // contractors. Same flag gate; surfaces a "Your client
  // events" link in the sidebar when the contractor has at
  // least one assigned visible event.
  //
  // Kept here as a no-op for non-contractor actors: the
  // function returns early when role != 'contractor'.
  wireContractorClientsTabNav();
}

// --- Init ------------------------------------------------------------

// --- Redaction review queue (policy_owner) ----------------------

const queueState = {
  tab: 'pending',  // 'pending' | 'resolved'
  pending: [],
  resolved: [],
  currentDetail: null, // the full detail response when a request is open
};

function renderQueueView() {
  $('#signin-view').hidden = true;
  $('#layout').hidden = true;
  $('#queue-view').hidden = false;
  $('#actor-selector').hidden = false;
}

async function loadQueue() {
  // Fetch both tabs up-front. The list shapes are small (metadata
  // only — no body, no justification), so the round-trip is cheap
  // and switching tabs becomes instant. Refreshing one tab after an
  // approve/reject calls loadQueue() again, which re-fetches both.
  await Promise.all([loadPending(), loadResolved()]);
  renderActiveTab();
}

async function loadPending() {
  try {
    const resp = await api('GET', '/api/redaction-queue');
    queueState.pending = resp.pending || [];
  } catch (err) {
    queueState.pending = [];
    console.error('loadPending failed:', err);
  }
}

async function loadResolved() {
  try {
    const resp = await api('GET', '/api/redaction-queue/resolved');
    queueState.resolved = resp.resolved || [];
  } catch (err) {
    queueState.resolved = [];
    console.error('loadResolved failed:', err);
  }
}

function setQueueTab(tab) {
  queueState.tab = tab;
  const pending = $('#queue-tab-pending');
  const resolved = $('#queue-tab-resolved');
  pending.classList.toggle('queue__tab--active', tab === 'pending');
  pending.setAttribute('aria-selected', String(tab === 'pending'));
  resolved.classList.toggle('queue__tab--active', tab === 'resolved');
  resolved.setAttribute('aria-selected', String(tab === 'resolved'));
  // Roving tabindex pattern (M2.7 pass 4): the selected tab is the
  // only tab in the document tab order. Arrow keys move between
  // tabs without leaving the tablist; Tab moves to the panel.
  pending.tabIndex = (tab === 'pending') ? 0 : -1;
  resolved.tabIndex = (tab === 'resolved') ? 0 : -1;
  renderActiveTab();
}

// onQueueTabKeydown implements ARIA Authoring Practices keyboard
// support for the tablist: Left/Right move between tabs (with wrap),
// Home/End jump to ends, Enter/Space activate (the underlying
// <button> already does that via its native click).
function onQueueTabKeydown(e) {
  const tabs = [$('#queue-tab-pending'), $('#queue-tab-resolved')];
  const currentIdx = tabs.indexOf(document.activeElement);
  if (currentIdx === -1) return;
  let nextIdx = null;
  switch (e.key) {
    case 'ArrowRight':
      nextIdx = (currentIdx + 1) % tabs.length;
      break;
    case 'ArrowLeft':
      nextIdx = (currentIdx - 1 + tabs.length) % tabs.length;
      break;
    case 'Home':
      nextIdx = 0;
      break;
    case 'End':
      nextIdx = tabs.length - 1;
      break;
    default:
      return;
  }
  e.preventDefault();
  const next = tabs[nextIdx];
  setQueueTab(next.dataset.tab);
  next.focus();
}

function renderActiveTab() {
  if (queueState.tab === 'pending') {
    $('#queue-resolved').hidden = true;
    $('#queue-resolved-empty').hidden = true;
    renderQueueList();
  } else {
    $('#queue-list').innerHTML = '';
    $('#queue-empty').hidden = true;
    closeQueueDetail(); // resolved tab has no detail panel
    renderResolvedList();
  }
}

function renderQueueList() {
  const list = $('#queue-list');
  list.innerHTML = '';
  $('#queue-list').hidden = false;
  if (queueState.pending.length === 0) {
    $('#queue-empty').hidden = false;
    return;
  }
  $('#queue-empty').hidden = true;
  for (const item of queueState.pending) {
    const node = el('article', {
      className: 'queue-item',
      onclick: () => openQueueDetail(item.id),
    },
      el('div', { className: 'queue-item__line1' },
        el('span', { className: 'queue-item__subject' }, item.subjectName),
        el('span', { className: 'queue-item__sep' }, '·'),
        el('span', {}, `${item.noteKind} note by ${item.authorName}`),
      ),
      el('span', { className: 'queue-item__category' }, item.reasonCategory.replace(/_/g, ' ')),
      el('div', { className: 'queue-item__line2' },
        `Requested by ${item.requesterName} `,
        el('span', { className: 'queue-item__time' }, formatDate(item.requestedAt)),
      ),
    );
    list.appendChild(node);
  }
}

function renderResolvedList() {
  const list = $('#queue-resolved');
  list.innerHTML = '';
  list.hidden = false;
  if (queueState.resolved.length === 0) {
    $('#queue-resolved-empty').hidden = false;
    return;
  }
  $('#queue-resolved-empty').hidden = true;
  for (const item of queueState.resolved) {
    const outcomeClass = item.outcome === 'redacted'
      ? 'resolved-item__outcome--redacted'
      : 'resolved-item__outcome--rejected';
    const node = el('article', { className: 'resolved-item' },
      el('div', { className: 'resolved-item__line1' },
        el('span', {}, item.subjectName),
        el('span', { className: 'queue-item__sep' }, '·'),
        el('span', {}, `note by ${item.authorName}`),
        el('span', { className: 'queue-item__sep' }, '·'),
        el('span', {}, `requester said: ${item.reasonCategory.replace(/_/g, ' ')}`),
      ),
      el('span', { className: 'resolved-item__outcome ' + outcomeClass }, item.outcome),
      el('div', { className: 'resolved-item__line2' },
        `Requested by ${item.requesterName} `,
        el('span', { className: 'resolved-item__time' }, formatDate(item.requestedAt)),
        ' · resolved by ',
        item.resolverName,
        ' ',
        el('span', { className: 'resolved-item__time' }, formatDate(item.resolvedAt)),
      ),
      el('div', { className: 'resolved-item__resolution-category' },
        'Resolution category: ',
        el('strong', {}, (item.resolutionCategory || 'unspecified').replace(/_/g, ' ')),
      ),
    );
    list.appendChild(node);
  }
}

async function openQueueDetail(requestId) {
  $('#queue-detail-error').hidden = true;
  resetResolutionForm();
  try {
    const resp = await api('GET', `/api/redaction-queue/${requestId}`);
    queueState.currentDetail = resp;
    renderQueueDetail();
  } catch (err) {
    console.error('openQueueDetail failed:', err);
    showQueueDetailError(err.message || 'Could not load this request.');
  }
}

function renderQueueDetail() {
  const d = queueState.currentDetail;
  if (!d) { $('#queue-detail').hidden = true; return; }
  $('#queue-detail').hidden = false;
  const meta = $('#queue-detail-meta');
  meta.innerHTML = '';
  const rows = [
    ['Subject', d.item.subjectName],
    ['Note', `${d.item.noteKind} · written by ${d.item.authorName} on ${formatDate(d.item.noteCreatedAt)}`],
    ['Requested by', `${d.item.requesterName} on ${formatDate(d.item.requestedAt)}`],
    ['Category', d.item.reasonCategory.replace(/_/g, ' ')],
  ];
  for (const [label, value] of rows) {
    meta.appendChild(el('dt', {}, label));
    meta.appendChild(el('dd', {}, value));
  }
  $('#queue-detail-note').textContent = d.body || '';
  $('#queue-detail-justification').textContent = d.justification || '';

  // Source chips, when present. Each chip routes through the
  // existing source detail modal (which adds a Redact action for
  // policy_owner). Link chips behave the same as on the lead
  // timeline — window.open('/api/sources/{id}/open').
  const srcSection = $('#queue-detail-sources');
  const srcList = $('#queue-detail-sources-list');
  srcList.innerHTML = '';
  const sources = d.sources || [];
  if (sources.length === 0) {
    srcSection.hidden = true;
  } else {
    srcSection.hidden = false;
    for (const src of sources) {
      srcList.appendChild(renderSourceChip(src));
    }
  }
}

function closeQueueDetail() {
  queueState.currentDetail = null;
  $('#queue-detail').hidden = true;
  $('#queue-detail-error').hidden = true;
}

function showQueueDetailError(msg) {
  const errEl = $('#queue-detail-error');
  errEl.hidden = false;
  errEl.textContent = msg;
}

// readResolutionForm pulls the category + notes off the detail panel
// form, validates that a category is selected, and returns null +
// an error message if not. Shared between approve and reject so
// the validation message is identical.
function readResolutionForm() {
  const category = $('#queue-resolution-category').value;
  const notes = $('#queue-resolution-notes').value.trim();
  if (!category) {
    showQueueDetailError('A resolution category is required.');
    return null;
  }
  const payload = { resolutionCategory: category };
  if (notes) payload.notes = notes;
  return payload;
}

function resetResolutionForm() {
  $('#queue-resolution-category').value = '';
  $('#queue-resolution-notes').value = '';
}

async function approveCurrent() {
  if (!queueState.currentDetail) return;
  const payload = readResolutionForm();
  if (!payload) return;
  const id = queueState.currentDetail.item.id;
  try {
    await api('POST', `/api/redaction-queue/${id}/approve`, payload);
    resetResolutionForm();
    closeQueueDetail();
    await loadQueue();
  } catch (err) {
    showQueueDetailError(err.message || 'Could not approve.');
  }
}

async function rejectCurrent() {
  if (!queueState.currentDetail) return;
  const payload = readResolutionForm();
  if (!payload) return;
  const id = queueState.currentDetail.item.id;
  try {
    await api('POST', `/api/redaction-queue/${id}/reject`, payload);
    resetResolutionForm();
    closeQueueDetail();
    await loadQueue();
  } catch (err) {
    showQueueDetailError(err.message || 'Could not reject.');
  }
}

// --- M3.4.1 Stage 1: internal meeting detail page ----------------

// MEETING_DETAIL_PATH_RE matches /contractors/{cid}/meetings/{mid}
// where cid + mid are uuids. The SPA router uses this to decide
// when to render the meeting-detail view vs the default dashboard.
// Strict on uuid shape so a typo'd URL falls through to the
// default view (and the server's spa-fallback handler still
// served index.html, so the lead doesn't get a hard 404).
const MEETING_DETAIL_PATH_RE = /^\/contractors\/([0-9a-fA-F-]{36})\/meetings\/([0-9a-fA-F-]{36})\/?$/;

function meetingDetailRouteParams(pathname) {
  const m = MEETING_DETAIL_PATH_RE.exec(pathname || '');
  if (!m) return null;
  return { contractorId: m[1], meetingId: m[2] };
}

// renderMeetingDetailView is the M3.4.1 Stage 1 view. Toggles the
// detail-page <main>, hides the other top-level views, fetches the
// scoped detail endpoint, and paints metadata. Hard 404 on the
// fetch lands in the "not available" dead-end (the same uniform-
// 404 shape the backend returns on cid/mid mismatch or RLS deny).
async function renderMeetingDetailView(params) {
  // Hide every other top-level view.
  const signin = $('#signin-view');
  const layout = $('#layout');
  const queue = $('#queue-view');
  const detail = $('#meeting-detail-view');
  if (signin) signin.hidden = true;
  if (layout) layout.hidden = true;
  if (queue) queue.hidden = true;
  if (!detail) return;
  detail.hidden = false;

  // Reset per-meeting state. Without this, navigating from
  // meeting-A → meeting-B could let A's transcript count drive
  // B's lead-prep empty-state classification.
  state.meetingDetailTranscriptCount = null;

  // Back-link points to the contractor profile. The dashboard
  // renders the contractor by default; refining the back URL to
  // pre-select the contractor is a Stage-2-and-later polish.
  const back = $('#meeting-detail-back');
  if (back) {
    // Internal path only. We use property assignment instead of
    // attribute-set to avoid colliding with the M2.6 source
    // tripwire that scans for DOM-constructed anchors leaking
    // to external URLs.
    back.href = '/';
    back.onclick = (e) => {
      // Use history.back if we got here from the dashboard so the
      // lead's scroll position is preserved; otherwise a plain
      // navigation to /. Both honour the SPA's reload-on-arrival
      // behaviour because Stage 1 doesn't keep dashboard state
      // across the meeting page.
      if (document.referrer && document.referrer.indexOf(window.location.origin) === 0) {
        e.preventDefault();
        history.back();
      }
    };
  }

  // Hide content panels while loading.
  $('#meeting-detail-loading').hidden = false;
  $('#meeting-detail-notfound').hidden = true;

  let resp;
  try {
    resp = await api(
      'GET',
      `/api/contractors/${encodeURIComponent(params.contractorId)}/meetings/${encodeURIComponent(params.meetingId)}`,
    );
  } catch (err) {
    console.error('renderMeetingDetailView failed:', err);
    $('#meeting-detail-loading').hidden = true;
    $('#meeting-detail-notfound').hidden = false;
    return;
  }
  $('#meeting-detail-loading').hidden = true;

  if (!resp || !resp.id) {
    $('#meeting-detail-notfound').hidden = false;
    return;
  }

  // Title + type + time.
  $('#meeting-detail-title').textContent = resp.title || '(untitled)';
  const typeEl = $('#meeting-detail-type');
  typeEl.textContent = ({
    one_on_one: '1:1',
    internal: 'Internal',
    client_call: 'Client call',
    unknown: 'Unclassified',
  })[resp.meetingType] || resp.meetingType || '';
  typeEl.className = `meeting-detail__type meeting-detail__type--${resp.meetingType || 'unknown'}`;
  $('#meeting-detail-when').textContent = formatMeetingTime(resp.startedAt, resp.durationMinutes);

  // Sync freshness — per-meeting, server-classified. The badge
  // uses the same dot variants + relative-time helper M3.5 uses
  // for the global indicator; this just operates on one row.
  const syncWrap = $('#meeting-detail-sync');
  const syncDot = $('#meeting-detail-sync-dot');
  const syncText = $('#meeting-detail-sync-text');
  if (resp.freshness) {
    syncDot.className = 'meeting-detail__sync-dot meeting-detail__sync-dot--' + resp.freshness;
    syncText.textContent = resp.freshness === 'fresh' || resp.freshness === 'stale'
      ? `Fireflies last synced ${relativeAgo(resp.lastSeenAt)}`
      : '';
    syncWrap.hidden = !syncText.textContent;
  } else {
    syncWrap.hidden = true;
  }

  // Metadata dl.
  const organiser = resp.organizerName || resp.organizerEmail || '—';
  $('#meeting-detail-organizer').textContent = organiser;
  $('#meeting-detail-duration').textContent = resp.durationMinutes
    ? `${resp.durationMinutes} minutes`
    : '—';
  $('#meeting-detail-date').textContent = formatMeetingTime(resp.startedAt, 0).replace(/\s*\(.*\)\s*$/, '');

  // Participants list.
  const partUL = $('#meeting-detail-participants');
  partUL.innerHTML = '';
  for (const p of (resp.participants || [])) {
    const label = p.displayName ? `${p.displayName} <${p.email}>` : p.email;
    const badges = [];
    if (p.isOrganizer) badges.push('organiser');
    if (p.isInternal) badges.push('internal');
    const badgeText = badges.length ? ` · ${badges.join(', ')}` : '';
    partUL.appendChild(el('li', { className: 'meeting-detail__participant' }, label + badgeText));
  }

  // Open in Fireflies — routes through the same audited
  // interstitial. The page's button delegates to /open exactly
  // like the card's button does.
  //
  // M3.6: when the meeting is unavailable, the button becomes a
  // dead control (amendment 4, binding). No onclick, disabled
  // attribute, neutral tooltip. The button does NOT route to
  // /api/meetings/{id}/open — the URL would 404 anyway, but the
  // honest signal is "this is no longer available," not "click
  // and find out."
  const openBtn = $('#meeting-detail-open');
  const isUnavailable = resp.availabilityStatus === 'unavailable';
  if (isUnavailable) {
    openBtn.disabled = true;
    openBtn.onclick = null;
    openBtn.setAttribute('aria-disabled', 'true');
    openBtn.setAttribute('title', 'Not available — meeting is no longer in Fireflies.');
    openBtn.classList.add('meeting-detail__open--disabled');
  } else {
    openBtn.disabled = false;
    openBtn.removeAttribute('aria-disabled');
    openBtn.removeAttribute('title');
    openBtn.classList.remove('meeting-detail__open--disabled');
    openBtn.onclick = () => {
      window.open(
        `/api/meetings/${encodeURIComponent(resp.id)}/open`,
        '_blank',
        'noopener,noreferrer',
      );
    };
  }

  // M3.6 unavailable banner. Shown only when the API says the
  // meeting is unavailable. Secondary line carries the
  // unavailable_since date (best-effort parse; falls back to a
  // generic line on parse failure so the banner remains honest).
  const banner = $('#meeting-detail-unavailable-banner');
  const bannerSecondary = $('#meeting-detail-unavailable-secondary');
  if (isUnavailable && banner) {
    let secondary = 'Metadata is preserved here as a record of the meeting.';
    if (resp.unavailableSince) {
      const sinceDate = new Date(resp.unavailableSince);
      if (!isNaN(sinceDate.getTime())) {
        secondary = `Marked unavailable on ${sinceDate.toISOString().slice(0, 10)}. ` + secondary;
      }
    }
    bannerSecondary.textContent = secondary;
    banner.hidden = false;
  } else if (banner) {
    banner.hidden = true;
  }

  // Gate-status footer — describes the CURRENT state of which
  // surfaces are live, not a roadmap. Each branch says what the
  // page is actually showing right now AND why anything missing
  // is missing (which posture is unsigned). M3.4.1 Stages 2/3
  // (transcript + summary) light up under the Fireflies posture;
  // Stage 4 (lead prep) requires BOTH postures.
  const gs = resp.gateStatus || {};
  const primary = $('#meeting-detail-footer-primary');
  const secondary = $('#meeting-detail-footer-secondary');
  if (gs.firefliesPostureSigned && gs.llmPostureSigned) {
    primary.textContent = 'Showing meeting metadata, Fireflies summary, transcript, and LLM-drafted lead prep.';
    secondary.textContent = 'Both provider postures signed off. Lead-prep drafts are encrypted at rest with a 7-day window.';
  } else if (gs.firefliesPostureSigned) {
    primary.textContent = 'Showing meeting metadata, Fireflies summary, and transcript.';
    secondary.textContent = 'Fireflies posture signed; LLM-vendor posture not signed — the lead-prep panel requires LLM sign-off before landing here.';
  } else {
    primary.textContent = 'Showing meeting metadata only.';
    secondary.textContent = 'Provider postures not signed off; transcripts and AI-assisted prep require provider sign-off before landing here.';
  }

  // M3.4.1 Stage 3 — show the transcript section when Fireflies
  // posture is configured AND the meeting is available. Stage 4
  // (lead-prep) adds itself to this same gate-aware reveal flow
  // when its LLM posture gate clears.
  const transcriptSection = document.getElementById('meeting-detail-transcript-section');
  if (transcriptSection) {
    const showTranscript = gs.firefliesPostureSigned &&
      resp.availabilityStatus !== 'unavailable';
    transcriptSection.hidden = !showTranscript;
    if (showTranscript) {
      wireTranscriptLoad(params.contractorId, resp.id);
    }
  }
  // M3.4.1 Stage 2 — show the Fireflies summary section under
  // the same gate as the transcript (same Fireflies posture,
  // same availability filter).
  const summarySection = document.getElementById('meeting-detail-summary-section');
  if (summarySection) {
    const showSummary = gs.firefliesPostureSigned &&
      resp.availabilityStatus !== 'unavailable';
    summarySection.hidden = !showSummary;
    if (showSummary) {
      wireSummaryLoad(params.contractorId, resp.id);
    }
  }
  // M3.4.1 Stage 4 — show the lead-prep section under the
  // BOTH-posture gate (Fireflies + LLM) AND the availability
  // filter. The wireLeadPrepPanel also kicks off a read-side
  // GET on reveal so an existing non-expired review surfaces
  // without the lead needing to click Generate again.
  const leadPrepSection = document.getElementById('meeting-detail-lead-prep-section');
  if (leadPrepSection) {
    const showLeadPrep = gs.firefliesPostureSigned &&
      gs.llmPostureSigned &&
      resp.availabilityStatus !== 'unavailable';
    leadPrepSection.hidden = !showLeadPrep;
    if (showLeadPrep) {
      wireLeadPrepPanel(params.contractorId, resp.id);
    }
  }
}

// M3.4.1 Stage 3 — staging contract (binding from design §7e):
// the maximum length of a single "Use in note" span. Enforced
// on the client so a lead can't accidentally drag a 5000-char
// monologue into the composer.
const TRANSCRIPT_STAGE_MAX_CHARS = 200;

// Key used in sessionStorage to ferry staged text from the
// meeting detail page back to the contractor profile composer.
// sessionStorage is the right vehicle: persists across the
// full-page navigation back to /, scoped to the tab, cleared on
// tab close. localStorage would leak across tabs; query params
// would put transcript text in the URL bar / history.
const STAGED_NOTE_KEY = 'hr_dashboard_staged_note';

function wireTranscriptLoad(contractorId, meetingId) {
  const loadBtn = document.getElementById('meeting-detail-transcript-load');
  if (!loadBtn || loadBtn._wired === meetingId) return;
  loadBtn._wired = meetingId;
  loadBtn.onclick = async () => {
    loadBtn.disabled = true;
    loadBtn.textContent = 'Loading transcript…';
    const errEl = document.getElementById('meeting-detail-transcript-error');
    errEl.hidden = true;
    errEl.textContent = '';
    try {
      const resp = await api(
        'GET',
        `/api/contractors/${encodeURIComponent(contractorId)}/meetings/${encodeURIComponent(meetingId)}/transcript`,
      );
      const sentences = (resp && resp.sentences) || [];
      // Capture the count so the lead-prep panel can classify a
      // later empty artifact as "thin transcript" vs "valid
      // empty" (M3.4.1 follow-up).
      state.meetingDetailTranscriptCount = sentences.length;
      renderTranscriptSentences(sentences, contractorId);
      loadBtn.hidden = true;
    } catch (err) {
      console.error('transcript fetch failed:', err);
      errEl.textContent = 'Couldn\'t fetch the transcript right now. The audit log recorded the attempt.';
      errEl.hidden = false;
      loadBtn.disabled = false;
      loadBtn.textContent = 'Retry';
    }
  };
}

// renderTranscriptSentences paints the sentence list and wires
// "Use in note" buttons. Speaker names are verbatim from
// Fireflies — never joined to people.id (M3.4.1 §12).
function renderTranscriptSentences(sentences, contractorId) {
  const listEl = document.getElementById('meeting-detail-transcript-list');
  const nudgeEl = document.getElementById('meeting-detail-transcript-nudge');
  if (!listEl) return;
  listEl.innerHTML = '';
  if (sentences.length === 0) {
    const empty = document.createElement('p');
    empty.className = 'meeting-detail__transcript-empty';
    empty.textContent = 'No transcript sentences returned for this meeting.';
    listEl.appendChild(empty);
    listEl.hidden = false;
    nudgeEl.hidden = false;
    return;
  }
  for (const s of sentences) {
    const wrap = document.createElement('div');
    wrap.className = 'meeting-detail__transcript-sentence';
    wrap.setAttribute('role', 'listitem');
    // M3.4.2: data-start-time-sec lets the lead-prep "Verify in
    // transcript" button locate this sentence by its timestamp.
    // Float string preserves the exact value the API returned.
    wrap.setAttribute('data-start-time-sec', String(s.startTimeSec));
    const meta = document.createElement('span');
    meta.className = 'meeting-detail__transcript-sentence-meta';
    meta.textContent = formatTranscriptTimestamp(s.startTimeSec) +
      (s.speakerName ? ' · ' + s.speakerName : '');
    const text = document.createElement('span');
    text.className = 'meeting-detail__transcript-sentence-text';
    text.textContent = s.text || '';
    const action = document.createElement('button');
    action.type = 'button';
    action.className = 'meeting-detail__transcript-use';
    action.textContent = 'Use in note';
    action.setAttribute('aria-label',
      'Stage this sentence into the contractor profile composer (max 200 characters)');
    action.onclick = () => stageTranscriptText(s.text || '', contractorId);
    wrap.appendChild(meta);
    wrap.appendChild(text);
    wrap.appendChild(action);
    listEl.appendChild(wrap);
  }
  listEl.hidden = false;
  nudgeEl.hidden = false;
}

// stageTranscriptText caps the staged text at 200 chars and
// stashes it in sessionStorage, then navigates to the contractor
// profile. The composer on the profile reads sessionStorage on
// load (see init() handlers) and pre-populates the textarea with
// the locked nudge "Review and rewrite in your own words before
// saving." Staging is NOT a write; nothing audits until the lead
// presses Save (M3.4.1 §7e binding).
function stageTranscriptText(text, contractorId) {
  if (!text) return;
  const trimmed = String(text);
  const capped = trimmed.length > TRANSCRIPT_STAGE_MAX_CHARS
    ? trimmed.slice(0, TRANSCRIPT_STAGE_MAX_CHARS)
    : trimmed;
  // JSON-encoded so the contractor profile can route the
  // pre-populate to the right composer. The contractorId is the
  // M3.4.1 §6a-asserted scope from the URL we came from — the
  // dashboard double-checks it's still in the lead's active list
  // before pre-selecting, so a relationship ending between stage
  // and pickup degrades to "land on default contractor" rather
  // than rendering a foreign contractor's composer.
  try {
    sessionStorage.setItem(STAGED_NOTE_KEY, JSON.stringify({
      text: capped,
      contractorId: contractorId,
    }));
  } catch (e) {
    // sessionStorage can throw (private mode, full quota). The
    // text is lost in that edge case; the lead can re-stage.
    console.warn('sessionStorage unavailable for note staging:', e);
  }
  // Navigate back to the dashboard. The lead lands on /, sees
  // the composer pre-populated. Same internal-only navigation
  // shape the back-link uses.
  window.location.href = '/';
}

// formatTranscriptTimestamp turns seconds into a mm:ss (or
// h:mm:ss for long meetings) display. Used only for the
// transcript panel; never persisted, never audited.
function formatTranscriptTimestamp(sec) {
  if (typeof sec !== 'number' || !isFinite(sec) || sec < 0) return '0:00';
  const total = Math.floor(sec);
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  const pad = (n) => (n < 10 ? '0' + n : '' + n);
  if (h > 0) return h + ':' + pad(m) + ':' + pad(s);
  return m + ':' + pad(s);
}

// --- M3.4.1 Stage 2: Fireflies-native summary panel ----------------
//
// Mirror of the Stage 3 transcript-load shape. Lazy-load on
// click (every fetch lands an audit row); render Fireflies-
// native fields with a "Generated by Fireflies" provenance pill
// and per-item "Use in note" staging via sessionStorage. Same
// 200-char cap, same locked nudge, same Save-stays-manual
// contract as the transcript.
//
// Forbidden surface (M3.4.1 §5d.ii, binding): no sentiment,
// score, risk, ranking, performance, evaluation field labels
// — not in the JSON, not in the rendered DOM, not in any
// derived UI string. The API response is shape-controlled by
// meetingSummaryResponse; this JS code renders exactly the
// five Fireflies-native fields and nothing else.

function wireSummaryLoad(contractorId, meetingId) {
  const loadBtn = document.getElementById('meeting-detail-summary-load');
  if (!loadBtn || loadBtn._wired === meetingId) return;
  loadBtn._wired = meetingId;
  loadBtn.onclick = async () => {
    loadBtn.disabled = true;
    loadBtn.textContent = 'Loading summary…';
    const errEl = document.getElementById('meeting-detail-summary-error');
    errEl.hidden = true;
    errEl.textContent = '';
    try {
      const resp = await api(
        'GET',
        `/api/contractors/${encodeURIComponent(contractorId)}/meetings/${encodeURIComponent(meetingId)}/summary`,
      );
      renderSummaryPanel(resp || {}, contractorId);
      loadBtn.hidden = true;
    } catch (err) {
      console.error('summary fetch failed:', err);
      errEl.textContent = 'Couldn\'t fetch the Fireflies summary right now. The audit log recorded the attempt.';
      errEl.hidden = false;
      loadBtn.disabled = false;
      loadBtn.textContent = 'Retry';
    }
  };
}

// renderSummaryPanel paints the five Fireflies-native fields as
// separate cards. Each non-empty field renders a card; empty
// fields are skipped silently (a meeting with no action_items
// shouldn't render an empty section). Each card has a "Use in
// note" button that stages the field's text (capped at 200
// chars) into the composer via sessionStorage.
function renderSummaryPanel(summary, contractorId) {
  const listEl = document.getElementById('meeting-detail-summary-list');
  const nudgeEl = document.getElementById('meeting-detail-summary-nudge');
  if (!listEl) return;
  listEl.innerHTML = '';

  // Render order: short summary (headline), overview (full),
  // action items, topics discussed, outline. Empty fields are
  // hidden — a Fireflies-side empty short_summary shouldn't
  // produce a "Short summary: " heading with no body.
  const fields = [
    { label: 'Short summary', value: summary.shortSummary || '' },
    { label: 'Overview', value: summary.overview || '' },
    { label: 'Action items', value: summary.actionItems || '' },
    { label: 'Topics discussed', value: (summary.topicsDiscussed || []).join('\n') },
    { label: 'Outline', value: summary.outline || '' },
  ];

  let rendered = 0;
  for (const f of fields) {
    if (!f.value || f.value.trim() === '') continue;
    rendered++;
    const card = document.createElement('article');
    card.className = 'meeting-detail__summary-card';
    const heading = document.createElement('h3');
    heading.className = 'meeting-detail__summary-card-label';
    heading.textContent = f.label;
    const body = document.createElement('p');
    body.className = 'meeting-detail__summary-card-body';
    body.textContent = f.value;
    const action = document.createElement('button');
    action.type = 'button';
    action.className = 'meeting-detail__summary-use';
    action.textContent = 'Use in note';
    action.setAttribute('aria-label',
      'Stage this ' + f.label + ' into the contractor profile composer (max 200 characters)');
    action.onclick = () => stageSummaryText(f.value, contractorId);
    card.appendChild(heading);
    card.appendChild(body);
    card.appendChild(action);
    listEl.appendChild(card);
  }

  if (rendered === 0) {
    const empty = document.createElement('p');
    empty.className = 'meeting-detail__summary-empty';
    empty.textContent = 'Fireflies returned no summary fields for this meeting.';
    listEl.appendChild(empty);
  }
  listEl.hidden = false;
  nudgeEl.hidden = false;
}

// stageSummaryText reuses the same staging path as the Stage 3
// transcript "Use in note": cap at 200 chars, stash
// {text, contractorId} in sessionStorage, navigate back to the
// dashboard. The composer pickup on the contractor profile
// reads sessionStorage on load and pre-populates the textarea
// with the locked nudge "Review and rewrite in your own words
// before saving."
function stageSummaryText(text, contractorId) {
  // Delegate to the existing stageTranscriptText: the staging
  // contract is identical for transcript spans and summary
  // items (M3.4.1 §7e binding). One implementation, two
  // call sites.
  stageTranscriptText(text, contractorId);
}

// --- M3.4.1 Stage 4: lead-prep panel ----------------------------
//
// Lead-triggered ONLY. The "Generate lead prep" button is the
// audit + LLM-call trigger; there is no auto-generate. On page
// load we GET the read endpoint — if a non-expired review
// exists, render it (the latest one wins). If 404, leave the
// Generate button in its default state.
//
// Locked-label contract (M3.4.1 §5d.i, binding): the six section
// titles below are the ONLY labels rendered. No client-side
// remapping, no derived scoring labels, no summary roll-ups, no
// sentiment/risk/ranking surfaces. Adding a label here without
// matching the service-side LeadPrepLockedLabels is a Rule Zero
// violation; the tripwire test asserts the label list is
// EXACTLY these six in this order.
//
// API field → display label mapping (frozen):
//   clientSignals       → "Client signals"
//   winsToReinforce     → "Wins to reinforce"
//   followUpQuestions   → "Follow-up questions"
//   possibleFriction    → "Possible friction"
//   unansweredItems     → "Unanswered items"
//   next11Prompts       → "Next 1:1 prompts"
const LEAD_PREP_LOCKED_LABELS = [
  { field: 'clientSignals',     label: 'Client signals' },
  { field: 'winsToReinforce',   label: 'Wins to reinforce' },
  { field: 'followUpQuestions', label: 'Follow-up questions' },
  { field: 'possibleFriction',  label: 'Possible friction' },
  { field: 'unansweredItems',   label: 'Unanswered items' },
  { field: 'next11Prompts',     label: 'Next 1:1 prompts' },
];

function wireLeadPrepPanel(contractorId, meetingId) {
  const generateBtn = document.getElementById('meeting-detail-lead-prep-generate');
  if (!generateBtn || generateBtn._wired === meetingId) return;
  generateBtn._wired = meetingId;

  // Try to load an existing non-expired review on panel reveal.
  // 404 is expected (no prep generated yet) and silent; any other
  // error keeps the Generate button as the entry point.
  loadExistingLeadPrep(contractorId, meetingId);

  generateBtn.onclick = async () => {
    generateBtn.disabled = true;
    const errEl = document.getElementById('meeting-detail-lead-prep-error');
    errEl.hidden = true;
    errEl.textContent = '';
    // Start the elapsed-time clock + progress-hint scheduler.
    // The clock updates the button label every second so the lead
    // sees the generation is alive; the hints surface at 30s, 90s,
    // and 240s with progressively more "you can leave this page"
    // copy. Both cleared in the finally block so success, failure,
    // AND beforeunload all land in a clean state.
    const clock = startLeadPrepProgress(generateBtn);
    try {
      const resp = await api(
        'POST',
        `/api/contractors/${encodeURIComponent(contractorId)}/meetings/${encodeURIComponent(meetingId)}/lead-prep`,
      );
      renderLeadPrepPanel(resp || {}, contractorId);
      generateBtn.hidden = true;
    } catch (err) {
      console.error('lead-prep generation failed:', err);
      errEl.textContent = 'Couldn\'t generate lead prep right now. The audit log recorded the attempt.';
      errEl.hidden = false;
      generateBtn.disabled = false;
      generateBtn.textContent = 'Retry generation';
    } finally {
      stopLeadPrepProgress(clock);
    }
  };
}

// M3.4.1 follow-up: lead-prep generation progress controller.
// Returns a handle that callers pass back to stopLeadPrepProgress
// when the request resolves (success or failure). Tracks:
//
//   * elapsed seconds since click
//   * a 1Hz interval that updates the generate-button label to
//     "Generating lead prep… m:ss" with monospace digit shape
//   * three progress-hint thresholds (30s / 90s / 240s) that
//     update the always-rendered progress-hint paragraph below
//     the button — each threshold's copy describes a
//     progressively-more-patient expectation, ending with "if
//     you refresh later, any completed draft will load from the
//     saved review"
//   * a pagehide listener so the interval is cleared if the lead
//     navigates away mid-generation (no console-warning timer leak)
const LEAD_PREP_PROGRESS_HINT_30S =
  'Still working. Lead prep can take 1–3 minutes for longer transcripts.';
const LEAD_PREP_PROGRESS_HINT_90S =
  'Still working. You can leave this page and come back; the draft will appear here if generation completes.';
const LEAD_PREP_PROGRESS_HINT_240S =
  'Still working. If you refresh later, any completed draft will load from the saved review.';

function startLeadPrepProgress(generateBtn) {
  const hintEl = document.getElementById('meeting-detail-lead-prep-progress-hint');
  if (hintEl) {
    hintEl.textContent = '';
    hintEl.hidden = true;
  }
  generateBtn.classList.add('meeting-detail__lead-prep-generate--running');
  generateBtn.textContent = 'Generating lead prep… 0:00';

  const startedAt = Date.now();
  const tick = () => {
    const elapsed = Math.floor((Date.now() - startedAt) / 1000);
    const m = Math.floor(elapsed / 60);
    const s = elapsed % 60;
    const ss = s < 10 ? '0' + s : '' + s;
    generateBtn.textContent = 'Generating lead prep… ' + m + ':' + ss;
    if (hintEl) {
      let copy = '';
      if (elapsed >= 240) {
        copy = LEAD_PREP_PROGRESS_HINT_240S;
      } else if (elapsed >= 90) {
        copy = LEAD_PREP_PROGRESS_HINT_90S;
      } else if (elapsed >= 30) {
        copy = LEAD_PREP_PROGRESS_HINT_30S;
      }
      if (copy) {
        hintEl.textContent = copy;
        hintEl.hidden = false;
      }
    }
  };

  const intervalId = setInterval(tick, 1000);

  // pagehide is the canonical "tab is going away" event in
  // modern browsers (fires on close, navigation, AND bfcache
  // suspend). Pairs with clearInterval so we don't leave the
  // tick goroutine-equivalent running against a detached DOM.
  const handle = { intervalId, btn: generateBtn };
  const cleanup = () => stopLeadPrepProgress(handle);
  handle.cleanup = cleanup;
  window.addEventListener('pagehide', cleanup);
  return handle;
}

function stopLeadPrepProgress(handle) {
  if (!handle) return;
  if (handle.intervalId) {
    clearInterval(handle.intervalId);
    handle.intervalId = null;
  }
  if (handle.cleanup) {
    window.removeEventListener('pagehide', handle.cleanup);
    handle.cleanup = null;
  }
  const hintEl = document.getElementById('meeting-detail-lead-prep-progress-hint');
  if (hintEl) {
    hintEl.textContent = '';
    hintEl.hidden = true;
  }
  if (handle.btn) {
    handle.btn.classList.remove('meeting-detail__lead-prep-generate--running');
  }
}

async function loadExistingLeadPrep(contractorId, meetingId) {
  try {
    const resp = await api(
      'GET',
      `/api/contractors/${encodeURIComponent(contractorId)}/meetings/${encodeURIComponent(meetingId)}/lead-prep`,
    );
    if (resp && resp.id) {
      renderLeadPrepPanel(resp, contractorId);
      const generateBtn = document.getElementById('meeting-detail-lead-prep-generate');
      if (generateBtn) generateBtn.hidden = true;
    }
  } catch (err) {
    // 404 is the expected "no prep yet" case — silent. Any
    // other failure leaves the Generate button visible.
    if (err && err.status !== 404) {
      console.warn('lead-prep read failed:', err);
    }
  }
}

// renderLeadPrepPanel paints the six locked-label cards. Each
// item is a claim + evidence quotes (timestamped). Per-claim
// "Use in note" stages the claim text into the composer via
// the same path as transcript/summary staging.
//
// Forbidden surface: this function NEVER derives or computes
// any score / sentiment / risk / ranking / performance signal.
// The label list comes from LEAD_PREP_LOCKED_LABELS (frozen);
// the static-file tripwire test asserts the constant is
// EXACTLY the six service-layer labels.
function renderLeadPrepPanel(review, contractorId) {
  const listEl = document.getElementById('meeting-detail-lead-prep-list');
  const nudgeEl = document.getElementById('meeting-detail-lead-prep-nudge');
  const provEl = document.getElementById('meeting-detail-lead-prep-provenance');
  const emptyThinEl = document.getElementById('meeting-detail-lead-prep-empty-thin');
  const emptyValidEl = document.getElementById('meeting-detail-lead-prep-empty-valid');
  if (!listEl) return;
  listEl.innerHTML = '';
  // Reset both empty states on every render so a re-paint after
  // retry doesn't leave a stale message visible.
  if (emptyThinEl) {
    emptyThinEl.hidden = true;
    emptyThinEl.textContent = '';
  }
  if (emptyValidEl) emptyValidEl.hidden = true;

  // Provenance footer: "Generated by <provider> · <model_id> ·
  // expires in N days". M3.4.1 §3 requires this rendered on every
  // visible review. The expiry value is derived client-side from
  // expiresAt; if the server's clock and the browser's clock
  // drift, the rendered count may be off by a day — acceptable.
  // The authoritative expiry is the SERVER's filter on the read
  // path (expires_at > NOW()), so this string is informational.
  if (provEl && review.provider && review.modelId) {
    const expiresIn = expiresInDaysText(review.expiresAt);
    provEl.textContent = 'Generated by ' + review.provider + ' · ' +
      review.modelId + ' · ' + expiresIn;
    provEl.hidden = false;
  }

  let totalRendered = 0;
  for (const spec of LEAD_PREP_LOCKED_LABELS) {
    const items = Array.isArray(review[spec.field]) ? review[spec.field] : [];
    if (items.length === 0) continue;
    totalRendered += items.length;
    const section = document.createElement('section');
    section.className = 'meeting-detail__lead-prep-category';
    const heading = document.createElement('h3');
    heading.className = 'meeting-detail__lead-prep-category-label';
    heading.textContent = spec.label;
    section.appendChild(heading);
    for (const item of items) {
      const card = document.createElement('article');
      card.className = 'meeting-detail__lead-prep-card';
      const claim = document.createElement('p');
      claim.className = 'meeting-detail__lead-prep-claim';
      claim.textContent = item.claim || '';
      card.appendChild(claim);
      const evList = document.createElement('ul');
      evList.className = 'meeting-detail__lead-prep-evidence';
      const evidence = Array.isArray(item.evidence) ? item.evidence : [];
      for (const ev of evidence) {
        const li = document.createElement('li');
        li.className = 'meeting-detail__lead-prep-evidence-item';
        const ts = document.createElement('span');
        ts.className = 'meeting-detail__lead-prep-evidence-ts';
        ts.textContent = formatTranscriptTimestamp(ev.startTimeSec) + ' · ';
        const quote = document.createElement('span');
        quote.className = 'meeting-detail__lead-prep-evidence-quote';
        quote.textContent = '"' + (ev.quote || '') + '"';
        li.appendChild(ts);
        li.appendChild(quote);
        // M3.4.2: per-evidence "Verify in transcript" button.
        // Click handler scrolls the matching sentence into view
        // (auto-loading the transcript panel first if needed) and
        // applies a temporary highlight. Lets the lead spot-check
        // every surfaced quote against the source transcript.
        // The server-side anchor verifier already rejected any
        // hallucinated quote BEFORE persistence, so every button
        // here should resolve to a real sentence — but the UX
        // is the defensive backstop that lets the lead trust the
        // panel even if the verifier ever regresses.
        const verifyBtn = document.createElement('button');
        verifyBtn.type = 'button';
        verifyBtn.className = 'meeting-detail__lead-prep-evidence-verify';
        verifyBtn.textContent = 'Verify in transcript';
        verifyBtn.setAttribute('data-start-time-sec', String(ev.startTimeSec || 0));
        verifyBtn.setAttribute('aria-label',
          'Open the transcript panel and scroll to the sentence at ' +
          formatTranscriptTimestamp(ev.startTimeSec) + ' to verify this evidence quote');
        verifyBtn.onclick = () => verifyEvidenceInTranscript(
          ev.startTimeSec || 0, contractorId, review.meetingId);
        li.appendChild(verifyBtn);
        evList.appendChild(li);
      }
      card.appendChild(evList);
      const action = document.createElement('button');
      action.type = 'button';
      action.className = 'meeting-detail__lead-prep-use';
      action.textContent = 'Use in note';
      action.setAttribute('aria-label',
        'Stage this claim into the contractor profile composer (max 200 characters)');
      action.onclick = () => stageTranscriptText(item.claim || '', contractorId);
      card.appendChild(action);
      section.appendChild(card);
    }
    listEl.appendChild(section);
  }

  if (totalRendered === 0) {
    // Two empty-state branches (M3.4.1 follow-up):
    //   * thin transcript — only when we KNOW the count and it's
    //     below the floor. Explains the model returned nothing
    //     because there wasn't enough transcript to anchor claims.
    //   * valid empty — model returned a well-formed artifact with
    //     six empty arrays. The row is persisted with the 7-day
    //     TTL so retrying in-window doesn't re-spend the LLM call.
    // If the transcript count is unknown (transcript panel not
    // yet loaded for this meeting), fall back to the valid-empty
    // branch — we don't guess at the thin path.
    const tCount = state.meetingDetailTranscriptCount;
    const isThin = typeof tCount === 'number' && tCount < LEAD_PREP_THIN_SENTENCE_FLOOR;
    if (isThin && emptyThinEl) {
      emptyThinEl.textContent = 'Not enough transcript to anchor a prep. ' +
        tCount + ' exchanges. Needs at least ' + LEAD_PREP_THIN_SENTENCE_FLOOR +
        ' to produce evidence-backed coaching prep.';
      emptyThinEl.hidden = false;
    } else if (emptyValidEl) {
      emptyValidEl.hidden = false;
    }
    listEl.hidden = true;
    // No items means no per-item "Use in note" affordances —
    // the staging nudge below the list belongs to those, so
    // hide it on the empty path. Showing it without anything
    // to stage would mislead.
    if (nudgeEl) nudgeEl.hidden = true;
    return;
  }
  listEl.hidden = false;
  if (nudgeEl) nudgeEl.hidden = false;
}

// M3.4.2: client-side companion to the server-side
// VerifyLeadPrepEvidenceAnchors. Same ±5s tolerance, used by the
// "Verify in transcript" button to locate a rendered transcript
// sentence whose data-start-time-sec is nearest the evidence
// timestamp.
const LEAD_PREP_VERIFY_WINDOW_SECONDS = 5.0;

// LEAD_PREP_VERIFY_HIGHLIGHT_MS controls how long the matched
// transcript sentence stays visually highlighted after a Verify
// click. Long enough to read; short enough that clicking another
// evidence doesn't pile up overlapping highlights.
const LEAD_PREP_VERIFY_HIGHLIGHT_MS = 3000;

// verifyEvidenceInTranscript scrolls the transcript panel to the
// sentence at (or nearest within ±5s of) the supplied startTimeSec
// and applies a temporary highlight class. If the transcript
// panel hasn't been loaded yet, fires the same loadBtn.click()
// path as the manual "Load transcript" affordance — one
// audit.transcript_fetches row lands, identical to what the lead
// would have triggered themselves. After the fetch resolves, the
// transcript list re-renders and we then scroll/highlight.
//
// Auto-load contract (M3.4.2 §2 Layer B1): the lead should not
// have to click "Load transcript" before clicking "Verify in
// transcript." Verification is the lead's primary affordance for
// trusting the panel; making them click two buttons would dampen
// adoption of the verification habit.
async function verifyEvidenceInTranscript(startTimeSec, contractorId, meetingId) {
  const transcriptSection = document.getElementById('meeting-detail-transcript-section');
  const transcriptList = document.getElementById('meeting-detail-transcript-list');
  if (!transcriptSection || !transcriptList) return;

  // If the transcript list is empty (never loaded for this
  // meeting), trigger the existing Load button and wait for the
  // list to populate. The Load button's onclick handler awaits
  // the fetch + calls renderTranscriptSentences; we wait on a
  // MutationObserver so we don't peek into its internals.
  const isLoaded = transcriptList.children.length > 0 && !transcriptList.hidden;
  if (!isLoaded) {
    const loadBtn = document.getElementById('meeting-detail-transcript-load');
    if (loadBtn && !loadBtn.hidden) {
      // Trigger the same path the lead would have. The handler
      // is async; await its completion by observing the list.
      const ready = new Promise((resolve) => {
        const obs = new MutationObserver(() => {
          if (transcriptList.children.length > 0) {
            obs.disconnect();
            resolve();
          }
        });
        obs.observe(transcriptList, {childList: true});
        // Safety timeout — if the fetch errors out, the
        // transcript panel's error paragraph will surface
        // separately and we just give up on this click.
        setTimeout(() => { obs.disconnect(); resolve(); }, 30000);
      });
      loadBtn.click();
      await ready;
    } else {
      // Load button hidden but list empty — either auto-load
      // succeeded with zero sentences (no transcript available)
      // or we're in a misconfigured state. No verifiable target;
      // bail without erroring.
      console.warn('verifyEvidence: transcript list empty and Load button not available');
      return;
    }
  }

  // Find the rendered sentence whose data-start-time-sec is
  // nearest the evidence's startTimeSec, within the ±5s window.
  // Walk the list once; the small number of sentences (typically
  // 50-2000) makes a linear scan trivially fast.
  let best = null;
  let bestDelta = Number.POSITIVE_INFINITY;
  for (const node of transcriptList.children) {
    const attr = node.getAttribute && node.getAttribute('data-start-time-sec');
    if (attr == null) continue;
    const t = parseFloat(attr);
    if (!isFinite(t)) continue;
    const delta = Math.abs(t - startTimeSec);
    if (delta > LEAD_PREP_VERIFY_WINDOW_SECONDS) continue;
    if (delta < bestDelta) {
      best = node;
      bestDelta = delta;
    }
  }
  if (!best) {
    // Structurally shouldn't happen: the server-side verifier
    // already rejected any evidence whose timestamp didn't
    // anchor. This branch exists for defence-in-depth.
    console.warn('verifyEvidence: no transcript sentence found within ±' +
      LEAD_PREP_VERIFY_WINDOW_SECONDS + 's of', startTimeSec);
    return;
  }
  // Make sure the transcript section is visible (no-op if
  // already), then scroll the matched sentence into the middle
  // of the viewport and apply the highlight class.
  transcriptSection.hidden = false;
  best.scrollIntoView({behavior: 'smooth', block: 'center'});
  // Clear any pending fade timers on other sentences so we
  // don't end up with multiple stale highlights.
  for (const node of transcriptList.querySelectorAll(
    '.meeting-detail__transcript-sentence--verified')) {
    node.classList.remove('meeting-detail__transcript-sentence--verified');
  }
  best.classList.add('meeting-detail__transcript-sentence--verified');
  setTimeout(() => {
    best.classList.remove('meeting-detail__transcript-sentence--verified');
  }, LEAD_PREP_VERIFY_HIGHLIGHT_MS);
  // contractorId + meetingId are accepted for future-proofing
  // (e.g. a B2 audited deep-link variant might need them) but
  // unused in v1; reference them so a linter doesn't flag the
  // parameters as dead.
  void contractorId; void meetingId;
}

// expiresInDaysText returns "expires in N days" / "expires today"
// / "expires in <1 day". The server filters expired rows on
// read, so any rendered review has expiresAt in the future.
function expiresInDaysText(expiresAt) {
  if (!expiresAt) return 'expires soon';
  const exp = new Date(expiresAt);
  const now = new Date();
  if (isNaN(exp.getTime())) return 'expires soon';
  const msPerDay = 24 * 60 * 60 * 1000;
  const diffDays = Math.floor((exp.getTime() - now.getTime()) / msPerDay);
  if (diffDays < 1) return 'expires today';
  if (diffDays === 1) return 'expires in 1 day';
  return 'expires in ' + diffDays + ' days';
}

async function init() {
  // Static handlers — these refer to elements that always exist in
  // the DOM regardless of which view is currently visible.
  $('#actor-switch-btn').addEventListener('click', openActorModal);
  $('#logout-btn').addEventListener('click', logout);
  $('#actor-submit').addEventListener('click', submitActor);
  $('#signin-dev-btn').addEventListener('click', openActorModal);
  $$('[data-close-actor-modal]').forEach(b => b.addEventListener('click', closeActorModal));
  $$('[data-close-modal]').forEach(b => b.addEventListener('click', closeRedactionModal));
  $$('[data-close-source-modal]').forEach(b => b.addEventListener('click', closeSourceModal));
  $$('[data-close-source-detail]').forEach(b => b.addEventListener('click', closeSourceDetail));
  $('#source-submit').addEventListener('click', submitSource);
  $('#source-detail-redact-btn').addEventListener('click', submitSourceRedact);
  document.querySelectorAll('input[name=source-kind]').forEach(r =>
    r.addEventListener('change', updateSourceModalKind));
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

  // Queue handlers (policy_owner). Wired unconditionally — the
  // queue view itself stays hidden unless the actor has the role.
  $('#queue-detail-close').addEventListener('click', closeQueueDetail);
  $('#queue-approve').addEventListener('click', approveCurrent);
  $('#queue-reject').addEventListener('click', rejectCurrent);
  $('#queue-tab-pending').addEventListener('click', () => setQueueTab('pending'));
  $('#queue-tab-resolved').addEventListener('click', () => setQueueTab('resolved'));
  $('#queue-tab-pending').addEventListener('keydown', onQueueTabKeydown);
  $('#queue-tab-resolved').addEventListener('keydown', onQueueTabKeydown);

  // Pulse (M3.2a) — modal open / close / submit + template
  // selector flips the event-fields visibility.
  $('#pulse-send-btn').addEventListener('click', openPulseSendModal);
  $$('[data-close-pulse-send]').forEach(b => b.addEventListener('click', closePulseSendModal));
  $('#pulse-send-submit').addEventListener('click', submitPulseSend);
  $('#pulse-send-template').addEventListener('change', updatePulseSendEventFieldsVisibility);

  // Review summary strip (M3.3). Click-to-scroll to the relevant
  // section. Pure UI navigation; no data fetch, no API call.
  const scrollChip = (chipId, targetId) => {
    const chip = document.getElementById(chipId);
    if (!chip) return;
    chip.addEventListener('click', () => {
      const target = document.getElementById(targetId);
      if (target && typeof target.scrollIntoView === 'function') {
        target.scrollIntoView({ behavior: 'smooth', block: 'start' });
      }
    });
  };
  scrollChip('review-summary-meetings', 'meetings');
  scrollChip('review-summary-pulses', 'pulse');
  scrollChip('review-summary-pending', 'timeline');
  scrollChip('review-summary-tombstones', 'timeline');

  // Meeting intelligence pagination. The API still returns the
  // full RLS-scoped list; this control keeps the profile readable
  // by revealing Fireflies meetings five at a time.
  $('#meetings-load-more').addEventListener('click', () => {
    state.meetingsVisibleCount = Math.min(
      (state.meetingsVisibleCount || MEETINGS_PAGE_SIZE) + MEETINGS_PAGE_SIZE,
      (state.meetings || []).length,
    );
    renderMeetings();
  });

  // Auth info has to load before we hit /api/me — the latter may
  // attach the dev header, and the sign-in view's affordances depend
  // on the flags either way.
  await loadAuthInfo();

  // If dev auth is disabled but localStorage still has a stale dev
  // actor UUID from a prior local session, drop it now to keep the
  // request surface tidy.
  if (!authInfo.devAuthEnabled && getActorId()) {
    setActorId('');
  }

  const ok = await loadActor();
  if (!ok) {
    renderSignInView();
    return;
  }

  // M3.4.1 — URL routing. If the path matches the meeting detail
  // shape, render that view directly; otherwise default to the
  // role-based view. The detail view does not depend on
  // contractor / timeline state, so it can render without going
  // through routeByRole's dashboard bootstrap.
  const detailParams = meetingDetailRouteParams(window.location.pathname);
  if (detailParams) {
    await renderMeetingDetailView(detailParams);
    return;
  }
  // M4.3 commit C — Clients tab route. Matches /dashboard/clients,
  // /dashboard/clients/{id}, /dashboard/clients/{id}/events/{eid}.
  // Lead-only AND M4_CLIENTS_ENABLED-only (the renderer checks the
  // flag via the API gate; routes return 404 when the flag is off).
  const clientsParams = clientsRouteParams(window.location.pathname);
  if (clientsParams) {
    await renderClientsView(clientsParams);
    return;
  }
  // M4.3 commit E — Contractor Clients tab route. Matches
  // /dashboard/client-events and /dashboard/client-events/{eid}.
  // Contractor-only; the server's role gate returns 404 to leads.
  const contractorParams = contractorClientsRouteParams(window.location.pathname);
  if (contractorParams) {
    await renderContractorClientsTab(contractorParams);
    return;
  }
  // M4.2 slice D — Profile editor route. Matches
  // /dashboard/profile. Subject-authored; the server's
  // editable=true flag gates form interactivity.
  if (PROFILE_EDITOR_PATH_RE.test(window.location.pathname)) {
    await renderProfileEditorView();
    return;
  }
  // M4.2 slice E — Lead read-only bio view. Matches
  // /dashboard/contractors/{contractorId}/profile. The
  // server's GET /api/people/{personId}/profile is the
  // boundary: cross-stewardship reads return 404, audit
  // row pair lands per A8.
  const leadBioParams = leadBioRouteParams(window.location.pathname);
  if (leadBioParams) {
    await renderLeadBioView(leadBioParams);
    return;
  }
  // M4.1 slice C — Team / Pod page. Matches /dashboard/team
  // for both lead and contractor; the server's /api/team
  // resolver picks the actor's own team. No explicit-team
  // route on the URL in slice C — that surface (an explicit
  // teamId in the path) only matters for cross-team-probe
  // tripwires, which the server's /api/teams/{teamId} handler
  // owns.
  if (TEAM_PATH_RE.test(window.location.pathname)) {
    await renderTeamView();
    return;
  }
  await routeByRole();
}

// ============================================================
// M4.3 commit C — Lead Clients tab
// ============================================================
//
// All-or-nothing surface gated by the M4_CLIENTS_ENABLED feature
// flag. The route renderer (renderClientsView) probes the API
// before painting anything; if GET /api/clients returns 404 the
// view degrades to a "feature not enabled" page rather than a
// broken-empty render. This keeps the dark-by-default contract
// from A1 honest at the client layer too.
//
// Money is always in cents on the wire. The form preview
// (clientsFormatMoneyCents) is the only client-side
// recomputation per A6 binding; on submit we don't trust the
// preview — the response carries the server-side total and the
// rendered detail uses that value.

const CLIENTS_LIST_PATH_RE  = /^\/dashboard\/clients\/?$/;
const CLIENT_DETAIL_PATH_RE = /^\/dashboard\/clients\/([0-9a-fA-F-]{36})\/?$/;
const EVENT_DETAIL_PATH_RE  = /^\/dashboard\/clients\/([0-9a-fA-F-]{36})\/events\/([0-9a-fA-F-]{36})\/?$/;

function clientsRouteParams(pathname) {
  if (CLIENTS_LIST_PATH_RE.test(pathname)) {
    return {kind: 'list'};
  }
  const ev = EVENT_DETAIL_PATH_RE.exec(pathname);
  if (ev) {
    return {kind: 'event', clientId: ev[1], eventId: ev[2]};
  }
  const cli = CLIENT_DETAIL_PATH_RE.exec(pathname);
  if (cli) {
    return {kind: 'client', clientId: cli[1]};
  }
  return null;
}

// State for the Clients tab. Kept on the global state object
// so refreshes within the tab don't lose draft form input.
state.clientsTab = {
  list: null,
  currentClient: null,
  currentEvent: null,
};

// clientsFormatMoneyCents takes an integer cents value and
// returns a USD-formatted string (e.g. 156000 -> "$1,560.00").
// Used only for display; never for persistence. The server is
// authoritative for the original total per A6.
function clientsFormatMoneyCents(cents) {
  const dollars = Math.floor(cents / 100);
  const rem = Math.abs(cents % 100);
  const sign = cents < 0 ? '-' : '';
  const dollarsAbs = Math.abs(dollars);
  const dollarStr = dollarsAbs.toString().replace(/\B(?=(\d{3})+(?!\d))/g, ',');
  const remStr = rem < 10 ? '0' + rem : '' + rem;
  return sign + '$' + dollarStr + '.' + remStr;
}

// clientsPlanLabel maps a plan_type enum value to its display
// label per A11 binding. The exact strings are pinned by the
// static-file tripwire in commit G.
function clientsPlanLabel(plan) {
  if (plan === 'concierge_plus') return 'Concierge Plus';
  if (plan === 'concierge') return 'Concierge';
  return plan || '';
}

// clientsOfferStatusPillClass maps an offer status to its CSS
// pill class. Status names mirror the SQL enum.
function clientsOfferStatusPillClass(status) {
  switch (status) {
    case 'accepted':  return 'clients-pill clients-pill--accepted';
    case 'sent':      return 'clients-pill clients-pill--sent';
    case 'declined':  return 'clients-pill clients-pill--declined';
    case 'withdrawn': return 'clients-pill clients-pill--withdrawn';
    default:          return 'clients-pill clients-pill--draft';
  }
}

// renderClientsView is the top-level entry for the Clients tab.
// Hides every other view, then dispatches to the per-pane
// renderer based on the route params.
async function renderClientsView(params) {
  // Hide every other top-level view.
  const signin = $('#signin-view');
  const layout = $('#layout');
  const queue = $('#queue-view');
  const meetingDetail = $('#meeting-detail-view');
  const clientsView = $('#clients-view');
  if (signin) signin.hidden = true;
  if (layout) layout.hidden = true;
  if (queue) queue.hidden = true;
  if (meetingDetail) meetingDetail.hidden = true;
  if (!clientsView) return;
  clientsView.hidden = false;

  $('#clients-view-loading').hidden = false;
  $('#clients-view-notfound').hidden = true;
  // Hide all three panes by default; the per-route renderer
  // unhides the right one.
  $('#clients-list-pane').hidden = true;
  $('#client-detail-pane').hidden = true;
  $('#event-detail-pane').hidden = true;

  // Probe the API to confirm the flag is on. A 404 means the
  // M4_CLIENTS_ENABLED env var is off; we degrade gracefully.
  try {
    if (params.kind === 'list') {
      await renderClientsListPane();
    } else if (params.kind === 'client') {
      await renderClientDetailPane(params.clientId);
    } else if (params.kind === 'event') {
      await renderEventDetailPane(params.clientId, params.eventId);
    }
  } catch (err) {
    if (err && err.status === 404) {
      $('#clients-view-loading').hidden = true;
      $('#clients-view-notfound').hidden = false;
      return;
    }
    console.error('renderClientsView failed:', err);
    $('#clients-view-loading').hidden = true;
    $('#clients-view-notfound').hidden = false;
    return;
  }
  $('#clients-view-loading').hidden = true;
}

async function renderClientsListPane() {
  const pane = $('#clients-list-pane');
  pane.hidden = false;
  const resp = await api('GET', '/api/clients');
  const items = (resp && resp.clients) || [];
  state.clientsTab.list = items;

  // Aggregate header copy: "N clients · M live events · D drafts · A awaiting acceptance"
  let liveEvents = 0, drafts = 0, awaiting = 0;
  for (const item of items) {
    liveEvents += item.eventCount || 0;
    if (item.latestOffer) {
      if (item.latestOffer.status === 'draft') drafts++;
      else if (item.latestOffer.status === 'sent') awaiting++;
    }
  }
  $('#clients-list-meta').textContent =
    `${items.length} client${items.length === 1 ? '' : 's'} · ${liveEvents} event${liveEvents === 1 ? '' : 's'} · ${drafts} draft${drafts === 1 ? '' : 's'} · ${awaiting} awaiting acceptance`;

  const rowsEl = $('#clients-list-rows');
  rowsEl.innerHTML = '';
  if (items.length === 0) {
    $('#clients-list-empty').hidden = false;
  } else {
    $('#clients-list-empty').hidden = true;
    for (const item of items) {
      rowsEl.appendChild(renderClientListRow(item));
    }
  }
  // Wire the "+ New client" button + form once. _wired guard
  // avoids re-binding on route re-entry.
  wireNewClientForm();
}

function renderClientListRow(item) {
  // M2.6 hardening: no JS-constructed anchor elements; the
  // server tripwire forbids the literal pattern in app.js.
  // Row is a clickable div with role=link; navigation happens
  // via location.href on click. Internal path only.
  const row = document.createElement('div');
  row.className = 'clients-list__row';
  row.setAttribute('role', 'link');
  row.setAttribute('tabindex', '0');
  const dest = '/dashboard/clients/' + item.org.id;
  row.onclick = () => { window.location.href = dest; };
  row.onkeydown = (e) => {
    if (e.key === 'Enter' || e.key === ' ') { window.location.href = dest; }
  };
  // Top-left: name + contact + event count
  const head = document.createElement('div');
  head.className = 'clients-list__row-head';
  const title = document.createElement('div');
  title.className = 'clients-list__row-title';
  title.textContent = item.org.name;
  head.appendChild(title);
  const sub = document.createElement('div');
  sub.className = 'clients-list__row-sub';
  const subBits = [];
  if (item.primaryContact) {
    subBits.push(item.primaryContact.name +
      (item.primaryContact.title ? ' · ' + item.primaryContact.title : ''));
  } else {
    subBits.push('No contacts yet');
  }
  subBits.push((item.eventCount || 0) + ' event' + (item.eventCount === 1 ? '' : 's'));
  sub.textContent = subBits.join(' · ');
  head.appendChild(sub);
  row.appendChild(head);

  // Right column: status pill + plan pill + total
  const right = document.createElement('div');
  right.className = 'clients-list__row-right';
  if (item.latestOffer) {
    const statusPill = document.createElement('span');
    statusPill.className = clientsOfferStatusPillClass(item.latestOffer.status);
    statusPill.textContent = item.latestOffer.status.replace('_', ' ');
    right.appendChild(statusPill);
    const planPill = document.createElement('span');
    planPill.className = item.latestOffer.planType === 'concierge_plus'
      ? 'clients-pill clients-pill--plus'
      : 'clients-pill clients-pill--base';
    planPill.textContent = clientsPlanLabel(item.latestOffer.planType);
    right.appendChild(planPill);
    const money = document.createElement('span');
    money.className = 'clients-list__row-money';
    money.textContent = clientsFormatMoneyCents(item.latestOffer.originalTotalCents);
    right.appendChild(money);
  } else {
    const pill = document.createElement('span');
    pill.className = 'clients-pill clients-pill--draft';
    pill.textContent = 'no offer';
    right.appendChild(pill);
  }
  row.appendChild(right);
  return row;
}

function wireNewClientForm() {
  const btn = $('#clients-new-btn');
  const form = $('#clients-new-form');
  const cancel = $('#clients-new-cancel');
  const submit = $('#clients-new-submit');
  if (btn._m4Wired) return;
  btn._m4Wired = true;
  btn.addEventListener('click', () => {
    form.hidden = false;
    btn.disabled = true;
    $('#clients-new-name').focus();
  });
  cancel.addEventListener('click', () => {
    form.hidden = true;
    btn.disabled = false;
    $('#clients-new-error').hidden = true;
  });
  submit.addEventListener('click', async () => {
    submit.disabled = true;
    $('#clients-new-error').hidden = true;
    try {
      const body = {
        name: $('#clients-new-name').value.trim(),
        primaryContactName: $('#clients-new-contact-name').value.trim(),
        primaryContactTitle: $('#clients-new-contact-title').value.trim(),
        primaryContactEmail: $('#clients-new-contact-email').value.trim(),
      };
      const resp = await api('POST', '/api/clients', body);
      // Navigate to the new client's detail page.
      window.location.href = '/dashboard/clients/' + resp.orgId;
    } catch (err) {
      const msg = (err && err.message) || 'Failed to create client.';
      $('#clients-new-error').textContent = msg;
      $('#clients-new-error').hidden = false;
      submit.disabled = false;
    }
  });
}

async function renderClientDetailPane(clientId) {
  const pane = $('#client-detail-pane');
  pane.hidden = false;
  const detail = await api('GET', '/api/clients/' + encodeURIComponent(clientId));
  state.clientsTab.currentClient = detail;
  $('#client-detail-crumb').textContent = detail.org.name;
  $('#client-detail-name').textContent = detail.org.name;
  const eventCount = (detail.events || []).length;
  $('#client-detail-meta').textContent =
    eventCount + ' event' + (eventCount === 1 ? '' : 's') + ' · added ' +
    new Date(detail.org.createdAt).toLocaleDateString();

  // Contacts list
  const cl = $('#client-detail-contacts-list');
  cl.innerHTML = '';
  for (const c of (detail.contacts || [])) {
    const li = document.createElement('li');
    li.className = 'client-detail__contact';
    const name = document.createElement('span');
    name.className = 'client-detail__contact-name';
    name.textContent = c.name;
    li.appendChild(name);
    if (c.title) {
      const title = document.createElement('span');
      title.className = 'client-detail__contact-title';
      title.textContent = ' · ' + c.title;
      li.appendChild(title);
    }
    if (c.isPrimary) {
      const pill = document.createElement('span');
      pill.className = 'clients-pill clients-pill--base';
      pill.textContent = 'primary';
      li.appendChild(pill);
    }
    cl.appendChild(li);
  }

  // Events list
  const el = $('#client-detail-events-list');
  el.innerHTML = '';
  if ((detail.events || []).length === 0) {
    $('#client-detail-events-empty').hidden = false;
  } else {
    $('#client-detail-events-empty').hidden = true;
    for (const ev of detail.events) {
      el.appendChild(renderClientEventRow(clientId, ev));
    }
  }
  // Wire new-event form
  wireNewEventForm(clientId);
}

function renderClientEventRow(clientId, ev) {
  // Same hardening as renderClientListRow — no DOM-constructed
  // anchors.
  const row = document.createElement('div');
  row.className = 'clients-list__row';
  row.setAttribute('role', 'link');
  row.setAttribute('tabindex', '0');
  const dest = '/dashboard/clients/' + clientId + '/events/' + ev.event.id;
  row.onclick = () => { window.location.href = dest; };
  row.onkeydown = (e) => {
    if (e.key === 'Enter' || e.key === ' ') { window.location.href = dest; }
  };
  const head = document.createElement('div');
  head.className = 'clients-list__row-head';
  const title = document.createElement('div');
  title.className = 'clients-list__row-title';
  title.textContent = ev.event.name;
  head.appendChild(title);
  const sub = document.createElement('div');
  sub.className = 'clients-list__row-sub';
  sub.textContent = ev.event.timingText + ' · ' + ev.event.status;
  head.appendChild(sub);
  row.appendChild(head);

  const right = document.createElement('div');
  right.className = 'clients-list__row-right';
  if (ev.latestOffer) {
    const statusPill = document.createElement('span');
    statusPill.className = clientsOfferStatusPillClass(ev.latestOffer.status);
    statusPill.textContent = ev.latestOffer.status.replace('_', ' ');
    right.appendChild(statusPill);
    const planPill = document.createElement('span');
    planPill.className = ev.latestOffer.planType === 'concierge_plus'
      ? 'clients-pill clients-pill--plus'
      : 'clients-pill clients-pill--base';
    planPill.textContent = clientsPlanLabel(ev.latestOffer.planType);
    right.appendChild(planPill);
    const money = document.createElement('span');
    money.className = 'clients-list__row-money';
    money.textContent = clientsFormatMoneyCents(ev.latestOffer.originalTotalCents);
    right.appendChild(money);
  } else {
    const pill = document.createElement('span');
    pill.className = 'clients-pill clients-pill--draft';
    pill.textContent = 'no offer';
    right.appendChild(pill);
  }
  row.appendChild(right);
  return row;
}

function wireNewEventForm(clientId) {
  const btn = $('#client-detail-new-event-btn');
  const form = $('#client-new-event-form');
  const cancel = $('#client-new-event-cancel');
  const submit = $('#client-new-event-submit');
  if (btn._m4Wired === clientId) return;
  btn._m4Wired = clientId;
  btn.onclick = () => {
    form.hidden = false;
    btn.disabled = true;
    $('#client-new-event-name').focus();
  };
  cancel.onclick = () => {
    form.hidden = true;
    btn.disabled = false;
    $('#client-new-event-error').hidden = true;
  };
  submit.onclick = async () => {
    submit.disabled = true;
    $('#client-new-event-error').hidden = true;
    try {
      const body = {
        name: $('#client-new-event-name').value.trim(),
        timingText: $('#client-new-event-timing').value.trim(),
      };
      const resp = await api('POST', '/api/clients/' + encodeURIComponent(clientId) + '/events', body);
      window.location.href = '/dashboard/clients/' + clientId + '/events/' + resp.eventId;
    } catch (err) {
      $('#client-new-event-error').textContent = (err && err.message) || 'Failed to create event.';
      $('#client-new-event-error').hidden = false;
      submit.disabled = false;
    }
  };
}

async function renderEventDetailPane(clientId, eventId) {
  const pane = $('#event-detail-pane');
  pane.hidden = false;
  const detail = await api('GET', '/api/events/' + encodeURIComponent(eventId));
  state.clientsTab.currentEvent = detail;

  $('#event-detail-client-link').textContent = detail.client.name;
  $('#event-detail-client-link').href = '/dashboard/clients/' + detail.client.id;
  $('#event-detail-name').textContent = detail.event.name;
  $('#event-detail-meta').textContent =
    'Timing: ' + detail.event.timingText + ' · Status: ' + detail.event.status;

  // Offers list
  const ol = $('#event-detail-offers-list');
  ol.innerHTML = '';
  const offers = detail.offers || [];
  if (offers.length === 0) {
    $('#event-detail-offers-empty').hidden = false;
  } else {
    $('#event-detail-offers-empty').hidden = true;
    for (const o of offers) {
      ol.appendChild(renderOfferCard(o));
    }
  }
  // Wire the compose-offer form with the current event's contacts.
  wireComposeOfferForm(clientId, eventId, detail);

  // M4.3 commit E — assignments list + Assign-contractor form.
  await renderEventAssignments(eventId, detail);

  // M4.3 commit F — invoice helper + ledger.
  renderInvoiceHelperCard('#event-detail-invoice', detail.invoice);
  renderEventLedger(eventId, detail);
}

// renderInvoiceHelperCard is the shared helper for the lead +
// contractor invoice-helper strip. Drives off the wire shape
// returned by /api/events/{id} and /api/me/client-events/{id}.
// All values are server-computed; the client does not recompute
// the projected total (A6 binding).
function renderInvoiceHelperCard(rootSel, invoice) {
  const root = $(rootSel);
  if (!root || !invoice) return;
  // Source banner — discriminates "based on latest recorded
  // change" vs "based on original estimate".
  const srcEl = root.querySelector('.event-detail__invoice-source') ||
                $(rootSel + '-source') ||
                $('#event-detail-invoice-source');
  if (srcEl) {
    if (invoice.currentHeadcountSource === 'ledger') {
      srcEl.textContent = 'Headcount from latest ledger entry: ' + invoice.currentHeadcountValue + ' people';
    } else {
      srcEl.textContent = 'Headcount from original offer estimate: ' + invoice.currentHeadcountValue + ' people';
    }
  }
  // Tiles
  setTileText(root, 'original', invoice.originalTotalCents);
  setTileText(root, 'projected', invoice.projectedTotalCents);
  // Delta gets a signed prefix so $0 doesn't render bare.
  const deltaEl = root.querySelector('[id$="-delta"]');
  if (deltaEl) {
    const d = invoice.signedDeltaCents || 0;
    const prefix = d > 0 ? '+' : (d < 0 ? '-' : '±');
    deltaEl.textContent = prefix + clientsFormatMoneyCents(Math.abs(d));
  }
}

function setTileText(root, suffix, cents) {
  const el = root.querySelector('[id$="-' + suffix + '"]');
  if (el) el.textContent = clientsFormatMoneyCents(cents || 0);
}

// renderEventLedger lists the lead's existing ledger entries
// for the event + wires the append form. The form fields
// (Field / New value / Reason) submit via POST /api/events/{id}/ledger;
// on 201 the response includes the freshly-appended entry and
// the post-state invoice helper so we can repaint both
// sections off the same payload without a second GET.
function renderEventLedger(eventId, detail) {
  const list = $('#event-detail-ledger-list');
  const empty = $('#event-detail-ledger-empty');
  if (!list || !empty) return;
  list.innerHTML = '';
  const entries = (detail && detail.ledgerEntries) || [];
  if (entries.length === 0) {
    empty.hidden = false;
  } else {
    empty.hidden = true;
    for (const e of entries) {
      list.appendChild(renderLedgerRow(e));
    }
  }
  // Wire the append button. Pin via dataset so re-renders of
  // the parent pane don't double-bind.
  const btn = $('#event-detail-ledger-append-btn');
  if (btn && btn._fMappedTo !== eventId) {
    btn.addEventListener('click', () => appendLedgerEntryAction(eventId));
    btn._fMappedTo = eventId;
  }
}

function renderLedgerRow(e) {
  const li = document.createElement('li');
  li.className = 'event-detail__ledger-row';
  li.dataset.ledgerEntry = e.id;
  // "field: old → new" header
  const header = document.createElement('strong');
  const fieldLabel = ledgerFieldLabel(e.field);
  if (e.oldValue) {
    header.textContent = fieldLabel + ': ' + e.oldValue + ' → ' + e.newValue;
  } else {
    header.textContent = fieldLabel + ': ' + e.newValue;
  }
  li.appendChild(header);
  // Optional reason on its own line.
  if (e.reason) {
    const r = document.createElement('div');
    r.className = 'event-detail__ledger-row-reason';
    r.textContent = e.reason;
    li.appendChild(r);
  }
  // Audit trail: who + when.
  const meta = document.createElement('div');
  meta.className = 'event-detail__ledger-row-meta';
  const when = e.createdAt ? new Date(e.createdAt).toLocaleString() : '';
  meta.textContent = (e.authorName || 'unknown') + ' · ' + when;
  li.appendChild(meta);
  return li;
}

function ledgerFieldLabel(field) {
  switch (field) {
    case 'estimated_headcount':   return 'Estimated headcount';
    case 'actual_headcount':      return 'Actual headcount';
    case 'event_status':          return 'Event status';
    case 'event_timing_text':     return 'Event timing';
    case 'event_name':            return 'Event name';
    case 'plan_type':             return 'Plan type';
    case 'rate_per_person_cents': return 'Rate per person (cents)';
    case 'client_contact':        return 'Client contact';
    case 'notes':                 return 'Notes';
    case 'assignment':            return 'Assignment';
    default:                      return field;
  }
}

async function appendLedgerEntryAction(eventId) {
  const fieldSel = $('#event-detail-ledger-field');
  const valueIn = $('#event-detail-ledger-newvalue');
  const reasonIn = $('#event-detail-ledger-reason');
  const status = $('#event-detail-ledger-status');
  const btn = $('#event-detail-ledger-append-btn');
  if (!fieldSel || !valueIn || !status || !btn) return;
  const field = fieldSel.value;
  const newValue = valueIn.value.trim();
  const reason = reasonIn ? reasonIn.value.trim() : '';
  if (!newValue) {
    status.textContent = 'New value is required.';
    status.classList.add('event-detail__ledger-status--error');
    return;
  }
  btn.disabled = true;
  status.textContent = '';
  status.classList.remove('event-detail__ledger-status--error');
  try {
    await api('POST', '/api/events/' + encodeURIComponent(eventId) + '/ledger', {
      field, newValue, reason
    });
    // Reset inputs.
    valueIn.value = '';
    if (reasonIn) reasonIn.value = '';
    // Re-render the parent pane to pick up the new entry +
    // the post-state invoice helper from authoritative
    // server state (A6).
    const params = clientsRouteParams(location.pathname);
    if (params && params.clientId && params.eventId) {
      await renderEventDetailPane(params.clientId, params.eventId);
    }
  } catch (e) {
    btn.disabled = false;
    if (e.code === 'invalid_input') {
      status.textContent = e.message || 'Invalid ledger entry.';
    } else if (e.status === 404) {
      status.textContent = 'Cannot append: event not available or not modifiable.';
    } else {
      status.textContent = 'Could not append entry. Please try again.';
    }
    status.classList.add('event-detail__ledger-status--error');
  }
}

// renderEventAssignments paints the lead-side assignments
// section: the list of currently-assigned contractors plus the
// "Assign a contractor" dropdown sourced from /api/contractors.
// Called from renderEventDetailPane on every detail-pane render
// so the list stays current after a successful assignment POST.
async function renderEventAssignments(eventId, detail) {
  const list = $('#event-detail-assignments-list');
  const empty = $('#event-detail-assignments-empty');
  const select = $('#event-detail-assign-select');
  const btn = $('#event-detail-assign-btn');
  const statusEl = $('#event-detail-assign-status');
  if (!list || !empty || !select || !btn || !statusEl) return;
  // Reset status copy on every render so a stale "assigned"
  // message doesn't bleed across navigation.
  statusEl.textContent = '';
  statusEl.classList.remove('event-detail__assign-status--error');

  // Assignments list
  list.innerHTML = '';
  const assignments = (detail && detail.assignments) || [];
  if (assignments.length === 0) {
    empty.hidden = false;
  } else {
    empty.hidden = true;
    for (const a of assignments) {
      const li = document.createElement('li');
      li.className = 'event-detail__assignments-item';
      li.dataset.assignmentRow = '1';
      li.dataset.contractorId = a.contractorId;
      const name = document.createElement('strong');
      name.textContent = a.contractorName || a.contractorId;
      li.appendChild(name);
      if (a.roleLabel) {
        const role = document.createElement('span');
        role.className = 'event-detail__assignments-role';
        role.textContent = ' · ' + a.roleLabel;
        li.appendChild(role);
      }
      list.appendChild(li);
    }
  }

  // Populate the dropdown with the lead's active crew. We
  // exclude contractors who already have an active assignment
  // on this event so the lead can't double-assign by mistake.
  let crew;
  try {
    crew = await api('GET', '/api/contractors');
  } catch (e) {
    statusEl.textContent = 'Could not load contractor list.';
    statusEl.classList.add('event-detail__assign-status--error');
    return;
  }
  const active = (crew && crew.active) || [];
  const alreadyAssigned = new Set(assignments.map(a => a.contractorId));
  select.innerHTML = '';
  const placeholder = document.createElement('option');
  placeholder.value = '';
  placeholder.textContent = 'Select a contractor…';
  select.appendChild(placeholder);
  for (const c of active) {
    if (alreadyAssigned.has(c.id)) continue;
    const opt = document.createElement('option');
    opt.value = c.id;
    opt.textContent = c.displayName;
    select.appendChild(opt);
  }

  // Re-bind the assign button. We use _eMappedTo to avoid
  // double-binding when renderEventDetailPane re-runs.
  if (btn._eMappedTo !== eventId) {
    btn.addEventListener('click', () => assignContractorAction(eventId, select, btn, statusEl));
    btn._eMappedTo = eventId;
  }
}

// assignContractorAction posts to POST /api/events/{id}/assignments
// then re-renders the event-detail pane on success. 404 → "this
// contractor is no longer assignable" (collapses the cross-
// stewardship and cross-lead deny classes per A9).
async function assignContractorAction(eventId, select, btn, statusEl) {
  const contractorId = select.value;
  if (!contractorId) {
    statusEl.textContent = 'Pick a contractor first.';
    statusEl.classList.add('event-detail__assign-status--error');
    return;
  }
  btn.disabled = true;
  statusEl.textContent = '';
  statusEl.classList.remove('event-detail__assign-status--error');
  try {
    await api('POST', '/api/events/' + encodeURIComponent(eventId) + '/assignments', {
      contractorId
    });
    // Reload the event detail pane to surface the new
    // assignment row and refresh the eligible-contractor list.
    const params = clientsRouteParams(location.pathname);
    if (params && params.clientId && params.eventId) {
      await renderEventDetailPane(params.clientId, params.eventId);
    }
  } catch (e) {
    btn.disabled = false;
    if (e.status === 404) {
      statusEl.textContent = 'This contractor is not available to assign.';
    } else if (e.code === 'invalid_input') {
      statusEl.textContent = e.message || 'Invalid assignment request.';
    } else {
      statusEl.textContent = 'Could not assign contractor. Please try again.';
    }
    statusEl.classList.add('event-detail__assign-status--error');
  }
}

function renderOfferCard(o) {
  const card = document.createElement('article');
  card.className = 'event-detail__offer-card';
  const head = document.createElement('div');
  head.className = 'event-detail__offer-head';
  const plan = document.createElement('span');
  plan.className = o.planType === 'concierge_plus'
    ? 'clients-pill clients-pill--plus'
    : 'clients-pill clients-pill--base';
  plan.textContent = clientsPlanLabel(o.planType);
  head.appendChild(plan);
  const status = document.createElement('span');
  status.className = clientsOfferStatusPillClass(o.status);
  status.textContent = o.status.replace('_', ' ');
  head.appendChild(status);
  card.appendChild(head);

  const stats = document.createElement('div');
  stats.className = 'event-detail__offer-stats';
  stats.appendChild(renderOfferStat('Estimated headcount', String(o.estimatedHeadcount)));
  stats.appendChild(renderOfferStat('Rate · per person',
    clientsFormatMoneyCents(o.ratePerPersonCents)));
  stats.appendChild(renderOfferStat('Original total · server-side',
    clientsFormatMoneyCents(o.originalTotalCents)));
  card.appendChild(stats);

  const sub = document.createElement('p');
  sub.className = 'event-detail__offer-sub';
  sub.textContent = o.estimatedHeadcount + ' × ' +
    clientsFormatMoneyCents(o.ratePerPersonCents) + ' = ' +
    clientsFormatMoneyCents(o.originalTotalCents);
  card.appendChild(sub);

  if (o.notes) {
    const notes = document.createElement('p');
    notes.className = 'event-detail__offer-notes';
    notes.textContent = o.notes;
    card.appendChild(notes);
  }

  // M4.3 commit D — Send action surfaces only on draft offers.
  // The button transitions the offer to sent, which also freezes
  // the snapshot quartet (A4). Sent / accepted / declined /
  // withdrawn offers have no further lead-side action in the
  // current scope.
  if (o.status === 'draft') {
    const footer = document.createElement('div');
    footer.className = 'event-detail__offer-footer';
    const sendBtn = document.createElement('button');
    sendBtn.type = 'button';
    sendBtn.className = 'btn btn--primary event-detail__offer-send-btn';
    sendBtn.dataset.offerSendBtn = '1';
    sendBtn.dataset.offerId = o.id;
    sendBtn.textContent = 'Send offer';
    const status = document.createElement('span');
    status.className = 'event-detail__offer-send-status';
    status.dataset.offerSendStatus = o.id;
    sendBtn.addEventListener('click', () => sendOfferAction(o, sendBtn, status));
    footer.appendChild(sendBtn);
    footer.appendChild(status);
    card.appendChild(footer);
  }
  return card;
}

// sendOfferAction calls POST /api/events/{eventId}/offers/{offerId}/send,
// then re-renders the parent event detail pane on success so the
// status pill flips and the Send button disappears. On 409
// OFFER_FROZEN — which happens if a concurrent tab already sent
// the offer — surfaces the human-readable message inline next to
// the button rather than an alert dialog.
async function sendOfferAction(offer, btn, statusEl) {
  btn.disabled = true;
  statusEl.textContent = '';
  statusEl.classList.remove('event-detail__offer-send-status--error');
  try {
    await api('POST', '/api/events/' + encodeURIComponent(offer.eventId)
      + '/offers/' + encodeURIComponent(offer.id) + '/send');
    // Re-render from authoritative server state. The event-detail
    // GET returns the freshly-sent offer so the card rebuilds with
    // the sent pill, no Send button, and the sent_at timestamp.
    const params = clientsRouteParams(location.pathname);
    if (params && params.clientId && params.eventId) {
      await renderEventDetailPane(params.clientId, params.eventId);
    }
  } catch (e) {
    btn.disabled = false;
    if (e.code === 'OFFER_FROZEN') {
      statusEl.textContent = e.message || 'This offer has already been sent.';
    } else if (e.status === 404) {
      statusEl.textContent = 'Offer not available.';
    } else {
      statusEl.textContent = 'Could not send offer. Please try again.';
    }
    statusEl.classList.add('event-detail__offer-send-status--error');
  }
}

function renderOfferStat(label, value) {
  const stat = document.createElement('div');
  stat.className = 'event-detail__offer-stat';
  const lab = document.createElement('div');
  lab.className = 'event-detail__offer-stat-label';
  lab.textContent = label;
  const val = document.createElement('div');
  val.className = 'event-detail__offer-stat-value';
  val.textContent = value;
  stat.appendChild(lab);
  stat.appendChild(val);
  return stat;
}

function wireComposeOfferForm(clientId, eventId, detail) {
  const btn = $('#event-detail-compose-btn');
  const form = $('#event-compose-offer-form');
  const cancel = $('#event-compose-offer-cancel');
  const submit = $('#event-compose-offer-submit');
  if (btn._m4Wired === eventId) return;
  btn._m4Wired = eventId;

  // Populate the contact <select> with the parent client's primary
  // contact (commit C surface). If multiple contacts exist on the
  // client, the lead can pick — fetched from a client-detail load.
  // For commit C simplicity, we only offer the primary contact
  // returned in the event-detail response.
  const sel = $('#offer-contact-select');
  sel.innerHTML = '';
  if (detail.contact) {
    const opt = document.createElement('option');
    opt.value = detail.contact.id;
    opt.textContent = detail.contact.name + (detail.contact.title ? ' · ' + detail.contact.title : '');
    sel.appendChild(opt);
  } else {
    // No primary contact set; the lead must add one first. We
    // disable the compose button via the cancel path.
    const opt = document.createElement('option');
    opt.value = '';
    opt.textContent = '— no primary contact —';
    sel.appendChild(opt);
  }

  // Plan segmented control: clicking toggles is-on. Default is
  // Concierge Plus (matches the design mock).
  let currentPlan = 'concierge_plus';
  const planButtons = form.querySelectorAll('[data-plan]');
  planButtons.forEach((b) => {
    b.onclick = () => {
      planButtons.forEach((x) => x.classList.remove('is-on'));
      b.classList.add('is-on');
      currentPlan = b.getAttribute('data-plan');
      $('#offer-plan-help-concierge').hidden = currentPlan !== 'concierge';
      $('#offer-plan-help-plus').hidden = currentPlan !== 'concierge_plus';
    };
  });

  // Total preview — recomputes on every input change. Server is
  // authoritative; this is the typo-catcher per A6.
  function recomputeTotal() {
    const hc = parseInt($('#offer-headcount').value, 10) || 0;
    const dollars = parseFloat($('#offer-rate-dollars').value) || 0;
    const rateCents = Math.round(dollars * 100);
    const total = hc * rateCents;
    $('#offer-total-preview').textContent = clientsFormatMoneyCents(total) +
      ' · ' + hc + ' × ' + clientsFormatMoneyCents(rateCents);
  }
  $('#offer-headcount').oninput = recomputeTotal;
  $('#offer-rate-dollars').oninput = recomputeTotal;
  recomputeTotal();

  btn.onclick = () => {
    form.hidden = false;
    btn.disabled = true;
    $('#offer-headcount').focus();
  };
  cancel.onclick = () => {
    form.hidden = true;
    btn.disabled = false;
    $('#event-compose-offer-error').hidden = true;
  };
  submit.onclick = async () => {
    submit.disabled = true;
    $('#event-compose-offer-error').hidden = true;
    try {
      const hc = parseInt($('#offer-headcount').value, 10) || 0;
      const dollars = parseFloat($('#offer-rate-dollars').value) || 0;
      const rateCents = Math.round(dollars * 100);
      const body = {
        clientContactId: sel.value,
        planType: currentPlan,
        estimatedHeadcount: hc,
        ratePerPersonCents: rateCents,
        currency: 'USD',
        notes: $('#offer-notes').value.trim(),
      };
      await api('POST', '/api/events/' + encodeURIComponent(eventId) + '/offers', body);
      // Re-render the event-detail pane to show the new offer
      // with the server-side total.
      window.location.reload();
    } catch (err) {
      $('#event-compose-offer-error').textContent = (err && err.message) || 'Failed to save offer.';
      $('#event-compose-offer-error').hidden = false;
      submit.disabled = false;
    }
  };
}

// wireClientsTabNav surfaces the Clients link in the sidebar if
// the M4_CLIENTS_ENABLED flag is on AND the actor is a lead. The
// flag probe is via a GET /api/clients call (a 404 means the
// flag is off). Called once during init after the role + auth
// are resolved.
async function wireClientsTabNav() {
  if (!state.actor || state.actor.role !== 'lead') return;
  try {
    // Cheap GET; 404 means flag off, 200 means flag on. Either
    // way the response body is small.
    await api('GET', '/api/clients');
    $('#sidebar-m4-nav').hidden = false;
    // Whenever the M4 nav surfaces, the Team link rides
    // alongside the Clients link — Team always renders for
    // leads (no kill switch); Clients flips per the M4.3 flag.
    const teamLink = $('#sidebar-team-link');
    if (teamLink) teamLink.hidden = false;
  } catch (err) {
    if (err && err.status === 404) {
      // Clients flag off — surface the Team link on its own
      // so leads can still reach /dashboard/team.
      $('#sidebar-m4-nav').hidden = false;
      const clientsLink = $('#sidebar-clients-link');
      if (clientsLink) clientsLink.hidden = true;
      const teamLink = $('#sidebar-team-link');
      if (teamLink) teamLink.hidden = false;
      return;
    }
    console.warn('M4.3 nav probe failed:', err);
  }
}

// ============================================================
// M4.3 commit E — Contractor Clients tab (read-only)
// ============================================================
//
// Mirror-shape of renderClientsView for the contractor role.
// Two surfaces: list (/dashboard/client-events) and detail
// (/dashboard/client-events/{eventId}). Both gated by:
//   * M4_CLIENTS_ENABLED (server returns 404 when off)
//   * role=contractor (handler short-circuits non-contractors)
// The renderer never exposes an edit / mutate affordance —
// the static-files tripwire pins that contract.

const CONTRACTOR_CLIENTS_LIST_RE    = /^\/dashboard\/client-events\/?$/;
const CONTRACTOR_EVENT_DETAIL_RE    = /^\/dashboard\/client-events\/([0-9a-fA-F-]{36})\/?$/;

function contractorClientsRouteParams(pathname) {
  if (CONTRACTOR_CLIENTS_LIST_RE.test(pathname)) {
    return {kind: 'list'};
  }
  const m = CONTRACTOR_EVENT_DETAIL_RE.exec(pathname);
  if (m) return {kind: 'event', eventId: m[1]};
  return null;
}

// renderContractorClientsTab is the top-level entry for the
// contractor's Clients surface. Hides every other top-level
// view, then dispatches to the list or detail pane.
async function renderContractorClientsTab(params) {
  // Hide every other top-level view, mirroring renderClientsView.
  const signin = $('#signin-view');
  const layout = $('#layout');
  const queue = $('#queue-view');
  const meetingDetail = $('#meeting-detail-view');
  const clientsView = $('#clients-view');
  const contractorView = $('#contractor-clients-view');
  if (signin) signin.hidden = true;
  if (layout) layout.hidden = true;
  if (queue) queue.hidden = true;
  if (meetingDetail) meetingDetail.hidden = true;
  if (clientsView) clientsView.hidden = true;
  if (!contractorView) return;
  contractorView.hidden = false;

  const list = $('#contractor-clients-list-pane');
  const detail = $('#contractor-event-detail-pane');
  const loading = $('#contractor-clients-loading');
  const notfound = $('#contractor-clients-notfound');
  if (list) list.hidden = true;
  if (detail) detail.hidden = true;
  if (notfound) notfound.hidden = true;
  if (loading) loading.hidden = false;

  try {
    if (params.kind === 'list') {
      await renderContractorClientsListPane();
    } else if (params.kind === 'event') {
      await renderContractorEventDetailPane(params.eventId);
    }
  } catch (err) {
    console.error('renderContractorClientsTab failed:', err);
    if (err && err.status === 404) {
      if (notfound) notfound.hidden = false;
    } else {
      if (notfound) {
        notfound.textContent = 'Could not load your assigned events.';
        notfound.hidden = false;
      }
    }
  } finally {
    if (loading) loading.hidden = true;
  }
}

async function renderContractorClientsListPane() {
  const pane = $('#contractor-clients-list-pane');
  if (!pane) return;
  pane.hidden = false;
  const resp = await api('GET', '/api/me/client-events');
  const events = (resp && resp.events) || [];
  const list = $('#contractor-clients-list-items');
  const empty = $('#contractor-clients-list-empty');
  const meta = $('#contractor-clients-list-meta');
  list.innerHTML = '';
  if (events.length === 0) {
    if (empty) empty.hidden = false;
    if (meta) meta.textContent = '0 assigned events';
    return;
  }
  if (empty) empty.hidden = true;
  if (meta) meta.textContent = events.length + ' assigned event' + (events.length === 1 ? '' : 's');
  for (const item of events) {
    const li = document.createElement('li');
    li.className = 'clients-list__item';
    li.dataset.contractorEventRow = item.event.id;
    li.setAttribute('role', 'link');
    li.tabIndex = 0;
    li.addEventListener('click', () => {
      history.pushState({}, '', '/dashboard/client-events/' + item.event.id);
      renderContractorClientsTab({kind: 'event', eventId: item.event.id});
    });
    const head = document.createElement('div');
    head.className = 'clients-list__head';
    const name = document.createElement('strong');
    name.textContent = item.event.name + ' · ' + item.orgName;
    head.appendChild(name);
    li.appendChild(head);

    const meta2 = document.createElement('div');
    meta2.className = 'clients-list__meta-line';
    meta2.textContent = 'Timing: ' + item.event.timingText;
    li.appendChild(meta2);

    if (item.latestOffer) {
      const sub = document.createElement('div');
      sub.className = 'clients-list__sub';
      const plan = document.createElement('span');
      plan.className = item.latestOffer.planType === 'concierge_plus'
        ? 'clients-pill clients-pill--plus'
        : 'clients-pill clients-pill--base';
      plan.textContent = clientsPlanLabel(item.latestOffer.planType);
      sub.appendChild(plan);
      const status = document.createElement('span');
      status.className = clientsOfferStatusPillClass(item.latestOffer.status);
      status.textContent = item.latestOffer.status;
      sub.appendChild(status);
      const money = document.createElement('span');
      money.className = 'clients-list__money';
      money.textContent = clientsFormatMoneyCents(item.latestOffer.originalTotalCents);
      sub.appendChild(money);
      li.appendChild(sub);
    }
    list.appendChild(li);
  }
}

async function renderContractorEventDetailPane(eventId) {
  const pane = $('#contractor-event-detail-pane');
  if (!pane) return;
  pane.hidden = false;
  const detail = await api('GET', '/api/me/client-events/' + encodeURIComponent(eventId));

  $('#contractor-event-detail-name').textContent = detail.event.name;
  $('#contractor-event-detail-meta').textContent =
    'Timing: ' + detail.event.timingText + ' · Status: ' + detail.event.status;
  $('#contractor-event-detail-org').textContent = detail.orgName;
  if (detail.contact) {
    const title = detail.contact.title ? ' · ' + detail.contact.title : '';
    // A10 v1: NO email shown, regardless of contractor_visible.
    // The API doesn't return email either; double-defense.
    $('#contractor-event-detail-contact').textContent =
      'Primary contact: ' + detail.contact.name + title;
  } else {
    $('#contractor-event-detail-contact').textContent = '';
  }

  // Original agreement card. Same shape as the lead-side offer
  // card but with no Send / Compose / footer actions — pure
  // commercial snapshot per A2.
  const cardHost = $('#contractor-event-detail-agreement');
  cardHost.innerHTML = '';
  const head = document.createElement('div');
  head.className = 'event-detail__offer-head';
  const plan = document.createElement('span');
  plan.className = detail.offer.planType === 'concierge_plus'
    ? 'clients-pill clients-pill--plus'
    : 'clients-pill clients-pill--base';
  plan.textContent = clientsPlanLabel(detail.offer.planType);
  head.appendChild(plan);
  const status = document.createElement('span');
  status.className = clientsOfferStatusPillClass(detail.offer.status);
  status.textContent = detail.offer.status;
  head.appendChild(status);
  cardHost.appendChild(head);

  const stats = document.createElement('div');
  stats.className = 'event-detail__offer-stats';
  stats.appendChild(renderOfferStat('Estimated headcount', String(detail.offer.estimatedHeadcount)));
  stats.appendChild(renderOfferStat('Rate · per person',
    clientsFormatMoneyCents(detail.offer.ratePerPersonCents)));
  stats.appendChild(renderOfferStat('Original total · server-side',
    clientsFormatMoneyCents(detail.offer.originalTotalCents)));
  cardHost.appendChild(stats);

  const sub = document.createElement('p');
  sub.className = 'event-detail__offer-sub';
  sub.textContent = detail.offer.estimatedHeadcount + ' × ' +
    clientsFormatMoneyCents(detail.offer.ratePerPersonCents) + ' = ' +
    clientsFormatMoneyCents(detail.offer.originalTotalCents);
  cardHost.appendChild(sub);

  // Commercial summary strip. F: the totals come from the
  // server-computed invoice helper. The wire shape kept the
  // top-level fields (originalTotalCents / projectedTotalCents
  // / signedDeltaCents) from E for backwards compatibility,
  // and added currentHeadcountValue + currentHeadcountSource
  // for the "based on ledger" vs "based on offer estimate"
  // surface.
  $('#contractor-event-detail-original-total').textContent =
    clientsFormatMoneyCents(detail.originalTotalCents);
  $('#contractor-event-detail-projected-total').textContent =
    clientsFormatMoneyCents(detail.projectedTotalCents);
  const delta = detail.signedDeltaCents || 0;
  const deltaPrefix = delta > 0 ? '+' : (delta < 0 ? '-' : '±');
  $('#contractor-event-detail-signed-delta').textContent =
    deltaPrefix + clientsFormatMoneyCents(Math.abs(delta));

  // Ledger entries — read-only on the contractor side. No
  // append controls anywhere in this view (the static-files
  // tripwire pins that contract).
  const ledger = $('#contractor-event-detail-ledger');
  const ledgerEmpty = $('#contractor-event-detail-ledger-empty');
  ledger.innerHTML = '';
  const entries = detail.ledgerEntries || [];
  if (entries.length === 0) {
    if (ledgerEmpty) ledgerEmpty.hidden = false;
  } else {
    if (ledgerEmpty) ledgerEmpty.hidden = true;
    for (const e of entries) {
      const li = document.createElement('li');
      li.className = 'contractor-event-detail__ledger-row';
      const head = document.createElement('strong');
      const fieldLabel = ledgerFieldLabel(e.field);
      head.textContent = e.oldValue
        ? fieldLabel + ': ' + e.oldValue + ' → ' + e.newValue
        : fieldLabel + ': ' + e.newValue;
      li.appendChild(head);
      if (e.reason) {
        const r = document.createElement('div');
        r.className = 'event-detail__ledger-row-reason';
        r.textContent = e.reason;
        li.appendChild(r);
      }
      const meta = document.createElement('div');
      meta.className = 'event-detail__ledger-row-meta';
      const when = e.createdAt ? new Date(e.createdAt).toLocaleString() : '';
      meta.textContent = (e.authorName || 'unknown') + ' · ' + when;
      li.appendChild(meta);
      ledger.appendChild(li);
    }
  }
}

// wireContractorClientsTabNav surfaces a "Clients" link in the
// contractor sidebar — but only if the contractor has at least
// one assigned event AND M4_CLIENTS_ENABLED is on. The probe is
// GET /api/me/client-events; 404 means flag off (or non-
// contractor role), 200 with empty list means flag on but no
// assignments (still hide the nav so we don't ship an empty
// surface), 200 with rows means show.
async function wireContractorClientsTabNav() {
  if (!state.actor || state.actor.role !== 'contractor') return;
  try {
    const resp = await api('GET', '/api/me/client-events');
    if (resp && Array.isArray(resp.events) && resp.events.length > 0) {
      // Reuse the existing #sidebar-m4-nav element — same shape
      // as the lead's Clients link but pointing at the
      // contractor route.
      const nav = $('#sidebar-m4-nav');
      const link = $('#sidebar-clients-link');
      if (nav && link) {
        link.href = '/dashboard/client-events';
        link.textContent = 'Your client events';
        nav.hidden = false;
      }
    }
  } catch (err) {
    if (err && err.status === 404) return;
    console.warn('M4.3 contractor nav probe failed:', err);
  }
}

// ============================================================
// M4.2 slice D — Contractor dashboard root + Profile editor
// ============================================================
//
// Two surfaces:
//
//   * renderContractorDashboardRoot — replaces the lead-shell
//     placeholder for contractor actors landing on /dashboard.
//     Three cards: My Profile, My Clients (only when
//     /api/me/client-events returns ≥1 event), Team
//     (placeholder until M4.1 ships).
//
//   * renderProfileEditorView — the /dashboard/profile editor
//     used by both contractors and leads to manage their own
//     profile. Subject-authored; the server's editable=true
//     flag on the GET response gates form interactivity.
//
// Both surfaces fetch /api/me/profile and respect the
// generatedAvatar fallback for empty profile_photo_url
// (A3 binding — empty MUST NOT block save; the avatar is
// derived deterministically from the display name).

const PROFILE_EDITOR_PATH_RE = /^\/dashboard\/profile\/?$/;

// generatedAvatar paints initials + a deterministic gradient
// into the supplied container. The gradient is hashed from the
// display name so the same person always renders the same
// avatar. Used as both the empty-state fallback and the
// "image failed to load" fallback (an <img> in the parent
// fires an onerror that swaps in this fragment).
function generatedAvatar(container, name) {
  if (!container) return;
  container.innerHTML = '';
  const initial = (name || '?').trim().charAt(0).toUpperCase() || '?';
  // Hash the name into [0, 360) for the gradient hue.
  let hash = 0;
  const s = (name || '').toLowerCase();
  for (let i = 0; i < s.length; i++) {
    hash = (hash * 31 + s.charCodeAt(i)) % 360;
  }
  const h1 = hash;
  const h2 = (hash + 60) % 360;
  container.style.background =
    'linear-gradient(135deg, hsl(' + h1 + ' 70% 55%) 0%, hsl(' + h2 + ' 70% 60%) 100%)';
  container.style.color = '#fff';
  container.style.display = 'grid';
  container.style.placeItems = 'center';
  container.style.fontFamily = 'var(--font-display, serif)';
  container.style.fontWeight = '500';
  container.textContent = initial;
  container.dataset.generatedAvatar = '1';
}

// paintAvatar renders profile_photo_url if present, falling
// back to generatedAvatar on empty or on image-load failure.
// The fallback shape is what the M4.2 design body §6 calls
// the "gradient initials" default render.
function paintAvatar(container, name, photoURL) {
  if (!container) return;
  if (photoURL) {
    // Try to load the URL; if it fails (CSP refusal, offline,
    // host since revoked), fall back to the generated avatar.
    container.innerHTML = '';
    container.style.background = '';
    container.style.color = '';
    container.style.display = '';
    const img = document.createElement('img');
    img.src = photoURL;
    img.alt = name || 'avatar';
    img.style.width = '100%';
    img.style.height = '100%';
    img.style.objectFit = 'cover';
    img.style.borderRadius = 'inherit';
    img.onerror = () => generatedAvatar(container, name);
    container.appendChild(img);
    return;
  }
  generatedAvatar(container, name);
}

async function renderContractorDashboardRoot() {
  // Hide every other top-level view.
  hideAllTopLevel();
  const root = $('#contractor-root-view');
  if (!root) return;
  root.hidden = false;

  // Fetch profile + assigned-events in parallel.
  let profile = null, events = null;
  try {
    profile = await api('GET', '/api/me/profile');
  } catch (e) {
    console.warn('contractor root: /api/me/profile:', e);
  }
  try {
    events = await api('GET', '/api/me/client-events');
  } catch (e) {
    // 404 here means M4.3 kill switch is on OR role gate
    // refused — either way the My Clients card stays hidden.
    if (!(e && e.status === 404)) {
      console.warn('contractor root: /api/me/client-events:', e);
    }
  }

  // Greeting line — first name if available.
  const displayName = (profile && profile.displayName) || (state.actor && state.actor.displayName) || '';
  const firstName = displayName.split(' ')[0] || displayName;
  $('#contractor-root-greeting').textContent = firstName
    ? 'Hi, ' + firstName + '.'
    : 'Your dashboard';

  // Profile card.
  $('#contractor-root-name').textContent = displayName || '—';
  const titleEl = $('#contractor-root-title');
  const locationEl = $('#contractor-root-location');
  if (profile && profile.positionTitle) {
    titleEl.textContent = profile.positionTitle;
  } else {
    titleEl.textContent = 'No profile yet';
  }
  if (profile && profile.currentLocation) {
    locationEl.textContent = profile.currentLocation;
    locationEl.hidden = false;
  } else {
    locationEl.textContent = '';
    locationEl.hidden = true;
  }
  paintAvatar(
    $('#contractor-root-avatar'),
    displayName,
    profile && profile.profilePhotoUrl
  );

  // My Clients card. Show count when events exist; show
  // empty-state when the array is present but empty; hide
  // both when /api/me/client-events refused.
  const clientsCard = $('#contractor-root-clients-card');
  const clientsEmpty = $('#contractor-root-clients-empty');
  if (events && Array.isArray(events.events)) {
    if (events.events.length > 0) {
      clientsCard.hidden = false;
      clientsEmpty.hidden = true;
      const n = events.events.length;
      $('#contractor-root-clients-count').textContent =
        n + ' assigned event' + (n === 1 ? '' : 's');
    } else {
      clientsCard.hidden = true;
      clientsEmpty.hidden = false;
    }
  } else {
    clientsCard.hidden = true;
    clientsEmpty.hidden = true;
  }
}

async function renderProfileEditorView() {
  hideAllTopLevel();
  const root = $('#profile-editor-view');
  if (!root) return;
  root.hidden = false;

  // Always GET /api/me/profile — this editor is self-only in
  // v1. A future "edit someone else's profile" surface would
  // load a different endpoint and rely on editable=false to
  // disable controls.
  let profile;
  try {
    profile = await api('GET', '/api/me/profile');
  } catch (e) {
    console.error('profile editor: GET failed:', e);
    return;
  }

  // Header — name + role + avatar.
  $('#profile-editor-name').textContent = profile.displayName || '—';
  $('#profile-editor-role').textContent = profile.role || '';
  paintAvatar($('#profile-editor-avatar'), profile.displayName, profile.profilePhotoUrl);
  // M5.x — paint the dedicated preview tile in the upload UI
  // too.  Both the header avatar and the upload preview track
  // the same source profilePhotoUrl until the user picks a new
  // local file (which swaps the preview only).
  paintAvatar($('#profile-editor-photo-preview'),
    profile.displayName, profile.profilePhotoUrl);
  wireProfileEditorPhotoControls();

  // Populate form fields from the server response.
  const setVal = (sel, v) => {
    const el = $(sel);
    if (el) el.value = v == null ? '' : v;
  };
  setVal('#profile-editor-photo-url', profile.profilePhotoUrl);
  setVal('#profile-editor-position-title', profile.positionTitle);
  setVal('#profile-editor-hometown', profile.hometown);
  setVal('#profile-editor-current-location', profile.currentLocation);
  setVal('#profile-editor-timezone', profile.timezone);
  setVal('#profile-editor-hire-date', profile.hireDate);
  setVal('#profile-editor-about-me', profile.aboutMe);
  setVal('#profile-editor-phone', profile.phone);
  setVal('#profile-editor-team-name', profile.teamName);
  const phoneFlag = $('#profile-editor-phone-visible-to-lead');
  if (phoneFlag) {
    phoneFlag.checked = !!profile.phoneVisibleToLead;
  }
  // Team name field is lead-only — contractors have no team
  // to rename in v1 (the column is on their own profile row
  // but is meaningful only for leads). Hide the whole label
  // wrapper for non-leads so the field doesn't even render.
  const teamNameField = $('#profile-editor-team-name-field');
  if (teamNameField) {
    const isLead = profile.role === 'lead';
    teamNameField.hidden = !isLead;
  }

  // Form interactivity: if the server denied edit (e.g.
  // future "view someone else's profile" route reuses this
  // DOM), disable every input. v1 always has editable=true
  // here.
  const editable = profile.editable !== false;
  for (const el of document.querySelectorAll('#profile-editor-form input, #profile-editor-form textarea')) {
    el.disabled = !editable;
  }
  $('#profile-editor-save').disabled = !editable;

  wireProfileEditorSave();
}

function wireProfileEditorSave() {
  const btn = $('#profile-editor-save');
  const cancel = $('#profile-editor-cancel');
  const status = $('#profile-editor-status');
  if (!btn || !status) return;
  // Idempotent re-binding via dataset flag.
  if (btn._profileSaveWired) return;
  btn._profileSaveWired = true;

  if (cancel) {
    cancel.addEventListener('click', () => {
      history.pushState({}, '', '/dashboard');
      routeByRole();
    });
  }

  btn.addEventListener('click', async () => {
    btn.disabled = true;
    status.textContent = 'Saving…';
    status.classList.remove('profile-editor__status--error');
    status.classList.remove('profile-editor__status--ok');
    const body = collectProfileFields();
    try {
      const refreshed = await api('PATCH', '/api/me/profile', body);
      // Repaint the header avatar + role from the server's
      // post-state. The form values themselves stay as the
      // user typed them — the API may have normalised some
      // (e.g. NULLIF on empty strings) but the displayed
      // form should not flicker.
      paintAvatar($('#profile-editor-avatar'),
        refreshed.displayName, refreshed.profilePhotoUrl);
      status.textContent = 'Saved.';
      status.classList.add('profile-editor__status--ok');
    } catch (e) {
      if (e && e.code === 'invalid_input') {
        status.textContent = e.message || 'Invalid input.';
      } else {
        status.textContent = 'Could not save. Please try again.';
      }
      status.classList.add('profile-editor__status--error');
    } finally {
      btn.disabled = false;
    }
  });
}

// M5.x profile photos — editor controls.
//
// Three affordances:
//   * Choose file  → opens the native picker; on select the
//     preview tile updates immediately via URL.createObjectURL
//     so the user sees the new image before commit.
//   * Upload       → POSTs FormData to /api/me/profile/photo;
//     on success swaps the preview, header avatar, and the
//     advanced URL field to the canonical managed path.
//   * Remove photo → PATCHes profilePhotoUrl: '' to clear the
//     column.  Falls back to the generated avatar.
//
// All three are idempotent re-bindings — wireProfileEditorSave()
// runs every time the editor loads, but a dataset flag prevents
// duplicate listeners.
function wireProfileEditorPhotoControls() {
  const fileInput = $('#profile-editor-photo-file');
  const fileBtnSpan = $('#profile-editor-photo-file-button');
  const uploadBtn = $('#profile-editor-photo-upload-btn');
  const removeBtn = $('#profile-editor-photo-remove-btn');
  const status = $('#profile-editor-photo-status');
  const preview = $('#profile-editor-photo-preview');
  const header = $('#profile-editor-avatar');
  const urlField = $('#profile-editor-photo-url');
  if (!fileInput || !uploadBtn || !removeBtn) return;

  // Idempotent guard — only wire once per page lifetime.
  if (uploadBtn._photoControlsWired) return;
  uploadBtn._photoControlsWired = true;

  // Per-editor-render local-preview URL, revoked on each new
  // selection so the page doesn't leak object URLs.
  let pendingBlobURL = null;
  let pendingFile = null;

  function setStatus(msg, kind) {
    if (!status) return;
    status.textContent = msg || '';
    status.hidden = !msg;
    status.classList.remove('profile-editor__photo-status--ok');
    status.classList.remove('profile-editor__photo-status--error');
    if (kind === 'ok') status.classList.add('profile-editor__photo-status--ok');
    if (kind === 'error') status.classList.add('profile-editor__photo-status--error');
  }

  function clearPending() {
    if (pendingBlobURL) {
      try { URL.revokeObjectURL(pendingBlobURL); } catch (_) {}
      pendingBlobURL = null;
    }
    pendingFile = null;
    uploadBtn.disabled = true;
  }

  fileInput.addEventListener('change', () => {
    clearPending();
    const f = fileInput.files && fileInput.files[0];
    if (!f) {
      if (fileBtnSpan) fileBtnSpan.textContent = 'Choose file…';
      return;
    }
    // Soft client-side checks — server enforces the same.
    if (!/^image\/(jpeg|png)$/i.test(f.type)) {
      setStatus('Please choose a JPEG or PNG image.', 'error');
      fileInput.value = '';
      return;
    }
    if (f.size > 5 * 1024 * 1024) {
      setStatus('Photo exceeds the 5 MB upload limit.', 'error');
      fileInput.value = '';
      return;
    }
    pendingFile = f;
    pendingBlobURL = URL.createObjectURL(f);
    if (fileBtnSpan) fileBtnSpan.textContent = f.name;
    // Optimistic local preview — replace the preview tile's
    // contents with an <img> sourced from the blob URL.  The
    // header avatar stays on the server-confirmed URL until
    // upload commits, so the user can still see "what's saved"
    // vs "what's pending."
    if (preview) {
      preview.innerHTML = '';
      preview.style.background = '';
      const img = document.createElement('img');
      img.src = pendingBlobURL;
      img.alt = 'Selected file preview';
      preview.appendChild(img);
    }
    uploadBtn.disabled = false;
    setStatus('Selected. Click Upload photo to save.', null);
  });

  uploadBtn.addEventListener('click', async () => {
    if (!pendingFile) return;
    uploadBtn.disabled = true;
    setStatus('Uploading…', null);
    try {
      const fd = new FormData();
      fd.append('photo', pendingFile);
      const headers = {};
      // CSRF: the same X-CSRF-Token the JSON paths use.
      if (state.csrfToken) headers['X-CSRF-Token'] = state.csrfToken;
      // Dev-auth header passthrough for local sessions.
      if (authInfo.devAuthEnabled) {
        const actorId = getActorId();
        if (actorId) headers['X-Dev-Actor-Id'] = actorId;
      }
      const res = await fetch('/api/me/profile/photo', {
        method: 'POST',
        body: fd,
        headers,
      });
      let payload = null;
      try { payload = await res.json(); } catch (_) {}
      if (!res.ok) {
        const msg = (payload && payload.message) || ('Upload failed (' + res.status + ').');
        setStatus(msg, 'error');
        uploadBtn.disabled = false;
        return;
      }
      const url = payload && payload.profilePhotoUrl;
      if (!url) {
        setStatus('Upload succeeded but no URL was returned.', 'error');
        return;
      }
      // Commit: replace the preview's blob URL with the canonical
      // server URL, repaint the header avatar, and reflect the
      // value into the advanced URL field so the PATCH below
      // doesn't accidentally clear the column.
      clearPending();
      if (fileInput) fileInput.value = '';
      if (fileBtnSpan) fileBtnSpan.textContent = 'Choose file…';
      paintAvatar(preview, $('#profile-editor-name').textContent, url);
      paintAvatar(header,  $('#profile-editor-name').textContent, url);
      if (urlField) urlField.value = url;
      setStatus('Photo uploaded.', 'ok');
    } catch (e) {
      console.error('photo upload failed:', e);
      setStatus('Could not upload. Please try again.', 'error');
      uploadBtn.disabled = false;
    }
  });

  removeBtn.addEventListener('click', async () => {
    if (!window.confirm('Remove your profile photo? The generated avatar will show instead.')) {
      return;
    }
    removeBtn.disabled = true;
    setStatus('Removing…', null);
    try {
      const refreshed = await api('PATCH', '/api/me/profile', { profilePhotoUrl: '' });
      clearPending();
      if (fileInput) fileInput.value = '';
      if (fileBtnSpan) fileBtnSpan.textContent = 'Choose file…';
      if (urlField) urlField.value = '';
      paintAvatar(preview, refreshed.displayName, refreshed.profilePhotoUrl);
      paintAvatar(header,  refreshed.displayName, refreshed.profilePhotoUrl);
      setStatus('Photo removed.', 'ok');
    } catch (e) {
      console.error('photo remove failed:', e);
      setStatus('Could not remove. Please try again.', 'error');
    } finally {
      removeBtn.disabled = false;
    }
  });
}

// collectProfileFields reads every field on the editor form
// and returns a PATCH body. Each text field is always
// emitted as a *string* (possibly empty) so the service can
// distinguish "set to empty" from "omitted" — the server
// stores empty as NULL via NULLIF, but the wire shape is
// explicit. The checkbox is sent as a *bool*.
function collectProfileFields() {
  const get = (sel) => {
    const el = $(sel);
    return el ? el.value : '';
  };
  const out = {
    profilePhotoUrl:   get('#profile-editor-photo-url'),
    positionTitle:     get('#profile-editor-position-title'),
    hometown:          get('#profile-editor-hometown'),
    currentLocation:   get('#profile-editor-current-location'),
    timezone:          get('#profile-editor-timezone'),
    hireDate:          get('#profile-editor-hire-date'),
    aboutMe:           get('#profile-editor-about-me'),
    phone:             get('#profile-editor-phone'),
  };
  const phoneFlag = $('#profile-editor-phone-visible-to-lead');
  if (phoneFlag) {
    out.phoneVisibleToLead = !!phoneFlag.checked;
  }
  // Team name: only include in the PATCH body when the
  // field's wrapper is visible (lead actors). Sending it
  // from a contractor would be harmless — the column is on
  // their row but doesn't surface anywhere — but we keep
  // the wire honest by only sending fields whose UI is on.
  const teamNameField = $('#profile-editor-team-name-field');
  if (teamNameField && !teamNameField.hidden) {
    out.teamName = get('#profile-editor-team-name');
  }
  return out;
}

// hideAllTopLevel hides every main-level view. M4.2 needs
// to hide the lead-shell + queue + meeting-detail + clients
// views before painting the contractor root or the editor.
// Other top-level renderers (renderClientsView,
// renderContractorClientsTab) already do this inline; this
// helper centralises the list for M4.2's two new views.
function hideAllTopLevel() {
  for (const id of [
    '#signin-view', '#layout', '#queue-view', '#meeting-detail-view',
    '#clients-view', '#contractor-clients-view',
    '#contractor-root-view', '#profile-editor-view',
    '#lead-bio-view',
    '#team-view',
  ]) {
    const el = $(id);
    if (el) el.hidden = true;
  }
}

// ============================================================
// M4.2 slice E — Lead read-only bio view
// ============================================================
//
// Renders /dashboard/contractors/{contractorId}/profile when
// the actor leads (current or past stewardship) the target.
// Source of truth is GET /api/people/{personId}/profile —
// the server's projection drops phone unless the subject
// opted in (A4) and the type itself has no email field (A10).
// The renderer never recomputes those projections client-
// side; it surfaces whatever the wire shape carries.
//
// Phone in particular: the wire shape includes the `phone`
// field iff the projection chose to. The renderer surfaces
// the phone block iff the response carries a non-empty
// `phone` string. No client-side inference about visibility;
// no `phoneVisibleToLead` rendering on the lead surface.

const LEAD_BIO_PATH_RE = /^\/dashboard\/contractors\/([0-9a-fA-F-]{36})\/profile\/?$/;

function leadBioRouteParams(pathname) {
  const m = LEAD_BIO_PATH_RE.exec(pathname || '');
  if (!m) return null;
  return { contractorId: m[1] };
}

async function renderLeadBioView(params) {
  hideAllTopLevel();
  const root = $('#lead-bio-view');
  if (!root) return;
  root.hidden = false;

  const loading = $('#lead-bio-loading');
  const notfound = $('#lead-bio-notfound');
  if (loading) loading.hidden = false;
  if (notfound) notfound.hidden = true;

  let profile;
  try {
    profile = await api('GET', '/api/people/' + encodeURIComponent(params.contractorId) + '/profile');
  } catch (e) {
    if (loading) loading.hidden = true;
    if (e && e.status === 404) {
      if (notfound) notfound.hidden = false;
      return;
    }
    if (notfound) {
      notfound.textContent = 'Could not load this profile.';
      notfound.hidden = false;
    }
    return;
  }
  if (loading) loading.hidden = true;

  // Header — name + role + position + location + avatar.
  $('#lead-bio-name').textContent = profile.displayName || '—';
  $('#lead-bio-role').textContent = profile.role || '';
  setLeadBioField('#lead-bio-position-title', profile.positionTitle);
  setLeadBioField('#lead-bio-current-location', profile.currentLocation);
  paintAvatar($('#lead-bio-avatar'), profile.displayName, profile.profilePhotoUrl);

  // Meta cells — each surfaces only when the field is
  // non-empty. About-me likewise.
  setLeadBioMeta('#lead-bio-hometown-cell',     '#lead-bio-hometown',     profile.hometown);
  setLeadBioMeta('#lead-bio-timezone-cell',     '#lead-bio-timezone',     profile.timezone);
  setLeadBioMeta('#lead-bio-hire-date-cell',    '#lead-bio-hire-date',    profile.hireDate);
  setLeadBioMeta('#lead-bio-lead-cell',         '#lead-bio-lead-name',    profile.leadDisplayName);

  // Phone: surface ONLY when the wire shape carries a
  // non-empty `phone` string. The server's projection drops
  // the field entirely when phone_visible_to_lead=false, so
  // the renderer doesn't need to know about the flag — its
  // absence is the signal.
  setLeadBioMeta('#lead-bio-phone-cell', '#lead-bio-phone', profile.phone);

  // About-me section.
  const aboutSection = $('#lead-bio-about-section');
  const aboutBody = $('#lead-bio-about-me');
  if (profile.aboutMe && profile.aboutMe.trim() !== '') {
    if (aboutBody) aboutBody.textContent = profile.aboutMe;
    if (aboutSection) aboutSection.hidden = false;
  } else {
    if (aboutSection) aboutSection.hidden = true;
  }

  // Empty-state catch: if the contractor hasn't filled in
  // any of the meta fields AND about_me is empty AND there's
  // no photo, show the "hasn't filled in a profile yet"
  // copy. The header still renders (name + role come from
  // the joined people row, not the profile).
  const empty = $('#lead-bio-empty');
  if (empty) {
    const anyField =
      !!profile.hometown || !!profile.currentLocation || !!profile.timezone ||
      !!profile.positionTitle || !!profile.hireDate || !!profile.aboutMe ||
      !!profile.profilePhotoUrl || !!profile.phone;
    empty.hidden = anyField;
  }

  // Wire the back link to point to the dashboard (which
  // routes the lead back to the layout shell). If a future
  // surface wants to preserve "back to the previous
  // contractor's coaching record", that's a deeper history
  // navigation than v1 needs.
}

// setLeadBioField writes textContent if v is non-empty;
// empty/undefined values become empty strings so the DOM is
// reset between navigations.
function setLeadBioField(sel, v) {
  const el = $(sel);
  if (!el) return;
  el.textContent = (v == null || v === '') ? '' : v;
  el.hidden = (v == null || v === '');
}

// setLeadBioMeta toggles a (cell, value-target) pair: shows
// the cell with the value when present; hides the cell when
// the field is empty/undefined. Used for the meta `<dl>`
// where each `<div class="lead-bio__meta-cell">` is either
// rendered or omitted as a unit.
function setLeadBioMeta(cellSel, valueSel, v) {
  const cell = $(cellSel);
  const value = $(valueSel);
  if (!cell || !value) return;
  if (v == null || v === '') {
    cell.hidden = true;
    value.textContent = '';
    return;
  }
  cell.hidden = false;
  value.textContent = v;
}

// ============================================================
// M4.1 slice C — Team / Pod page
// ============================================================
//
// Lead and contractor reach this view at /dashboard/team. The
// server's GET /api/team picks the actor's team (lead's own,
// or the contractor's active lead). The contractor-without-
// lead branch returns noActiveTeam=true and a single-panel
// page (§4.2). The lead-with-no-contractors branch returns a
// populated team with just the lead in the roster.
//
// Pulse and kudos are stub panels in slice C; the panel
// elements exist in the DOM with "coming soon" copy so the
// page never has to grow/shrink when D / E flip the data on.
//
// The renderer body deliberately avoids the M3.2a banned
// vocabulary list. See the slice C static tripwire test for
// the full token set.

const TEAM_PATH_RE = /^\/dashboard\/team\/?$/;

async function renderTeamView() {
  hideAllTopLevel();
  const root = $('#team-view');
  if (!root) return;
  root.hidden = false;

  const loading = $('#team-view-loading');
  const notfound = $('#team-view-notfound');
  if (loading) loading.hidden = false;
  if (notfound) notfound.hidden = true;

  let pod;
  try {
    pod = await api('GET', '/api/team');
  } catch (e) {
    if (loading) loading.hidden = true;
    if (e && e.status === 404) {
      if (notfound) notfound.hidden = false;
      return;
    }
    if (notfound) {
      notfound.textContent = 'Could not load this team.';
      notfound.hidden = false;
    }
    return;
  }
  if (loading) loading.hidden = true;

  renderTeamPage(pod);
}

// renderTeamPage paints the team-view DOM from the wire shape.
// Split from the fetcher so a future slice that prefetches the
// payload elsewhere can reuse this exact paint without
// re-fetching.
function renderTeamPage(pod) {
  const isContractorActor = state.actor && state.actor.role === 'contractor';
  const noActiveTeam = !!pod.noActiveTeam;

  // Header.
  const nameEl = $('#team-view-name');
  const leadLineEl = $('#team-view-lead-line');
  const renameLink = $('#team-view-rename-link');
  const noTeamSection = $('#team-view-no-team');
  const rosterSection = $('#team-view-roster-section');
  const pulseSection = $('#team-view-pulse-stub');
  const kudosSection = $('#team-view-kudos');

  if (noActiveTeam) {
    // §4.2 no-active-team panel. Hide roster + pulse + kudos
    // entirely; show the single panel.
    if (nameEl) nameEl.textContent = 'Your team';
    if (leadLineEl) leadLineEl.textContent = '';
    if (renameLink) renameLink.hidden = true;
    if (noTeamSection) noTeamSection.hidden = false;
    if (rosterSection) rosterSection.hidden = true;
    if (pulseSection) pulseSection.hidden = true;
    if (kudosSection) kudosSection.hidden = true;
    return;
  }

  if (noTeamSection) noTeamSection.hidden = true;
  if (rosterSection) rosterSection.hidden = false;
  if (pulseSection) pulseSection.hidden = false;
  if (kudosSection) kudosSection.hidden = false;

  if (nameEl) nameEl.textContent = pod.teamName || 'Your team';
  if (leadLineEl) {
    const leadName = (pod.lead && pod.lead.displayName) || '—';
    const memberCount = typeof pod.memberCount === 'number'
      ? pod.memberCount
      : (pod.members || []).length;
    const memberLabel = memberCount === 1 ? 'member' : 'members';
    leadLineEl.textContent = 'Lead: ' + leadName + ' · ' + memberCount + ' ' + memberLabel;
  }
  // Lead-only: surface the rename link. Contractor never sees
  // it (their own person_profiles row doesn't carry team_name
  // per A1; renaming is the lead's affordance).
  if (renameLink) {
    renameLink.hidden = isContractorActor;
  }

  // Roster grid.
  const list = $('#team-view-roster-list');
  const empty = $('#team-view-roster-empty');
  if (list) {
    list.innerHTML = '';
    const members = pod.members || [];
    if (members.length === 0) {
      if (empty) empty.hidden = false;
    } else {
      if (empty) {
        // Lead-with-no-contractors lands here: only the lead is
        // in members (count == 1). Surface the empty copy
        // alongside the lead card.
        const contractorCount = members.filter(m => !m.isLead).length;
        empty.hidden = contractorCount > 0;
      }
      for (const m of members) {
        list.appendChild(renderTeamRosterCard(m));
      }
    }
  }

  // Pulse: render whatever the team-detail response inlined,
  // then wire the filter dropdown (lead-only).
  renderTeamPulse(pod.pulse || {});
  wireTeamPulseFilter(pod.teamId);

  // Kudos: populate the mention dropdown from the roster, then
  // fetch the thread. The composer is wired once per render so
  // re-render doesn't double-bind. The thread fetch is async;
  // the panel is visible immediately with a placeholder.
  populateKudosMentionOptions(pod);
  wireKudosComposer(pod.teamId);
  loadAndRenderKudos(pod.teamId);

  // M5.1 slice D — invite affordance. Visible only when the
  // current actor is the team's lead (pod.teamId === actor id).
  // We rely on the same heuristic the rest of the team view uses:
  // the actor's profile.role === 'lead' AND pod.teamId === their
  // person id. Contractors viewing their own team page get no
  // invite button; admins viewing a team they don't lead get no
  // button either (they should use the admin invites page —
  // reserved for a follow-up slice).
  wireInviteAffordance(pod);

  // M5.1 slice E — bulk pulse send affordance. Same lead-only
  // gate as the invite affordance.
  wireBulkPulseSend(pod);
}

// ---------- M5.1 slice E: bulk pulse send ----------

// wireBulkPulseSend shows the "Send pulse" button + binds the
// modal ONLY when the viewer is the team's lead. Re-runs on each
// team-view render; binding is idempotent via a data attribute.
function wireBulkPulseSend(pod) {
  const btn = document.getElementById('team-view-pulse-send-btn');
  if (!btn) return;
  const actor = state.actor || {};
  const isLeadHere =
    actor.role === 'lead' && pod.teamId && actor.personId === pod.teamId;
  btn.hidden = !isLeadHere;
  if (!isLeadHere) return;

  bindPulseModalOnce(pod);
  btn.onclick = () => openPulseModal(pod);
}

let __pulseTemplatesCache = null;

async function loadPulseTemplatesCached() {
  if (__pulseTemplatesCache) return __pulseTemplatesCache;
  try {
    const res = await fetch('/api/pulse/templates', {
      headers: { 'Accept': 'application/json' },
    });
    if (!res.ok) return [];
    const body = await res.json();
    __pulseTemplatesCache = body.templates || [];
    return __pulseTemplatesCache;
  } catch (_) {
    return [];
  }
}

function bindPulseModalOnce(pod) {
  const modal = document.getElementById('pulse-modal');
  if (!modal || modal.dataset.bound === '1') return;
  modal.dataset.bound = '1';

  document.getElementById('pulse-modal-cancel').onclick = () => closePulseModal();
  document.getElementById('pulse-modal-backdrop').onclick = () => closePulseModal();
  for (const scope of ['one', 'selected', 'all']) {
    document.getElementById('pulse-scope-' + scope).onchange = () => {
      renderPulsePicker(pod, scope);
    };
  }
  document.getElementById('pulse-modal-template').onchange = () => {
    renderPulseEventFields();
  };
  document.getElementById('pulse-modal-form').onsubmit = (e) => {
    e.preventDefault();
    submitPulseModal(pod);
  };
}

async function openPulseModal(pod) {
  const modal = document.getElementById('pulse-modal');
  modal.hidden = false;
  document.getElementById('pulse-modal-error').hidden = true;
  document.getElementById('pulse-modal-summary').hidden = true;

  // Templates dropdown.
  const sel = document.getElementById('pulse-modal-template');
  sel.innerHTML = '';
  const templates = await loadPulseTemplatesCached();
  for (const t of templates) {
    const opt = document.createElement('option');
    opt.value = t.id;
    opt.textContent = t.name + ' (' + t.cadence.replace('_', ' ') + ')';
    opt.dataset.cadence = t.cadence;
    sel.appendChild(opt);
  }
  renderPulseEventFields();

  // Default scope = selected; render the picker.
  document.getElementById('pulse-scope-selected').checked = true;
  renderPulsePicker(pod, 'selected');
}

function closePulseModal() {
  document.getElementById('pulse-modal').hidden = true;
}

function renderPulsePicker(pod, scope) {
  const wrap = document.getElementById('pulse-modal-picker');
  wrap.innerHTML = '';
  const contractors = (pod.members || []).filter(m => !m.isLead);

  if (scope === 'one') {
    const sel = document.createElement('select');
    sel.id = 'pulse-modal-pick-one';
    sel.className = 'pulse-modal__input';
    for (const m of contractors) {
      const opt = document.createElement('option');
      opt.value = m.personId;
      opt.textContent = m.displayName;
      sel.appendChild(opt);
    }
    wrap.appendChild(sel);
  } else if (scope === 'selected') {
    const ul = document.createElement('ul');
    ul.className = 'pulse-modal__checklist';
    for (const m of contractors) {
      const li = document.createElement('li');
      const cb = document.createElement('input');
      cb.type = 'checkbox';
      cb.value = m.personId;
      cb.id = 'pulse-pick-' + m.personId;
      cb.className = 'pulse-modal__pick';
      const lbl = document.createElement('label');
      lbl.htmlFor = cb.id;
      lbl.textContent = m.displayName;
      li.appendChild(cb);
      li.appendChild(lbl);
      ul.appendChild(li);
    }
    wrap.appendChild(ul);
  } else {
    // scope=all — show a count summary, no picker.
    const p = document.createElement('p');
    p.className = 'pulse-modal__all-summary';
    p.textContent = 'Will send to ' + contractors.length + ' teammate' + (contractors.length === 1 ? '' : 's') + '.';
    wrap.appendChild(p);
  }
}

function renderPulseEventFields() {
  const sel = document.getElementById('pulse-modal-template');
  const opt = sel && sel.options[sel.selectedIndex];
  const cadence = opt ? opt.dataset.cadence : '';
  const show = cadence === 'event_based';
  document.getElementById('pulse-modal-event-label-wrap').hidden = !show;
  document.getElementById('pulse-modal-event-date-wrap').hidden = !show;
}

async function submitPulseModal(pod) {
  const errEl = document.getElementById('pulse-modal-error');
  const sumEl = document.getElementById('pulse-modal-summary');
  errEl.hidden = true;
  sumEl.hidden = true;

  const scope = (document.querySelector('input[name="pulse-scope"]:checked') || {}).value || 'selected';
  const templateId = document.getElementById('pulse-modal-template').value;
  const eventLabel = document.getElementById('pulse-modal-event-label').value.trim();
  const eventDate = document.getElementById('pulse-modal-event-date').value;

  let recipientIds = [];
  if (scope === 'one') {
    const v = document.getElementById('pulse-modal-pick-one');
    if (!v || !v.value) {
      errEl.textContent = 'Pick a teammate.';
      errEl.hidden = false;
      return;
    }
    recipientIds = [v.value];
  } else if (scope === 'selected') {
    recipientIds = Array.from(document.querySelectorAll('.pulse-modal__pick:checked')).map(x => x.value);
    if (recipientIds.length === 0) {
      errEl.textContent = 'Select at least one teammate.';
      errEl.hidden = false;
      return;
    }
  }

  const sendBtn = document.getElementById('pulse-modal-send');
  sendBtn.disabled = true;
  try {
    const res = await fetch('/api/teams/' + pod.teamId + '/pulses', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'X-CSRF-Token': state.csrfToken || '',
      },
      body: JSON.stringify({
        scope, recipientIds, templateId,
        eventLabel: eventLabel || undefined,
        eventDate:  eventDate || undefined,
      }),
    });
    const body = await res.json().catch(() => ({}));
    if (!res.ok) {
      errEl.textContent = (body && body.message) || 'Could not send vibe check.';
      errEl.hidden = false;
      return;
    }
    const sent = (body.sent || []).length;
    const failed = (body.failed || []).length;
    if (failed === 0) {
      // Close modal + refresh the team pulse aggregate so the
      // count tiles reflect the new invitations.
      closePulseModal();
      refreshTeamPulse(pod.teamId);
      return;
    }
    sumEl.textContent = 'Sent ' + sent + ', failed ' + failed +
      '. ' + (body.failed || []).map(f => f.message || f.reason).join('; ');
    sumEl.hidden = false;
  } finally {
    sendBtn.disabled = false;
  }
}

// refreshTeamPulse re-fetches /api/team and re-renders the pulse
// panel so the count tiles update after a bulk send.
async function refreshTeamPulse(teamId) {
  try {
    const res = await fetch('/api/team', { headers: { 'Accept': 'application/json' } });
    if (!res.ok) return;
    const pod = await res.json();
    renderTeamPulse(pod.pulse || {});
  } catch (_) { /* best-effort */ }
}

// ---------- M5.1 invite UI ----------

// wireInviteAffordance shows the "+ Invite contractor" button +
// pending-invites list ONLY when the viewer is the team's lead.
// Re-runs on each team-view render; the modal listeners are
// bound idempotently.
function wireInviteAffordance(pod) {
  const btn = document.getElementById('team-view-invite-btn');
  const pendingWrap = document.getElementById('team-view-pending-invites');
  if (!btn || !pendingWrap) return;

  const actor = state.actor || {};
  const isLeadHere =
    actor.role === 'lead' && pod.teamId && actor.personId === pod.teamId;
  btn.hidden = !isLeadHere;
  if (!isLeadHere) {
    pendingWrap.hidden = true;
    return;
  }

  bindInviteModalOnce(pod.teamId);
  loadPendingInvites();
  btn.onclick = () => openInviteModal();
}

function bindInviteModalOnce(leadId) {
  const modal = document.getElementById('invite-modal');
  if (!modal || modal.dataset.bound === '1') return;
  modal.dataset.bound = '1';

  const cancel = document.getElementById('invite-modal-cancel');
  const backdrop = document.getElementById('invite-modal-backdrop');
  cancel.onclick = () => closeInviteModal();
  backdrop.onclick = () => closeInviteModal();

  document.getElementById('invite-modal-form').onsubmit = (e) => {
    e.preventDefault();
    submitInviteModal(leadId);
  };
}

function openInviteModal() {
  const modal = document.getElementById('invite-modal');
  modal.hidden = false;
  document.getElementById('invite-modal-email').value = '';
  document.getElementById('invite-modal-display').value = '';
  document.getElementById('invite-modal-message').value = '';
  document.getElementById('invite-modal-error').hidden = true;
  document.getElementById('invite-modal-email').focus();
}

function closeInviteModal() {
  document.getElementById('invite-modal').hidden = true;
}

async function submitInviteModal(leadId) {
  const email = document.getElementById('invite-modal-email').value.trim();
  const display = document.getElementById('invite-modal-display').value.trim();
  const msg = document.getElementById('invite-modal-message').value.trim();
  const errEl = document.getElementById('invite-modal-error');
  const sendBtn = document.getElementById('invite-modal-send');
  errEl.hidden = true;
  sendBtn.disabled = true;
  try {
    const res = await fetch('/api/invites', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'X-CSRF-Token': state.csrfToken || '',
      },
      body: JSON.stringify({
        email, displayName: display, role: 'contractor',
        leadId, inviterMessage: msg,
      }),
    });
    const body = await res.json().catch(() => ({}));
    if (!res.ok) {
      // 409s carry feature-specific machine codes. The 400/404
      // fall through to a generic message.
      const msg = body && body.message ? body.message : 'Could not send invite.';
      errEl.textContent = msg;
      errEl.hidden = false;
      return;
    }
    closeInviteModal();
    // Surface the result via the toast/preview slot. PreviewURL
    // is non-empty only in dev (console mailer + non-prod).
    if (body.previewUrl) {
      console.info('account_invite previewUrl', body.previewUrl);
    }
    // Optimistic refresh of the pending list.
    loadPendingInvites();
  } finally {
    sendBtn.disabled = false;
  }
}

async function loadPendingInvites() {
  const wrap = document.getElementById('team-view-pending-invites');
  const list = document.getElementById('team-view-pending-list');
  if (!wrap || !list) return;
  list.innerHTML = '';
  try {
    const res = await fetch('/api/invites?status=pending', {
      headers: { 'Accept': 'application/json' },
    });
    if (!res.ok) {
      wrap.hidden = true;
      return;
    }
    const body = await res.json();
    const rows = body.invites || [];
    if (rows.length === 0) {
      wrap.hidden = true;
      return;
    }
    wrap.hidden = false;
    for (const row of rows) {
      const li = document.createElement('li');
      li.className = 'team-view__pending-item';

      const head = document.createElement('div');
      head.className = 'team-view__pending-head';
      const name = document.createElement('span');
      name.className = 'team-view__pending-name';
      name.textContent = row.inviteeDisplay;
      const email = document.createElement('span');
      email.className = 'team-view__pending-email';
      email.textContent = row.inviteeEmail;
      head.appendChild(name);
      head.appendChild(email);
      li.appendChild(head);

      const status = document.createElement('div');
      status.className = 'team-view__pending-status';
      let label = 'Pending';
      if (row.delivery && row.delivery.status === 'failed') {
        label = 'Email send failed';
        li.classList.add('team-view__pending-item--failed');
      } else if (row.delivery && row.delivery.status === 'sent') {
        label = 'Email sent';
      }
      status.textContent = label;
      li.appendChild(status);

      // Retry button for failed deliveries.
      if (row.delivery && row.delivery.status === 'failed') {
        const retry = document.createElement('button');
        retry.type = 'button';
        retry.className = 'team-view__pending-retry';
        retry.textContent = 'Retry email';
        retry.onclick = async () => {
          retry.disabled = true;
          try {
            await fetch('/api/invites/' + row.id + '/email-retry', {
              method: 'POST',
              headers: { 'X-CSRF-Token': window.__csrf || '' },
            });
          } finally {
            loadPendingInvites();
          }
        };
        li.appendChild(retry);
      }

      // Revoke button.
      const revoke = document.createElement('button');
      revoke.type = 'button';
      revoke.className = 'team-view__pending-revoke';
      revoke.textContent = 'Revoke';
      revoke.onclick = async () => {
        revoke.disabled = true;
        try {
          await fetch('/api/invites/' + row.id + '/revoke', {
            method: 'POST',
            headers: {
              'X-CSRF-Token': state.csrfToken || '',
              'Content-Type': 'application/json',
            },
            body: JSON.stringify({ reason: 'inviter_revoked' }),
          });
        } finally {
          loadPendingInvites();
        }
      };
      li.appendChild(revoke);

      list.appendChild(li);
    }
  } catch (err) {
    wrap.hidden = true;
  }
}

// ----- M4.1 slice E — Team pulse -----
//
// The team-pulse panel renders three descriptive tiles plus an
// 8-week trend strip. The renderer is split from the fetcher so
// the filter dropdown (lead-only) can re-fetch and re-paint
// without disturbing the rest of the page.
//
// Vocabulary contract: the panel copy stays descriptive only.
// The static tripwire pins the full banned-token list at
// build time — see team_pulse_test.go.

state.teamPulse = {
  teamId: null,
};

// renderTeamPulse paints the panel from a teamPulseStub wire
// shape. Three sub-states drive the layout:
//
//   * needsTeammate=true  → empty-state copy, tiles hidden.
//   * noData=true         → "no pulse data yet" copy, tiles
//     hidden.
//   * otherwise           → three tiles, trend bars, filter
//     dropdown rendered for lead actors.
function renderTeamPulse(pulse) {
  const tiles = $('#team-view-pulse-tiles');
  const empty = $('#team-view-pulse-empty');
  const filterLabel = $('#team-view-pulse-filter-label');
  const filterSel = $('#team-view-pulse-filter');

  // Empty / sparse states.
  //
  // UX follow-up pass: the copy was friendlier-fied so a lead
  // reading "no team-wide vibe yet" doesn't have to know what
  // a privacy-threshold floor mechanic is. Two distinct shapes:
  //
  //   needsTeammate → no teammates assigned at all.
  //   noData       → teammates exist but the team-wide view
  //                  doesn't have enough replies yet. We
  //                  explicitly remind the reader that the
  //                  individual vibe checks STILL show on each
  //                  teammate's profile so the empty card
  //                  doesn't read as "nothing is happening."
  if (pulse.needsTeammate) {
    if (tiles) tiles.hidden = true;
    if (empty) {
      empty.textContent =
        "Add a teammate to this team to see the team-wide view. " +
        "Individual vibe checks still show on each teammate's profile.";
      empty.hidden = false;
    }
    if (filterLabel) filterLabel.hidden = true;
    return;
  }
  if (pulse.noData) {
    if (tiles) tiles.hidden = true;
    if (empty) {
      empty.textContent =
        "Team vibes need a few more replies before we show a team-wide view. " +
        "Individual vibe checks still show on each teammate's profile.";
      empty.hidden = false;
    }
    // Filter still hidden — there's nothing to filter to.
    if (filterLabel) filterLabel.hidden = true;
    return;
  }

  if (empty) empty.hidden = true;
  if (tiles) tiles.hidden = false;

  // Latest average tile.
  const avgEl = $('#team-view-pulse-average');
  const avgSub = $('#team-view-pulse-average-sub');
  if (avgEl) {
    if (pulse.latestAverageRating != null) {
      avgEl.textContent = (pulse.latestAverageRating).toFixed(1);
      if (avgSub) avgSub.textContent = 'out of 5';
    } else {
      avgEl.textContent = '—';
      if (avgSub) {
        // UX follow-up pass: replace the "privacy floor"
        // technical phrasing with a friendlier explanation
        // that doesn't surface the cohort-floor mechanic by
        // name. Reader-friendly: "not enough replies yet."
        avgSub.textContent = pulse.latestAverageSuppressed
          ? 'Not enough replies yet for a team-wide view.'
          : '';
      }
    }
  }

  // Response-rate tile.
  const rrEl = $('#team-view-pulse-response-rate');
  const rrSub = $('#team-view-pulse-response-rate-sub');
  if (rrEl) {
    const num = pulse.responseRateResponded || 0;
    const den = pulse.responseRateDenominator || 0;
    if (den > 0) {
      const pct = Math.round((num / den) * 100);
      rrEl.textContent = pct + '%';
      // UX follow-up pass: friendlier sub-copy — "vibe checks"
      // instead of the older per-week phrasing so the surface matches the
      // section's user-facing vocabulary.
      if (rrSub) rrSub.textContent = num + ' of ' + den + ' vibe checks replied';
    } else {
      rrEl.textContent = '—';
      // UX follow-up pass: soften the empty-window line.
      if (rrSub) rrSub.textContent = 'No vibe checks sent in this window yet.';
    }
  }

  // Trend strip.
  const trendEl = $('#team-view-pulse-trend');
  if (trendEl) {
    trendEl.innerHTML = '';
    const series = pulse.trendSeries || [];
    for (const w of series) {
      const bar = document.createElement('div');
      if (w.average > 0 && !w.suppressed) {
        bar.className = 'team-view__pulse-trend-bar';
        // Map 1..5 onto a fraction of the bar's height.
        const frac = Math.max(0, Math.min(1, w.average / 5));
        bar.style.height = Math.round(frac * 100) + '%';
        bar.title = 'Week of ' + w.weekStart + ' · ' + w.average.toFixed(1);
      } else if (w.suppressed) {
        bar.className = 'team-view__pulse-trend-bar team-view__pulse-trend-bar--suppressed';
        bar.style.height = '40%';
        // UX follow-up pass: friendlier tooltip — no "privacy
        // floor" / "suppressed value" technical phrasing.
        bar.title = 'Not enough replies yet for a team-wide view this week.';
      } else {
        bar.className = 'team-view__pulse-trend-bar team-view__pulse-trend-bar--empty';
        bar.title = 'No data for this week';
      }
      trendEl.appendChild(bar);
    }
  }

  // Lead-only filter dropdown.
  if (filterLabel && filterSel) {
    if (pulse.perMemberAvailable) {
      filterLabel.hidden = false;
      // Repopulate the dropdown from the wire options.
      filterSel.innerHTML = '';
      const allOpt = document.createElement('option');
      allOpt.value = '';
      allOpt.textContent = 'All team';
      filterSel.appendChild(allOpt);
      for (const o of (pulse.memberOptions || [])) {
        const opt = document.createElement('option');
        opt.value = o.personId;
        opt.textContent = o.displayName;
        filterSel.appendChild(opt);
      }
      // Preserve the current selection across re-renders.
      filterSel.value = pulse.memberFilterId || '';
    } else {
      filterLabel.hidden = true;
    }
  }
}

// wireTeamPulseFilter binds the filter dropdown to a GET
// /api/teams/{teamId}/pulse?memberId=... call that re-paints
// only the pulse panel. Idempotent — uses a dataset flag to
// avoid double-wiring across re-renders.
function wireTeamPulseFilter(teamId) {
  const sel = $('#team-view-pulse-filter');
  if (!sel) return;
  state.teamPulse.teamId = teamId;
  if (sel._teamPulseFilterWired) {
    sel._teamPulseFilterTeamId = teamId;
    return;
  }
  sel._teamPulseFilterWired = true;
  sel._teamPulseFilterTeamId = teamId;
  sel.addEventListener('change', async () => {
    const tid = sel._teamPulseFilterTeamId;
    if (!tid) return;
    const memberId = sel.value || '';
    let url = '/api/teams/' + encodeURIComponent(tid) + '/pulse';
    if (memberId) url += '?memberId=' + encodeURIComponent(memberId);
    try {
      const resp = await api('GET', url);
      renderTeamPulse(resp || {});
    } catch (e) {
      // Filter mismatch (e.g. teammate left between renders)
      // → fall back to All Team and refresh.
      console.warn('team pulse filter fetch failed; falling back', e);
      sel.value = '';
      try {
        const resp = await api('GET',
          '/api/teams/' + encodeURIComponent(tid) + '/pulse');
        renderTeamPulse(resp || {});
      } catch (_) {
        // Leave whatever's painted.
      }
    }
  });
}

// ----- M4.1 slice D — Kudos -----
//
// State for the kudos thread on the team page. Kept on the
// global state object so a re-render within /dashboard/team
// preserves the cursor without resetting "show more" pagination.
state.teamKudos = {
  teamId: null,
  posts: [],
  nextCursor: '',
  hasMore: false,
};

// populateKudosMentionOptions fills the <select> with one
// entry per CURRENT team member (lead + active contractors).
// The selected value is the personId; "" stays as the "No
// mention" option. The dropdown reflects the roster currently
// rendered, which means a contractor who left between renders
// is no longer mentionable — the server enforces the same
// check at write time, but the UI removes the option proactively.
function populateKudosMentionOptions(pod) {
  const sel = $('#team-view-kudos-mention');
  if (!sel) return;
  // Preserve the "No mention" leading option and append from
  // the live roster.
  sel.innerHTML = '';
  const noMention = document.createElement('option');
  noMention.value = '';
  noMention.textContent = 'No mention';
  sel.appendChild(noMention);
  for (const m of (pod.members || [])) {
    const opt = document.createElement('option');
    opt.value = m.personId;
    opt.textContent = m.displayName + (m.isLead ? ' (lead)' : '');
    sel.appendChild(opt);
  }
}

// wireKudosComposer binds the Post button + textarea to a POST
// /api/teams/{teamId}/kudos call. Idempotent — uses dataset
// flag to avoid double-wiring across re-renders.
function wireKudosComposer(teamId) {
  const btn = $('#team-view-kudos-post-btn');
  if (!btn) return;
  if (btn._kudosComposerWired) {
    btn._kudosComposerTeamId = teamId;
    return;
  }
  btn._kudosComposerWired = true;
  btn._kudosComposerTeamId = teamId;
  btn.addEventListener('click', async () => {
    const tid = btn._kudosComposerTeamId;
    if (!tid) return;
    const bodyEl = $('#team-view-kudos-body');
    const mentionEl = $('#team-view-kudos-mention');
    const errEl = $('#team-view-kudos-error');
    if (errEl) {
      errEl.hidden = true;
      errEl.textContent = '';
    }
    const bodyText = bodyEl ? bodyEl.value.trim() : '';
    if (!bodyText) {
      if (errEl) {
        errEl.textContent = 'Write something before posting.';
        errEl.hidden = false;
      }
      return;
    }
    const payload = { body: bodyText };
    if (mentionEl && mentionEl.value) {
      payload.mentionedPersonId = mentionEl.value;
    }
    btn.disabled = true;
    try {
      await api('POST', '/api/teams/' + encodeURIComponent(tid) + '/kudos', payload);
      // Reset the composer and re-fetch the thread so the new
      // post lands in newest-first order with its CanTombstone
      // flag from the server.
      if (bodyEl) bodyEl.value = '';
      if (mentionEl) mentionEl.value = '';
      await loadAndRenderKudos(tid);
    } catch (e) {
      if (errEl) {
        errEl.textContent = (e && (e.message || e.code)) || 'Could not post.';
        errEl.hidden = false;
      }
    } finally {
      btn.disabled = false;
    }
  });
}

// loadAndRenderKudos pulls page 1 of /api/teams/{teamId}/kudos
// and renders the thread. Pagination is "Load more" — the
// renderer keeps appending pages, never paginating away from
// the in-memory list.
async function loadAndRenderKudos(teamId, append) {
  if (!teamId) return;
  state.teamKudos.teamId = teamId;
  let url = '/api/teams/' + encodeURIComponent(teamId) + '/kudos';
  if (append && state.teamKudos.nextCursor) {
    url += '?cursor=' + encodeURIComponent(state.teamKudos.nextCursor);
  }
  let resp;
  try {
    resp = await api('GET', url);
  } catch (e) {
    console.warn('kudos: fetch failed', e);
    return;
  }
  const posts = resp.posts || [];
  if (append) {
    state.teamKudos.posts = state.teamKudos.posts.concat(posts);
  } else {
    state.teamKudos.posts = posts;
  }
  state.teamKudos.nextCursor = resp.nextCursor || '';
  state.teamKudos.hasMore = !!resp.hasMore;
  renderKudosThread();
}

function renderKudosThread() {
  const list = $('#team-view-kudos-thread');
  const emptyEl = $('#team-view-kudos-empty');
  const loadMore = $('#team-view-kudos-load-more');
  if (!list) return;
  list.innerHTML = '';
  const posts = state.teamKudos.posts || [];
  if (posts.length === 0) {
    if (emptyEl) emptyEl.hidden = false;
    if (loadMore) loadMore.hidden = true;
    return;
  }
  if (emptyEl) emptyEl.hidden = true;
  for (const p of posts) {
    list.appendChild(renderKudosPost(p));
  }
  if (loadMore) {
    if (state.teamKudos.hasMore) {
      loadMore.hidden = false;
      if (!loadMore._kudosLoadMoreWired) {
        loadMore._kudosLoadMoreWired = true;
        loadMore.addEventListener('click', () => {
          loadAndRenderKudos(state.teamKudos.teamId, true);
        });
      }
    } else {
      loadMore.hidden = true;
    }
  }
}

function renderKudosPost(p) {
  const li = document.createElement('li');
  li.className = 'team-view__kudos-post';
  li.dataset.kudosPostId = p.id;

  const head = document.createElement('div');
  head.className = 'team-view__kudos-post-head';

  const avatar = document.createElement('span');
  avatar.className = 'team-view__kudos-post-avatar';
  paintAvatar(avatar, p.authorDisplayName, p.authorProfilePhotoUrl);
  head.appendChild(avatar);

  const author = document.createElement('span');
  author.className = 'team-view__kudos-post-author';
  author.textContent = p.authorDisplayName || '—';
  head.appendChild(author);

  const t = document.createElement('span');
  t.className = 'team-view__kudos-post-time';
  t.textContent = formatRelativeTime(p.createdAt);
  head.appendChild(t);

  // Remove button: only when the server says we can.
  if (p.canTombstone && !p.redactedAt) {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'team-view__kudos-post-remove';
    btn.textContent = 'Remove';
    btn.addEventListener('click', async () => {
      // Confirm before tombstoning. window.confirm is a deliberate
      // micro-friction; the tombstone is irreversible at the
      // product layer.
      if (!window.confirm('Remove this whistle? It will be marked as removed for everyone on the team.')) {
        return;
      }
      btn.disabled = true;
      try {
        await api('DELETE',
          '/api/teams/' + encodeURIComponent(state.teamKudos.teamId) +
          '/kudos/' + encodeURIComponent(p.id));
        // Re-fetch the thread so the tombstone state is
        // authoritative from the server (CanTombstone flips
        // to false, body clears, redactedAt populates).
        await loadAndRenderKudos(state.teamKudos.teamId);
      } catch (e) {
        btn.disabled = false;
        console.warn('kudos: tombstone failed', e);
      }
    });
    head.appendChild(btn);
  }

  li.appendChild(head);

  const body = document.createElement('p');
  body.className = 'team-view__kudos-post-body';
  if (p.redactedAt) {
    body.classList.add('team-view__kudos-post-body--redacted');
    body.textContent = redactedKudosCopy(p.redactedReason);
  } else {
    appendKudosBodyText(body, p.body || '', p.mentionedDisplayName);
  }
  li.appendChild(body);
  return li;
}

// redactedKudosCopy maps a redacted_reason to the human stub.
// "author_deleted" → "[removed by author]"
// "lead_moderated" → "[removed by lead]"
// Anything else → "[removed]". The §6.5 design says the lead's
// moderation rationale is NOT surfaced on the thread; we only
// distinguish author vs. lead at the role level.
function redactedKudosCopy(reason) {
  if (reason === 'author_deleted') return '[removed by author]';
  if (reason === 'lead_moderated') return '[removed by lead]';
  return '[removed]';
}

// appendKudosBodyText writes the body text and, if a mention
// is present, surfaces the chip inline. We do NOT parse @-syntax
// inside the body — the mention is a structured field, not an
// inline marker. The chip renders before the body so the reader
// sees "→ @Name" cues at a glance.
function appendKudosBodyText(target, bodyText, mentionDisplayName) {
  if (mentionDisplayName) {
    const chip = document.createElement('span');
    chip.className = 'team-view__kudos-mention-chip';
    chip.textContent = '@' + mentionDisplayName;
    target.appendChild(chip);
    target.appendChild(document.createTextNode(' '));
  }
  target.appendChild(document.createTextNode(bodyText));
}

// formatRelativeTime returns a "2 days ago" style string for
// recent timestamps, falling back to the absolute date for
// anything older than 30 days. Local-aware: we don't try to
// format past the day-level — the goal is "did this just
// happen?" cues, not exact times.
function formatRelativeTime(iso) {
  if (!iso) return '';
  const t = new Date(iso);
  if (isNaN(t.getTime())) return iso;
  const diffMs = Date.now() - t.getTime();
  const diffMin = Math.floor(diffMs / 60000);
  if (diffMin < 1) return 'just now';
  if (diffMin < 60) return diffMin + ' min ago';
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return diffHr + 'h ago';
  const diffDay = Math.floor(diffHr / 24);
  if (diffDay < 30) return diffDay + ' day' + (diffDay === 1 ? '' : 's') + ' ago';
  // Absolute date for anything older than 30d.
  return t.toLocaleDateString();
}

function renderTeamRosterCard(member) {
  // The whole card navigates to the M4.2 bio. Implemented as a
  // <li> + role=link + click handler so the tripwire-banned
  // anchor synth ban (M2.3 source-chip safety) stays clean.
  // The destination is always an internal /dashboard/... path
  // built from the member's personId; we don't accept external
  // URLs here under any circumstance.
  const card = document.createElement('li');
  card.className = 'team-view__roster-card';
  if (member.isLead) {
    card.classList.add('team-view__roster-card--lead');
  }
  card.setAttribute('role', 'link');
  card.setAttribute('tabindex', '0');
  const dest = member.bioHref || ('/dashboard/contractors/' + member.personId + '/profile');
  // Internal-only navigation; explicitly reject anything that
  // doesn't start with /dashboard/ so a future server-side
  // change to bioHref can't smuggle a cross-origin URL into the
  // click handler.
  const safeDest = dest.startsWith('/dashboard/') ? dest : '/dashboard/team';
  card.addEventListener('click', () => {
    history.pushState({}, '', safeDest);
    init();
  });
  card.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      history.pushState({}, '', safeDest);
      init();
    }
  });

  const avatar = document.createElement('div');
  avatar.className = 'team-view__avatar';
  paintAvatar(avatar, member.displayName, member.profilePhotoUrl);
  card.appendChild(avatar);

  const body = document.createElement('div');
  body.className = 'team-view__roster-body';

  const name = document.createElement('div');
  name.className = 'team-view__roster-name';
  name.textContent = member.displayName || '—';
  body.appendChild(name);

  if (member.positionTitle) {
    const title = document.createElement('p');
    title.className = 'team-view__roster-sub';
    title.textContent = member.positionTitle;
    body.appendChild(title);
  }
  if (member.currentLocation) {
    const loc = document.createElement('p');
    loc.className = 'team-view__roster-sub';
    loc.textContent = member.currentLocation;
    body.appendChild(loc);
  }
  if (member.isLead) {
    const tag = document.createElement('span');
    tag.className = 'team-view__roster-tag';
    tag.textContent = 'Lead';
    body.appendChild(tag);
  }
  card.appendChild(body);
  return card;
}

document.addEventListener('DOMContentLoaded', init);
