'use strict';

const key = 'fleet-manager-admin-credential';
let credential = sessionStorage.getItem(key) || '';
let configETag = '';
let configOrg = '';
let configGeneration = 0;
let partnerOrg = '';
let createKind = '';
let createOrg = '';
let organizations = [];
let currentOrg = '';
// What an organization created without a setting gets, as this deployment decided; read on connect.
let deploymentDefaults = {allow_quesma_etl: false};
// Detail cells wait on a second request, so a reload must be able to tell a late answer from a
// current one and drop it.
let tableGeneration = 0;
const installDetailCells = new Map();
let installRecords = [];
const $ = (selector) => document.querySelector(selector);
const all = (selector, root = document) => [...root.querySelectorAll(selector)];
const expiryPicker = createExpiryPicker($('#create-dialog'));
let openHint = null;

function hideHint() {
  if (openHint?.matches(':popover-open')) openHint.hidePopover();
  openHint = null;
}

// Tooltips live in the browser's top layer, so revealing one never changes a
// table's overflow mode or resets its horizontal scroll position.
all('.hint').forEach((hint, index) => {
  const trigger = hint.querySelector('.hint-mark');
  const body = hint.querySelector('.hint-body');
  body.id = `hint-${index}`;
  trigger.setAttribute('aria-describedby', body.id);
  let hideTimer;
  const show = () => {
    clearTimeout(hideTimer);
    if (openHint !== body) hideHint();
    openHint = body;
    if (!body.matches(':popover-open')) body.showPopover();
    const anchor = trigger.getBoundingClientRect();
    const bounds = body.getBoundingClientRect();
    body.style.left = `${Math.max(8, Math.min(anchor.right - bounds.width, innerWidth - bounds.width - 8))}px`;
    body.style.top = `${Math.max(8, anchor.bottom + bounds.height + 16 <= innerHeight
      ? anchor.bottom + 8 : anchor.top - bounds.height - 8)}px`;
  };
  const scheduleHide = () => {
    hideTimer = setTimeout(() => {
      if (openHint === body && document.activeElement !== trigger) hideHint();
    }, 120);
  };
  hint.addEventListener('pointerenter', show);
  hint.addEventListener('pointerleave', scheduleHide);
  body.addEventListener('pointerenter', () => clearTimeout(hideTimer));
  body.addEventListener('pointerleave', scheduleHide);
  trigger.addEventListener('focus', show);
  trigger.addEventListener('blur', () => { if (openHint === body) hideHint(); });
  trigger.addEventListener('click', show);
});
document.addEventListener('scroll', hideHint, true);
window.addEventListener('resize', hideHint);
document.addEventListener('keydown', (event) => {
  if (event.key === 'Escape' && openHint) { event.preventDefault(); hideHint(); }
});

function show(id) {
  hideHint();
  ['login', 'organizations', 'dashboard'].forEach((name) => $('#' + name).classList.toggle('hidden', name !== id));
  // The masthead stays; only what an unauthenticated visitor has no use for goes away.
  $('#organization-controls').classList.toggle('hidden', id === 'login');
}

function selectView(id) {
  hideHint();
  all('nav button').forEach((button) => button.classList.toggle('active', button.dataset.view === id));
  all('.view').forEach((view) => view.classList.toggle('hidden', view.id !== id));
}

function rememberCredential(page) {
  sessionStorage.setItem(key, credential);
  show(page);
}

function disconnect() {
  tableGeneration++;
  configGeneration++;
  configETag = '';
  configOrg = '';
  partnerOrg = '';
  sessionStorage.removeItem(key);
  credential = '';
  organizations = [];
  currentOrg = '';
  $('#credential').value = '';
  $('#secret').textContent = '';
  if ($('#secret-dialog').open) $('#secret-dialog').close();
  show('login');
}

function toast(message) {
  const node = $('#toast');
  node.textContent = message;
  node.classList.add('show');
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => node.classList.remove('show'), 3500);
}

async function api(path, options = {}) {
  const headers = new Headers(options.headers || {});
  headers.set('Authorization', 'Bearer ' + credential);
  if (options.body) headers.set('Content-Type', 'application/json');
  const response = await fetch('/v1/admin' + path, {...options, headers, cache: 'no-store', credentials: 'omit'});
  if (!response.ok) {
    const body = (await response.text()).trim();
    let message = body;
    try { message = JSON.parse(body).error || body; } catch (_) { /* Non-admin proxy errors may be text. */ }
    const error = new Error(message || `Request failed (${response.status})`);
    error.status = response.status;
    throw error;
  }
  return response;
}

function orgPathFor(org, path) {
  return `/orgs/${encodeURIComponent(org)}${path}`;
}

function orgPath(path) {
  return orgPathFor(currentOrg, path);
}

function orgOptionLabel(org) {
  return org.display_name && org.display_name !== org.slug ? `${org.display_name} (${org.slug})` : org.slug;
}

