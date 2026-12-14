'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return {promise, resolve, reject};
}

function classList(...initial) {
  const set = new Set(initial);
  return {
    contains: (name) => set.has(name),
    add: (...names) => names.forEach((n) => set.add(n)),
    remove: (...names) => names.forEach((n) => set.delete(n)),
    toggle: (name, force) => {
      const on = force === undefined ? !set.has(name) : Boolean(force);
      if (on) set.add(name); else set.delete(name);
      return on;
    },
  };
}

function createHarness(apiImpl) {
  const listeners = new Map();
  const makeNode = (id, extra = {}) => ({
    id,
    textContent: '',
    value: '',
    disabled: false,
    dataset: {},
    classList: classList(),
    addEventListener(type, fn) { listeners.set(`${id}:${type}`, fn); },
    replaceChildren(...children) { this.children = children; },
    ...extra,
  });

  const configForm = makeNode('#config-form', {
    classList: classList('locked'),
    elements: {
      display_name: {value: '', focus() {}},
      'quesma-etl': {checked: false, disabled: true},
      'telemetry-enabled': {checked: false, disabled: true},
      telemetry_collector_url: {value: '', dataset: {}},
    },
    reset() {},
    querySelector: () => ({textContent: ''}),
  });
  const orgSelect = makeNode('#org-select', {
    options: [],
    replaceChildren(...children) { this.options = children; },
  });
  const editConfig = makeNode('#edit-config');
  const applyConfig = makeNode('#apply-config');
  const cancelConfig = makeNode('#cancel-config');
  const configTime = makeNode('#config-time');
  const partnerStatus = makeNode('#partner-status');
  const revokePartner = makeNode('#revoke-partner', {classList: classList('hidden')});
  const mintPartner = makeNode('#mint-partner');
  const secretTitle = makeNode('#secret-title');
  const secretNote = makeNode('#secret-note');
  const secretValue = makeNode('#secret');
  const enrollCommand = makeNode('#enroll-command');
  const enrollCommandRow = makeNode('#enroll-command-row');
  const copyCommand = makeNode('#copy-command');
  const secretDialog = makeNode('#secret-dialog', {open: false, showModal() { this.open = true; }});

  const nodes = {
    '#config-form': configForm,
    '#org-select': orgSelect,
    '#edit-config': editConfig,
    '#apply-config': applyConfig,
    '#cancel-config': cancelConfig,
    '#config-time': configTime,
    '#partner-status': partnerStatus,
    '#revoke-partner': revokePartner,
    '#mint-partner': mintPartner,
    '#secret-title': secretTitle,
    '#secret-note': secretNote,
    '#secret': secretValue,
    '#enroll-command': enrollCommand,
    '#enroll-command-row': enrollCommandRow,
    '#copy-command': copyCommand,
    '#secret-dialog': secretDialog,
  };

  let lastRecipients = [];
  const toasts = [];
  const sandbox = {
    organizations: [
      {slug: 'org-a', display_name: 'Acme'},
      {slug: 'org-b', display_name: 'Acme'},
      {slug: 'org-c', display_name: 'org-c'},
    ],
    currentOrg: '',
    configETag: '',
    configOrg: '',
    configGeneration: 0,
    tableGeneration: 0,
    partnerOrg: '',
    location: {origin: 'https://fleet.example'},
    window: {confirm: () => true},
    document: {createElement: () => ({value: '', textContent: ''})},
    $: (selector) => nodes[selector],
    all: () => [],
    setRecipients(_form, values) { lastRecipients = [...values]; },
    updateRecipientButtons() {},
    syncQuesmaRecipient() {},
    syncTelemetry() {},
    fillCollection() {},
    renderGrants() {},
    renderInvites() {},
    renderInstalls() {},
    loadTables: async () => {},
    configBody: () => ({age_recipients: [...lastRecipients]}),
    toast: (msg) => toasts.push(msg),
    api: apiImpl,
  };

  vm.createContext(sandbox);
  const source = fs.readFileSync(path.join(__dirname, '../src/admin-ui/app.js'), 'utf8');
  const slice = (startMarker, endMarker) => {
    const start = source.indexOf(startMarker);
    const end = source.indexOf(endMarker, start);
    assert.ok(start >= 0 && end > start, `missing slice ${startMarker} .. ${endMarker}`);
    return source.slice(start, end);
  };
  vm.runInContext(slice('function orgPathFor(', 'function configBody('), sandbox);
  vm.runInContext(slice('function fillConfig(', 'function recipientRow('), sandbox);
  vm.runInContext(slice('function resetConfigView(', 'async function connect('), sandbox);
  vm.runInContext(slice('function selectOrganization(', 'function cell('), sandbox);
  vm.runInContext(slice('async function loadPartner(', 'async function loadTables('), sandbox);
  vm.runInContext(slice("$('#config-form').addEventListener('submit'", "$('#cancel-config').addEventListener"), sandbox);
  vm.runInContext(slice('function showSecret(', 'let renameInstall ='), sandbox);

  return {
    sandbox, nodes, listeners, toasts,
    getRecipients: () => lastRecipients,
  };
}