function configBody(form) {
  const data = new FormData(form);
  const body = {
    age_recipients: data.getAll('recipients').map((value) => String(value).trim()).filter(Boolean),
    include_install_recipient: false,
    allow_quesma_etl: data.get('quesma-etl') === 'on',
    collection: collectionBody(form)
  };
  if (form.elements.display_name) body.display_name = String(data.get('display_name') || '').trim();
  const collector = form.elements.telemetry_collector_url;
  const value = form.elements['telemetry-enabled'].checked ? collector.value.trim() : '';
  if (value !== collector.dataset.initialValue) body.telemetry_collector_url = value;
  if (form.elements.analytics?.checked) body.analytics_identity = analyticsIdentity(form);
  // Only a configuration write checks source IDs; creating an organization takes none of this.
  const unverified = unverifiedSources(form);
  if (form.id === 'config-form' && unverified.length) body.unverified_sources = unverified;
  return body;
}

function analyticsIdentity(form) {
  try {
    const value = JSON.parse(form.elements.analytics_identity.value);
    if (value && typeof value === 'object' && !Array.isArray(value)) return value;
  } catch (_) { /* Reported below. */ }
  throw new Error('Paste the line that deploy.sh aws analytics-key printed');
}

function syncAnalytics(form) {
  const on = form.elements.analytics.checked;
  form.querySelector('[data-analytics-identity]').classList.toggle('hidden', !on);
  form.querySelector('[data-analytics-none]').classList.toggle('hidden', on);
  form.elements.analytics_identity.required = on;
  form.querySelector('[data-analytics-command]').textContent = `sh deploy.sh aws analytics-key ${form.elements.slug.value.trim() || 'acme'}`;
}

function syncTelemetry(form) {
  const enabled = form.elements['telemetry-enabled'].checked;
  const collector = form.elements.telemetry_collector_url;
  collector.disabled = !enabled;
  collector.required = enabled;
}

// The create form starts from the deployment's defaults, not from a state written into the page, so
// what the administrator sees ticked is what an organization would have got by saying nothing.
function resetOrganizationForm() {
  const form = $('#organization-form');
  form.reset();
  fillCollection(form, {});
  setRecipients(form, []);
  form.elements['quesma-etl'].checked = deploymentDefaults.allow_quesma_etl === true;
  const collector = form.elements.telemetry_collector_url;
  collector.value = deploymentDefaults.telemetry_collector_url || '';
  collector.dataset.initialValue = collector.value;
  form.elements['telemetry-enabled'].checked = collector.value !== '';
  syncTelemetry(form);
  syncQuesmaRecipient(form);
  syncAnalytics(form);
}

function fillConfig(config, author) {
  const form = $('#config-form');
  const org = config.organization || currentOrg;
  form.elements.display_name.value = config.display_name || org;
  const current = organizations.find((item) => item.slug === org);
  if (current) current.display_name = form.elements.display_name.value;
  const option = [...$('#org-select').options].find((item) => item.value === org);
  if (option) option.textContent = orgOptionLabel({slug: org, display_name: form.elements.display_name.value});
  setRecipients(form, config.age_recipients);
  form.elements['quesma-etl'].checked = config.allow_quesma_etl === true;
  syncQuesmaRecipient(form);
  const analytics = config.analytics_identity;
  form.querySelector('[data-analytics-status]').textContent = analytics
    ? `Uploads are also sealed to ${analytics.recipient}, whose private key is held under ${analytics.kms_key}. Set when the organization was created.`
    : 'None. A processor granted later opens uploads from then on, not the history, unless a custodian reseals it.';
  const collector = form.elements.telemetry_collector_url;
  collector.value = config.telemetry_collector_url || '';
  collector.dataset.initialValue = collector.value;
  form.elements['telemetry-enabled'].checked = collector.value !== '';
  syncTelemetry(form);
  fillCollection(form, config.collection, config.collection_error || '', config.authored_yaml || '');
  const by = author === 'administrator' || author === 'partner' ? `by ${author}`
    : author === 'unavailable' ? '(author unavailable)' : '(author unknown)';
  $('#config-time').textContent = config.updated_at ? `Updated ${new Date(config.updated_at).toLocaleString()} ${by}` : '';
  lockConfig(true);
}

// The stored recipients decide who can decrypt future uploads, so the form is
// read-only until an administrator asks to edit it.
function lockConfig(locked) {
  const form = $('#config-form');
  form.classList.toggle('locked', locked);
  all('input[type="text"],input:not([type]),textarea', form).forEach((field) => { field.readOnly = locked; });
  form.elements['quesma-etl'].disabled = locked;
  form.elements['telemetry-enabled'].disabled = locked;
  all('.add-recipient,.remove-recipient', form).forEach((button) => { button.disabled = locked; });
  // readOnly does not stop a number input, a select or a button, and Rebuild would arm an empty collection.
  all('input[type="number"],select,[data-add-source],[data-remove-source],[data-source-unreported],[data-rebuild-collection]', form).forEach((control) => { control.disabled = locked; });
  // An existing override's source stays fixed, as addCollectionSource made it.
  all('[data-collection-source]', form).forEach((row) => { if (row._source.id) row.querySelector('[data-source-id]').readOnly = true; });
  if (!locked) updateRecipientButtons(form.querySelector('[data-recipient-list]'));
  $('#edit-config').classList.toggle('hidden', !locked);
  $('#cancel-config').classList.toggle('hidden', locked);
  $('#apply-config').classList.toggle('hidden', locked);
}

function recipientRow(value = '') {
  const row = document.createElement('div');
  row.className = 'recipient-row';
  const input = document.createElement('input');
  input.name = 'recipients';
  input.required = true;
  input.placeholder = 'age1…';
  input.autocomplete = 'off';
  input.setAttribute('aria-label', 'Public age recipient');
  input.value = value;
  const remove = document.createElement('button');
  remove.type = 'button';
  remove.className = 'danger remove-recipient';
  remove.textContent = 'Remove';
  remove.addEventListener('click', () => {
    const list = row.parentElement;
    if (list.children.length <= 2) return;
    row.remove();
    updateRecipientButtons(list);
  });
  row.append(input, remove);
  return row;
}

function updateRecipientButtons(list) {
  const customerRows = all('.recipient-row:not(.quesma-recipient-row)', list);
  all('.remove-recipient', list).forEach((button) => { button.disabled = customerRows.length <= 2; });
}

function setRecipients(form, recipients) {
  const list = form.querySelector('[data-recipient-list]');
  const values = [...recipients];
  while (values.length < 2) values.push('');
  list.replaceChildren(...values.map(recipientRow));
  updateRecipientButtons(list);
}

function syncQuesmaRecipient(form) {
  const list = form.querySelector('[data-recipient-list]');
  const current = list.querySelector('.quesma-recipient-row');
  if (current) current.remove();
  if (!form.elements['quesma-etl'].checked) return;

  const row = document.createElement('div');
  row.className = 'recipient-row quesma-recipient-row';
  const input = document.createElement('input');
  input.readOnly = true;
  input.setAttribute('aria-label', 'Quesma ETL public age recipient');
  input.value = form.querySelector('.recipient-fieldset').dataset.quesmaEtlRecipient;
  row.append(input);
  list.append(row);
}

function resetConfigView() {
  const form = $('#config-form');
  form.reset();
  form._catalog = null;
  form.elements.display_name.value = '';
  setRecipients(form, []);
  form.elements['quesma-etl'].checked = false;
  syncQuesmaRecipient(form);
  form.querySelector('[data-analytics-status]').textContent = '';
  const collector = form.elements.telemetry_collector_url;
  collector.value = '';
  collector.dataset.initialValue = '';
  form.elements['telemetry-enabled'].checked = false;
  syncTelemetry(form);
  fillCollection(form, {});
  $('#config-time').textContent = '';
  lockConfig(true);
  $('#edit-config').disabled = true;
}

function resetPartnerView() {
  partnerOrg = '';
  $('#partner-status').textContent = 'Loading…';
  $('#revoke-partner').classList.add('hidden');
  $('#revoke-partner').disabled = true;
  $('#mint-partner').disabled = true;
  $('#mint-partner').dataset.replaces = '';
  $('#mint-partner').textContent = 'Create credential';
}

async function loadConfig() {
  const generation = ++configGeneration;
  const org = currentOrg;
  configETag = '';
  configOrg = '';
  $('#edit-config').disabled = true;
  const response = await api(orgPathFor(org, '/config'));
  const etag = response.headers.get('ETag') || '';
  const author = response.headers.get('Config-Updated-By');
  const config = await response.json();
  if (generation !== configGeneration || org !== currentOrg) return null;
  // What installs report they can collect feeds the source picker. Without it the form still works,
  // and a typed source ID is sent as unverified.
  const catalog = await api(orgPathFor(org, '/sources')).then((sources) => sources.json()).catch(() => null);
  if (generation !== configGeneration || org !== currentOrg) return null;
  $('#config-form')._catalog = catalog;
  configETag = etag;
  configOrg = org;
  fillConfig(config, author);
  $('#edit-config').disabled = false;
  return config;
}

async function connect() {
  try {
    const [defaultsResponse, orgsResponse] = await Promise.all([api('/defaults'), api('/orgs')]);
    deploymentDefaults = await defaultsResponse.json();
    resetOrganizationForm();
    organizations = await orgsResponse.json();
    if (organizations.length === 0) {
      rememberCredential('organizations');
      return;
    }
    selectOrganization(organizations[0].slug);
    await loadConfig();
    rememberCredential('dashboard');
  } catch (error) {
    disconnect();
    toast(error.status === 401 ? 'Credential was not accepted.' : error.message);
    return;
  }
  try { await loadTables(); } catch (error) { toast(`Connected, but fleet lists could not be loaded: ${error.message}`); }
}

function selectOrganization(slug) {
  tableGeneration++;
  configGeneration++;
  configETag = '';
  configOrg = '';
  currentOrg = slug;
  resetConfigView();
  resetPartnerView();
  renderGrants([], slug);
  renderInvites([], slug);
  renderInstalls([], slug);
  const select = $('#org-select');
  select.replaceChildren(...organizations.map((org) => {
    const option = document.createElement('option'); option.value = org.slug; option.textContent = orgOptionLabel(org); return option;
  }));
  select.value = slug;
}

function cell(row, value, className = '') {
  const node = row.insertCell();
  node.textContent = value || '—';
  if (className) node.className = className;
  return node;
}