test('out-of-order config loads during org switch never apply stale org recipients or ETag', async () => {
  const orgAConfig = deferred();
  const orgASources = deferred();
  const orgBConfig = deferred();
  const orgBSources = deferred();
  const calls = [];

  const harness = createHarness(async (reqPath, options) => {
    calls.push({path: reqPath, options});
    if (reqPath === '/orgs/org-a/config') return orgAConfig.promise;
    if (reqPath === '/orgs/org-a/sources') return orgASources.promise;
    if (reqPath === '/orgs/org-b/config') return orgBConfig.promise;
    if (reqPath === '/orgs/org-b/sources') return orgBSources.promise;
    if (options?.method === 'PUT') return {headers: new Map(), json: async () => ({})};
    throw new Error(`unexpected ${reqPath}`);
  });

  harness.sandbox.selectOrganization('org-a');
  const loadA = harness.sandbox.loadConfig();

  // Switch to org-b while org-a's /config request is still in flight.
  harness.sandbox.selectOrganization('org-b');
  assert.equal(harness.nodes['#edit-config'].disabled, true);
  assert.equal(harness.sandbox.configETag, '');
  assert.equal(harness.sandbox.configOrg, '');

  const loadB = harness.sandbox.loadConfig();
  orgBConfig.resolve({
    headers: new Map([['ETag', '"etag-b"'], ['Config-Updated-By', 'administrator']]),
    json: async () => ({organization: 'org-b', display_name: 'Acme', age_recipients: ['age1b1', 'age1b2'], updated_at: '2026-11-03T12:00:00Z'}),
  });
  orgBSources.resolve({json: async () => ({sources: [{id: 'b-src'}]})});
  await loadB;

  assert.equal(harness.sandbox.configETag, '"etag-b"');
  assert.equal(harness.sandbox.configOrg, 'org-b');
  assert.deepEqual(harness.getRecipients(), ['age1b1', 'age1b2']);
  assert.equal(harness.nodes['#edit-config'].disabled, false);

  // Now org-a finishes late: it must be ignored completely.
  orgAConfig.resolve({
    headers: new Map([['ETag', '"etag-a"'], ['Config-Updated-By', 'administrator']]),
    json: async () => ({organization: 'org-a', display_name: 'Acme', age_recipients: ['age1a1', 'age1a2'], updated_at: '2026-11-03T12:00:00Z'}),
  });
  orgASources.resolve({json: async () => ({sources: [{id: 'a-src'}]})});
  assert.equal(await loadA, null);

  assert.equal(harness.sandbox.configETag, '"etag-b"');
  assert.equal(harness.sandbox.configOrg, 'org-b');
  assert.deepEqual(harness.getRecipients(), ['age1b1', 'age1b2']);
  assert.deepEqual(harness.nodes['#config-form']._catalog, {sources: [{id: 'b-src'}]});
});