function actionButton(label, handler) {
  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'danger-solid';
  button.textContent = label;
  button.addEventListener('click', async () => {
    if (!window.confirm(`${label} this item?`)) return;
    button.disabled = true;
    try { await handler(); } catch (error) { toast(error.message); } finally { button.disabled = false; }
  });
  return button;
}

// actionButton is for the destructive ones: it confirms and is styled as a warning. Naming is
// neither, and is undone by naming again.
function quietButton(label, handler) {
  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'quiet';
  button.textContent = label;
  button.addEventListener('click', async () => {
    button.disabled = true;
    try { await handler(); } catch (error) { toast(error.message); } finally { button.disabled = false; }
  });
  return button;
}

function emptyCell(row) {
  return row.insertCell();
}

function statusPill(text, revoked) {
  const node = document.createElement('span');
  // The word is the status; the class only lets a colour agree with it.
  node.className = `pill pill--${text.toLowerCase()}` + (revoked ? ' revoked' : '');
  node.textContent = text;
  return node;
}

async function mutate(org, path, message) {
  const generation = tableGeneration;
  await api(orgPathFor(org, path), {method: 'POST'});
  toast(message);
  if (generation === tableGeneration && org === currentOrg) await loadTables();
}

function renderGrants(records, org = currentOrg) {
  const body = $('#grants tbody'); body.replaceChildren();
  $('#grants .table-empty').classList.toggle('hidden', records.length > 0);
  records.forEach((record) => {
    const row = body.insertRow(); cell(row, record.id); cell(row, new Date(record.expires_at).toLocaleString());
    const revoked = Boolean(record.revoked_at); const expired = new Date(record.expires_at) <= new Date();
    emptyCell(row).append(statusPill(revoked ? 'Revoked' : expired ? 'Expired' : 'Active', revoked));
    const actions = emptyCell(row); if (!revoked) actions.append(actionButton('Revoke', () => mutate(org, `/grants/${encodeURIComponent(record.id)}/revoke`, 'Grant revoked')));
  });
}

function renderInvites(records, org = currentOrg) {
  const body = $('#invites tbody'); body.replaceChildren();
  $('#invites .table-empty').classList.toggle('hidden', records.length > 0);
  records.forEach((record) => {
    const row = body.insertRow(); cell(row, record.id); cell(row, new Date(record.expires_at).toLocaleString());
    let status = 'Active'; if (record.revoked_at) status = 'Revoked'; else if (record.spent_at) status = 'Spent'; else if (record.reserved_install_id) status = 'Reserved'; else if (new Date(record.expires_at) <= new Date()) status = 'Expired';
    emptyCell(row).append(statusPill(status, status === 'Revoked'));
    const actions = emptyCell(row);
    if (!record.revoked_at) actions.append(actionButton('Revoke', () => mutate(org, `/invites/${encodeURIComponent(record.id)}/revoke`, 'Invite revoked')));
    if (record.reserved_install_id && !record.spent_at) actions.append(actionButton('Release', () => mutate(org, `/invites/${encodeURIComponent(record.id)}/release`, 'Reservation released')));
  });
}

function stamp(value) {
  const date = new Date(value);
  return value && !Number.isNaN(date.valueOf()) ? date.toLocaleString() : '';
}

function renderInstalls(records, org = currentOrg) {
  installRecords = records;
  const body = $('#installs tbody'); body.replaceChildren();
  $('#installs .table-empty').classList.toggle('hidden', records.length > 0);
  installDetailCells.clear();
  records.forEach((record) => {
    const row = body.insertRow(); cell(row, record.install_id);
    const name = cell(row, ''), metadata = cell(row, '');
    cell(row, record.hostname); cell(row, record.platform);
    const os = cell(row, ''), booted = cell(row, '');
    cell(row, stamp(record.created_at));
    const config = cell(row, ''), vend = cell(row, ''), version = cell(row, '');
    const revoked = record.status === 'revoked', status = emptyCell(row); status.append(statusPill(record.status, revoked));
    installDetailCells.set(record.install_id, {name, metadata, os, booted, config, vend, version, status: revoked ? null : status});
    const actions = emptyCell(row);
    // A revoked install keeps its Name button: the objects it already wrote still want a label.
    actions.append(quietButton('Name', () => openRename(record.install_id, name.textContent)));
    actions.append(quietButton('Metadata', () => openMetadata(record.install_id)));
    if (!revoked) actions.append(actionButton('Revoke', () => mutate(org, `/installs/${encodeURIComponent(record.install_id)}/revoke`, 'Install revoked')));
  });
}

// One request per fleet, not per install, and off the critical path: the table is already on
// screen while this fills its detail columns in.
async function loadSeen(generation, org) {
  const records = await (await api(orgPathFor(org, '/installs/seen'))).json();
  if (generation !== tableGeneration || org !== currentOrg) return;
  records.forEach((record) => {
    const cells = installDetailCells.get(record.install_id);
    if (!cells) return;
    cells.os.textContent = record.os || '—';
    cells.booted.textContent = stamp(record.booted_at) || '—';
    cells.config.textContent = stamp(record.last_config_at) || '—';
    cells.vend.textContent = stamp(record.last_vend_at) || '—';
    cells.version.textContent = record.client_version || '—';
    const silent = cells.status && silentFor(record.last_seen_at, Date.now());
    if (silent) cells.status.append(' ', statusPill(silent, false));
  });
}

// Same shape as loadSeen, and separate from it: a name is written by an administrator and read
// from the install's own root, while telemetry is written by the shipper into control/.
async function loadTags(generation, org) {
  const records = await (await api(orgPathFor(org, '/installs/tags'))).json();
  if (generation !== tableGeneration || org !== currentOrg) return;
  records.forEach((record) => {
    const cells = installDetailCells.get(record.install_id);
    if (cells) {
      cells.name.textContent = record.name || '—';
      cells.metadata.textContent = metadataLabel(record.metadata);
    }
  });
}

async function loadPartner(generation, org) {
  let record = null;
  try { record = await (await api(orgPathFor(org, '/partner'))).json(); } catch (error) { if (error.status !== 404) throw error; }
  if (generation !== tableGeneration || org !== currentOrg) return;
  partnerOrg = org;
  const active = record && !record.revoked_at;
  $('#partner-status').textContent = !record ? 'No partner credential.'
    : active ? `Active since ${new Date(record.created_at).toLocaleString()}.`
      : `Revoked ${new Date(record.revoked_at).toLocaleString()}.`;
  $('#revoke-partner').classList.toggle('hidden', !active);
  $('#revoke-partner').disabled = !active;
  $('#mint-partner').disabled = false;
  $('#mint-partner').dataset.replaces = active ? 'true' : '';
  $('#mint-partner').textContent = active ? 'Replace credential' : 'Create credential';
}

async function loadTables() {
  const generation = ++tableGeneration;
  const org = currentOrg;
  const [grants, invites, installs] = await Promise.all(['/grants', '/invites', '/installs'].map(async (path) => (await api(orgPathFor(org, path))).json()));
  if (generation !== tableGeneration || org !== currentOrg) return;
  renderGrants(grants, org); renderInvites(invites, org); renderInstalls(installs, org);
  loadSeen(generation, org).catch((error) => {
    if (generation === tableGeneration && org === currentOrg) toast(`Install details unavailable: ${error.message}`);
  });
  loadTags(generation, org).catch((error) => {
    if (generation === tableGeneration && org === currentOrg) toast(`Install tags unavailable: ${error.message}`);
  });
  loadPartner(generation, org).catch((error) => {
    if (generation === tableGeneration && org === currentOrg) toast(`Partner credential unavailable: ${error.message}`);
  });
}

$('#login-form').addEventListener('submit', (event) => {
  event.preventDefault();
  const value = $('#credential').value.trim();
  // A partner credential reaches one organization's API and none of the deployment routes this UI starts from.
  if (value.startsWith('fmp1.')) { toast('Partner credentials are for the API only. The admin UI needs the administrator credential.'); return; }
  credential = value; connect();
});
$('#home').addEventListener('click', (event) => {
  if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  event.preventDefault();
  selectView('configuration');
  show(credential ? (currentOrg ? 'dashboard' : 'organizations') : 'login');
  window.scrollTo({top: 0, left: 0});
});
$('#logout').addEventListener('click', disconnect);
$('#org-select').addEventListener('change', async (event) => {
  const org = event.currentTarget.value;
  selectOrganization(org);
  try {
    await loadConfig();
    if (currentOrg !== org) return;
    await loadTables();
  } catch (error) {
    if (currentOrg === org) toast(error.message);
  }
});
$('#new-org').addEventListener('click', () => { $('#cancel-org').classList.toggle('hidden', organizations.length === 0); show('organizations'); });
$('#cancel-org').addEventListener('click', () => show('dashboard'));
$('#organization-form').addEventListener('submit', async (event) => {
  event.preventDefault();
  const form = event.currentTarget; const data = new FormData(form);
  try {
    const body = {...configBody(form), slug: String(data.get('slug')).trim(), display_name: String(data.get('display_name')).trim()};
    const response = await api('/orgs', {method: 'POST', body: JSON.stringify(body)});
    const org = await response.json(); organizations.push(org); organizations.sort((a, b) => a.slug.localeCompare(b.slug));
    selectOrganization(org.slug); resetOrganizationForm(); await loadConfig(); await loadTables(); show('dashboard'); toast('Organization created');
  } catch (error) { toast(error.message); }
});
$('#config-form').addEventListener('submit', async (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  if (form.classList.contains('locked') || !configETag || configOrg !== currentOrg) return;
  const org = configOrg;
  const etag = configETag;
  const generation = configGeneration;
  const button = $('#apply-config');
  button.disabled = true;
  try {
    await api(orgPathFor(org, '/config'), {method: 'PUT', headers: {'If-Match': etag}, body: JSON.stringify(configBody(form))});
    if (generation === configGeneration && org === currentOrg) await loadConfig();
    toast('Configuration applied');
  } catch (error) {
    toast(error.status === 412 ? 'Configuration changed elsewhere. Refresh and try again.' : error.message);
  } finally {
    button.disabled = false;
  }
});

$('#edit-config').addEventListener('click', () => {
  if (!configETag || configOrg !== currentOrg) return;
  lockConfig(false);
  $('#config-form').elements.display_name.focus();
});
$('#cancel-config').addEventListener('click', async () => { try { await loadConfig(); } catch (error) { toast(error.message); } });