test('org switch clears and locks config form so a failed load cannot submit stale data', async () => {
  const puts = [];
  const harness = createHarness(async (reqPath, options) => {
    if (options?.method === 'PUT') {
      puts.push({reqPath, options});
      return {headers: new Map(), json: async () => ({})};
    }
    if (reqPath === '/orgs/org-a/config') {
      return {
        headers: new Map([['ETag', '"etag-a"'], ['Config-Updated-By', 'administrator']]),
        json: async () => ({organization: 'org-a', display_name: 'Acme', age_recipients: ['age1a1', 'age1a2'], updated_at: '2026-11-03T12:00:00Z'}),
      };
    }
    if (reqPath === '/orgs/org-a/sources') return {json: async () => null};
    throw new Error('backend unavailable');
  });

  harness.sandbox.selectOrganization('org-a');
  await harness.sandbox.loadConfig();
  harness.listeners.get('#edit-config:click')();
  assert.equal(harness.nodes['#config-form'].classList.contains('locked'), false);

  // Switch while editing: form is immediately re-locked, cleared, and org-select disambiguates slugs.
  harness.sandbox.selectOrganization('org-b');
  assert.equal(harness.nodes['#config-form'].classList.contains('locked'), true);
  assert.equal(harness.nodes['#edit-config'].disabled, true);
  assert.deepEqual(harness.getRecipients(), []);
  assert.deepEqual(
    harness.nodes['#org-select'].options.map((o) => o.textContent),
    ['Acme (org-a)', 'Acme (org-b)', 'org-c'],
  );

  await assert.rejects(() => harness.sandbox.loadConfig(), /backend unavailable/);
  harness.listeners.get('#edit-config:click')();
  assert.equal(harness.nodes['#config-form'].classList.contains('locked'), true);
  await harness.listeners.get('#config-form:submit')({
    preventDefault() {},
    currentTarget: harness.nodes['#config-form'],
  });
  assert.equal(puts.length, 0);
});

test('partner controls reset on org switch and replacement binds both calls and secret dialog to one org', async () => {
  const revokeDeferred = deferred();
  const requests = [];
  const harness = createHarness(async (reqPath, options) => {
    requests.push({reqPath, method: options?.method || 'GET'});
    if (reqPath === '/orgs/org-a/partner' && !options?.method) {
      return {json: async () => ({created_at: '2026-11-03T12:00:00Z'})};
    }
    if (reqPath === '/orgs/org-a/partner/revoke') return revokeDeferred.promise;
    if (reqPath === '/orgs/org-a/partner' && options?.method === 'POST') {
      return {json: async () => ({secret: 'fmp1.secret-for-a'})};
    }
    throw new Error(`unexpected ${reqPath}`);
  });

  harness.sandbox.selectOrganization('org-a');
  assert.equal(harness.nodes['#mint-partner'].disabled, true);
  assert.equal(harness.nodes['#revoke-partner'].disabled, true);

  await harness.sandbox.loadPartner(harness.sandbox.tableGeneration, 'org-a');
  assert.equal(harness.nodes['#mint-partner'].disabled, false);
  assert.equal(harness.nodes['#mint-partner'].dataset.replaces, 'true');

  // Begin replacing org-a's partner credential, then switch to org-b mid-flight.
  const replacePromise = harness.listeners.get('#mint-partner:click')({
    currentTarget: harness.nodes['#mint-partner'],
  });
  harness.sandbox.selectOrganization('org-b');
  assert.equal(harness.nodes['#mint-partner'].disabled, true);
  assert.equal(harness.nodes['#revoke-partner'].classList.contains('hidden'), true);

  revokeDeferred.resolve({json: async () => ({})});
  await replacePromise;

  assert.deepEqual(requests, [
    {reqPath: '/orgs/org-a/partner', method: 'GET'},
    {reqPath: '/orgs/org-a/partner/revoke', method: 'POST'},
    {reqPath: '/orgs/org-a/partner', method: 'POST'},
  ]);
  assert.equal(harness.nodes['#secret-title'].textContent, 'Partner credential for org-a');
  assert.match(harness.nodes['#secret-note'].textContent, /org-a/);
});