all('nav button').forEach((button) => button.addEventListener('click', () => selectView(button.dataset.view)));

all('[data-create]').forEach((button) => button.addEventListener('click', () => {
  createKind = button.dataset.create;
  createOrg = currentOrg;
  $('#create-title').textContent = createKind === 'grants' ? 'Create grant' : 'Create invite';
  expiryPicker.reset(new Date(Date.now() + 24 * 60 * 60 * 1000));
  $('#create-dialog').showModal();
}));
all('[data-close-create]').forEach((button) => button.addEventListener('click', () => $('#create-dialog').close()));
$('#create-dialog').addEventListener('close', () => expiryPicker.close());

$('#organization-form').elements.analytics.addEventListener('change', (event) => syncAnalytics(event.target.form));
$('#organization-form').elements.slug.addEventListener('input', (event) => syncAnalytics(event.target.form));

all('[data-add-recipient]').forEach((button) => button.addEventListener('click', () => {
  const list = button.parentElement.querySelector('[data-recipient-list]');
  const row = recipientRow();
  list.append(row);
  updateRecipientButtons(list);
  row.querySelector('input').focus();
}));

let pendingQuesmaDisable = null;
function requestQuesmaDisable(checkbox) {
  pendingQuesmaDisable = checkbox;
  $('#disable-quesma-dialog').showModal();
}
all('input[name="quesma-etl"]').forEach((checkbox) => checkbox.addEventListener('change', () => {
  if (checkbox.checked) {
    syncQuesmaRecipient(checkbox.form);
    return;
  }
  checkbox.checked = true;
  requestQuesmaDisable(checkbox);
}));
all('input[name="telemetry-enabled"]').forEach((checkbox) => checkbox.addEventListener('change', () => {
  syncTelemetry(checkbox.form);
  if (checkbox.checked) checkbox.form.elements.telemetry_collector_url.focus();
}));
$('#keep-quesma-etl').addEventListener('click', () => { pendingQuesmaDisable = null; $('#disable-quesma-dialog').close(); });
$('#confirm-disable-quesma').addEventListener('click', () => {
  if (pendingQuesmaDisable) {
    pendingQuesmaDisable.checked = false;
    syncQuesmaRecipient(pendingQuesmaDisable.form);
  }
  pendingQuesmaDisable = null;
  $('#disable-quesma-dialog').close();
});

$('#create-dialog form').addEventListener('submit', async (event) => {
  event.preventDefault();
  const expiresAt = expiryPicker.value(); if (!expiresAt || !createOrg || createOrg !== currentOrg) return;
  const org = createOrg;
  const generation = tableGeneration;
  const button = $('#confirm-create'); button.disabled = true;
  try {
    const response = await api(orgPathFor(org, '/' + createKind), {method: 'POST', body: JSON.stringify({expires_at: expiresAt.toISOString()})});
    const result = await response.json();
    $('#create-dialog').close();
    showSecret(result.secret, true, org);
    if (generation === tableGeneration && org === currentOrg) await loadTables();
  } catch (error) { toast(error.message); } finally { button.disabled = false; }
});
function showSecret(secret, enrollment, org = currentOrg) {
  $('#secret-title').textContent = enrollment ? 'Enroll with this credential' : `Partner credential for ${org}`;
  $('#secret-note').textContent = enrollment ? 'Copy the command or secret now. They cannot be recovered after this dialog is closed.'
    : `Scoped to organization "${org}". Copy the secret now. It cannot be recovered after this dialog is closed.`;
  $('#secret').textContent = secret;
  $('#enroll-command').textContent = enrollment ? `quesma-shipper login --server ${location.origin} ${secret}` : '';
  $('#enroll-command-row').classList.toggle('hidden', !enrollment);
  $('#copy-command').classList.toggle('hidden', !enrollment);
  $('#secret-dialog').showModal();
}
$('#mint-partner').addEventListener('click', async (event) => {
  const button = event.currentTarget;
  if (!currentOrg || partnerOrg !== currentOrg) return;
  const org = partnerOrg;
  const generation = tableGeneration;
  const replaces = Boolean(button.dataset.replaces);
  if (replaces && !window.confirm(`Replace the partner credential for ${org}? The current one stops working immediately.`)) return;
  button.disabled = true;
  $('#revoke-partner').disabled = true;
  try {
    // Minting is refused while one is active, so a replacement revokes first.
    if (replaces) await api(orgPathFor(org, '/partner/revoke'), {method: 'POST'});
    const result = await (await api(orgPathFor(org, '/partner'), {method: 'POST'})).json();
    showSecret(result.secret, false, org);
    if (generation === tableGeneration && org === currentOrg) await loadTables();
  } catch (error) {
    toast(error.message);
    if (generation === tableGeneration && org === currentOrg) loadTables().catch(() => {});
  } finally {
    if (partnerOrg === currentOrg && org === currentOrg) {
      button.disabled = false;
      if (!$('#revoke-partner').classList.contains('hidden')) $('#revoke-partner').disabled = false;
    }
  }
});
$('#revoke-partner').addEventListener('click', async (event) => {
  if (!currentOrg || partnerOrg !== currentOrg) return;
  const org = partnerOrg;
  const generation = tableGeneration;
  if (!window.confirm(`Revoke the partner credential for ${org}? It stops working immediately.`)) return;
  const button = event.currentTarget; button.disabled = true;
  $('#mint-partner').disabled = true;
  try {
    await api(orgPathFor(org, '/partner/revoke'), {method: 'POST'});
    toast('Partner credential revoked');
    if (generation === tableGeneration && org === currentOrg) await loadTables();
  } catch (error) { toast(error.message); } finally {
    if (partnerOrg === currentOrg && org === currentOrg) {
      button.disabled = false;
      $('#mint-partner').disabled = false;
    }
  }
});
let renameInstall = null;
function openRename(installID, current) {
  renameInstall = {org: currentOrg, id: installID};
  $('#rename-install').textContent = installID;
  $('#rename-name').value = current === '—' ? '' : current;
  $('#rename-dialog').showModal();
  $('#rename-name').focus();
}
$('#confirm-rename').addEventListener('click', async (event) => {
  event.preventDefault();
  if (!renameInstall || renameInstall.org !== currentOrg) return;
  const target = renameInstall;
  const generation = tableGeneration;
  const input = $('#rename-name'); if (!input.reportValidity()) return;
  const button = event.currentTarget; button.disabled = true;
  try {
    await api(orgPathFor(target.org, `/installs/${encodeURIComponent(target.id)}/tags`), {method: 'PUT', body: JSON.stringify({name: input.value})});
    $('#rename-dialog').close();
    toast(input.value ? 'Install named' : 'Name cleared');
    if (generation === tableGeneration && target.org === currentOrg) await loadTables();
  } catch (error) { toast(error.message); } finally { button.disabled = false; }
});
$('#rename-dialog').addEventListener('close', () => { renameInstall = null; $('#rename-name').value = ''; });

$('#copy-secret').addEventListener('click', async () => { try { await navigator.clipboard.writeText($('#secret').textContent); toast('Secret copied'); } catch (error) { toast(`Copy failed: ${error.message}`); } });
$('#copy-command').addEventListener('click', async () => { try { await navigator.clipboard.writeText($('#enroll-command').textContent); toast('Command copied'); } catch (error) { toast(`Copy failed: ${error.message}`); } });
all('[data-copy-keygen]').forEach((button) => button.addEventListener('click', async () => { try { await navigator.clipboard.writeText(button.parentElement.querySelector('code').textContent); toast('Command copied'); } catch (error) { toast(`Copy failed: ${error.message}`); } }));
$('#close-secret').addEventListener('click', () => $('#secret-dialog').close());
$('#secret-dialog').addEventListener('close', () => { $('#secret').textContent = ''; $('#enroll-command').textContent = ''; });

function metadataLabel(metadata) {
  return Object.entries(metadata || {}).map(([key, value]) => `${key}: ${value}`).join('; ') || '—';
}

let metadataEdit = null;
function addMetadataField(key = '', value = '') {
  const row = document.createElement('div'); row.className = 'metadata-field';
  const keyLabel = document.createElement('label'); keyLabel.textContent = 'Key';
  const keyInput = document.createElement('input'); keyInput.value = key;
  keyInput.required = true; keyInput.pattern = '[a-z][a-z0-9_]{0,31}'; keyInput.maxLength = 32;
  keyInput.autocomplete = 'off'; keyLabel.append(keyInput);
  const valueLabel = document.createElement('label'); valueLabel.textContent = 'Value';
  const valueInput = document.createElement('input'); valueInput.value = value; valueInput.autocomplete = 'off';
  valueLabel.append(valueInput);
  row.append(keyLabel, valueLabel, quietButton('Remove', () => { row.remove(); updateMetadataButton(); }));
  $('#metadata-fields').append(row); updateMetadataButton();
}
function updateMetadataButton() {
  $('#add-metadata').disabled = $('#metadata-fields').children.length >= 16;
}
async function openMetadata(installID) {
  const org = currentOrg;
  const records = await (await api(orgPath('/installs/tags'))).json();
  if (currentOrg !== org) return;
  const original = records.find((record) => record.install_id === installID)?.metadata || {};
  metadataEdit = {org, installID, original};
  $('#metadata-install').textContent = installID; $('#metadata-error').textContent = '';
  $('#metadata-fields').replaceChildren();
  Object.entries(original).forEach(([key, value]) => addMetadataField(key, value));
  updateMetadataButton(); $('#metadata-dialog').showModal();
}
$('#add-metadata').addEventListener('click', () => addMetadataField());
all('[data-close-metadata]').forEach((button) => button.addEventListener('click', () => $('#metadata-dialog').close()));
$('#metadata-dialog').addEventListener('close', () => { metadataEdit = null; $('#metadata-fields').replaceChildren(); });
$('#metadata-form').addEventListener('submit', async (event) => {
  event.preventDefault();
  if (!metadataEdit || metadataEdit.org !== currentOrg) return;
  const edit = metadataEdit;
  const button = $('#save-metadata'); button.disabled = true;
  try {
    const entries = all('.metadata-field', $('#metadata-fields')).map((row) => all('input', row).map((input) => input.value));
    if (new Set(entries.map(([key]) => key)).size !== entries.length) throw new Error('Each metadata key must be unique.');
    if (entries.some(([, value]) => [...value].length > 256 || /\p{Cc}/u.test(value))) throw new Error('Values must have at most 256 characters and no control characters.');
    const updated = Object.fromEntries(entries), patch = Object.create(null);
    for (const [key, value] of entries) if (edit.original[key] !== value) patch[key] = value;
    for (const key of Object.keys(edit.original)) if (!Object.hasOwn(updated, key)) patch[key] = null;
    await api(`/orgs/${encodeURIComponent(edit.org)}/installs/${encodeURIComponent(edit.installID)}/metadata`, {method: 'PATCH', body: JSON.stringify({metadata: patch})});
    $('#metadata-dialog').close(); toast('Metadata saved'); await loadTables();
  } catch (error) { $('#metadata-error').textContent = error.message; } finally { button.disabled = false; }
});

let inventory = null;
$('#import-metadata').addEventListener('click', () => {
  inventory = {org: currentOrg, rows: [], results: []};
  $('#inventory-org').textContent = currentOrg; $('#inventory-error').textContent = '';
  $('#inventory-csv').value = ''; $('#inventory-file').value = '';
  $('#inventory-results').classList.add('hidden'); $('#retry-inventory').classList.add('hidden');
  $('#inventory-dialog').showModal();
});
all('[data-close-inventory]').forEach((button) => button.addEventListener('click', () => $('#inventory-dialog').close()));
$('#inventory-dialog').addEventListener('close', () => { inventory = null; });
$('#inventory-file').addEventListener('change', async (event) => {
  const file = event.currentTarget.files[0];
  if (!file) return;
  if (file.size > 1024 * 1024) { $('#inventory-error').textContent = 'Inventory files must be at most 1 MiB.'; return; }
  const session = inventory;
  try {
    const contents = await file.text();
    if (inventory === session) $('#inventory-csv').value = contents;
  } catch (error) { $('#inventory-error').textContent = error.message; }
});
function renderInventory() {
  const body = $('#inventory-results tbody'); body.replaceChildren();
  const used = new Set(inventory.results.filter((result) => result.status === 'imported').map((result) => result.install_id));
  inventory.results.forEach((result, index) => {
    const row = body.insertRow(); cell(row, index + 1);
    const source = inventory.rows[index]; cell(row, `${source.hostname}\n${metadataLabel(source.metadata)}`);
    cell(row, result.status === 'imported' ? `Imported: ${result.install_id}` : `${result.status}: ${result.message || ''}`);
    const choice = emptyCell(row);
    if (result.status === 'imported') return;
    const select = document.createElement('select'); select.dataset.inventoryRow = index;
    select.setAttribute('aria-label', `Install for inventory row ${index + 1}`);
    select.add(new Option('Skip row / select an install', ''));
    const candidates = new Set(result.candidates || []);
    [...installRecords].sort((a, b) => Number(candidates.has(b.install_id)) - Number(candidates.has(a.install_id))).forEach((install) => {
      if (used.has(install.install_id)) return;
      const option = new Option(`${install.hostname || 'No hostname'} — ${install.install_id} (${install.status})`, install.install_id);
      select.add(option);
    });
    choice.append(select);
  });
  $('#inventory-results').classList.remove('hidden');
  $('#retry-inventory').classList.toggle('hidden', inventory.results.every((result) => result.status === 'imported'));
}
async function submitInventory(retry) {
  const session = inventory;
  if (!session || session.org !== currentOrg) return;
  $('#run-inventory').disabled = true; $('#retry-inventory').disabled = true; $('#inventory-error').textContent = '';
  try {
    let indexes, rows;
    if (retry) {
      const selections = all('[data-inventory-row]').filter((select) => select.value);
      if (!selections.length) throw new Error('Select an install for at least one unresolved row.');
      indexes = selections.map((select) => Number(select.dataset.inventoryRow));
      rows = selections.map((select, i) => ({...session.rows[indexes[i]], install_id: select.value}));
    } else {
      if (new TextEncoder().encode($('#inventory-csv').value).length > 1024 * 1024) throw new Error('Inventory must be at most 1 MiB.');
      rows = parseInventoryCSV($('#inventory-csv').value);
      indexes = rows.map((_, index) => index);
    }
    const result = await (await api(`/orgs/${encodeURIComponent(session.org)}/installs/metadata/import`, {method: 'POST', body: JSON.stringify({rows})})).json();
    if (inventory !== session) return;
    if (!retry) { session.rows = rows; session.results = []; }
    result.results.forEach((entry, i) => { session.results[indexes[i]] = entry; });
    renderInventory(); await loadTables();
  } catch (error) {
    if (inventory === session) $('#inventory-error').textContent = error.message;
  } finally { $('#run-inventory').disabled = false; $('#retry-inventory').disabled = false; }
}
$('#run-inventory').addEventListener('click', () => submitInventory(false));
$('#retry-inventory').addEventListener('click', () => submitInventory(true));

all('[data-server]').forEach((node) => { node.textContent = location.origin; });
resetOrganizationForm();
if (credential) connect(); else show('login');
