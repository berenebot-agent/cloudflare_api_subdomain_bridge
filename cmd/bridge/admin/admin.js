'use strict';

const $ = id => document.getElementById(id);
const field = (form, name) => form.elements.namedItem(name);
const labels = { dns: 'DNS', workers: 'Workers', tunnels: 'Tunnels', email: 'Email Routing' };
const services = { dns: 'DNS', worker: 'Workers', worker_route: 'Workers', tunnel: 'Tunnels', tunnel_host: 'Tunnels', tunnel_dns: 'Tunnels', email_rule: 'Email Routing' };
const resourceKinds = { dns: 'DNS record', worker: 'Worker', worker_route: 'Route', tunnel: 'Tunnel', tunnel_host: 'Hostname', tunnel_dns: 'Tunnel DNS', email_rule: 'Email rule' };
const state = { csrf: '', settings: null, configured: false, discoveryRun: false, editing: null, editingDomain: '', zones: [], timezoneDetected: false };
const editor = $('editor');
const keyReveal = $('key-reveal');
const confirmation = $('confirmation');
const settingsForm = $('settings-form');
const connectionForm = settingsForm;
let previousRefresh = '';

function el(tag, text, className) {
  const node = document.createElement(tag);
  if (text != null) node.textContent = text;
  if (className) node.className = className;
  return node;
}

function button(label, action, className) {
  const node = el('button', label, className);
  node.type = 'button';
  node.addEventListener('click', () => run(node, action));
  return node;
}

async function api(path, method = 'GET', data) {
  const headers = {};
  if (method !== 'GET') headers['X-Bridge-Admin'] = state.csrf || 'login';
  if (data !== undefined) headers['Content-Type'] = 'application/json';
  const response = await fetch('/admin/api' + path, {
    method, headers, body: data === undefined ? undefined : JSON.stringify(data), cache: 'no-store'
  });
  const result = await response.json();
  if (!response.ok) {
    if (response.status === 401 && path !== '/login') showLogin();
    throw new Error(result.error || 'Request failed.');
  }
  return result;
}

function message(text, failed = false) {
  $('notice').textContent = text;
  $('notice').classList.toggle('error', failed);
  $('notice').hidden = !text;
}

async function run(control, action, inlineError) {
  if (control.disabled) return;
  control.disabled = true;
  if (inlineError) inlineError.textContent = '';
  try {
    await action();
  } catch (error) {
    if (inlineError) inlineError.textContent = error.message;
    else message(error.message, true);
  } finally {
    control.disabled = false;
  }
}

function submit(form, callback, inlineError) {
  form.addEventListener('submit', event => {
    event.preventDefault();
    run(form.querySelector('button:not([type])'), () => callback(new FormData(form)), inlineError);
  });
}

function showLogin() {
  state.csrf = '';
  state.settings = null;
  for (const id of ['header-actions', 'navigation', 'clients', 'settings']) $(id).hidden = true;
  $('client-list').replaceChildren();
  $('saved-token').replaceChildren();
  settingsForm.reset();
  state.discoveryRun = false;
  $('connection-choice').hidden = true;
  $('discovery').hidden = true;
  $('connection-feedback').replaceChildren();
  $('settings-error').textContent = '';
  editor.close();
  keyReveal.close();
  confirmation.close();
  $('login').hidden = false;
  field($('login-form'), 'username').focus();
}

function showPage(page, session) {
  const url = '/admin/' + page;
  if (location.pathname !== url) history.replaceState(null, '', url);
  for (const id of ['clients', 'settings']) $(id).hidden = id !== page;
  for (const link of $('navigation').querySelectorAll('a')) {
    if (link.getAttribute('href') === url) link.setAttribute('aria-current', 'page');
    else link.removeAttribute('aria-current');
  }
  if (session?.apiPort) {
    const docs = new URL('/docs', location.origin);
    docs.port = session.apiPort;
    $('api-docs').href = docs.href;
  }
}

async function openSession(session) {
  state.csrf = session.csrf;
  state.configured = session.configured;
  $('login').hidden = true;
  $('header-actions').hidden = false;
  $('navigation').hidden = false;
  const page = location.pathname.endsWith('/settings') || !state.configured ? 'settings' : 'clients';
  showPage(page, session);
  await readStatus(true);
  if (page === 'clients') await showClients();
}

submit($('login-form'), async form => {
  const session = await api('/login', 'POST', Object.fromEntries(form));
  $('login-form').reset();
  message('');
  await openSession(session);
});

$('logout').addEventListener('click', () => run($('logout'), async () => {
  await api('/logout', 'POST');
  history.replaceState(null, '', '/admin');
  message('');
  showLogin();
}));

async function copy(text) {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      return;
    } catch {
      // Some browsers deny asynchronous clipboard access.
    }
  }
  const area = el('textarea');
  area.value = text;
  area.setAttribute('aria-label', 'Text to copy');
  document.body.append(area);
  area.select();
  try {
    if (!document.execCommand('copy')) throw new Error('Clipboard unavailable. Reveal and select the value to copy it.');
  } finally {
    area.remove();
  }
}

function secretControls(label, endpoint) {
  const row = el('div', null, 'secret');
  const input = el('input');
  input.type = 'password';
  input.readOnly = true;
  input.autocomplete = 'off';
  input.value = '••••••••••••••••';
  input.setAttribute('aria-label', label);
  row.append(el('span', label, 'secret-label'), input);
  const reveal = button('Reveal', async () => {
    if (input.type === 'text') {
      input.type = 'password';
      input.value = '••••••••••••••••';
      reveal.textContent = 'Reveal';
    } else {
      input.value = (await api(endpoint)).secret;
      input.type = 'text';
      reveal.textContent = 'Hide';
    }
    reveal.setAttribute('aria-label', reveal.textContent + ' ' + label);
  });
  const copyButton = button('Copy', async () => {
    const { secret } = await api(endpoint);
    await copy(secret);
    message(label + ' copied.');
  });
  reveal.setAttribute('aria-label', 'Reveal ' + label);
  copyButton.setAttribute('aria-label', 'Copy ' + label);
  row.append(reveal, copyButton);
  return row;
}

function badge(text, tone) {
  const node = el('span', text, 'status');
  node.dataset.tone = tone;
  return node;
}

function displayDate(value) {
  if (!value || value.startsWith('0001-')) return 'Never';
  const zone = state.settings?.timezone;
  return new Date(value).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short', ...(zone ? { timeZone: zone } : {}) });
}

function browserTimezone() {
  try {
    const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
    return zone && validZoneName(zone) ? zone : '';
  } catch {
    return '';
  }
}

// Mirrors validTimezone in admin.go so a browser zone the server would reject
// is never offered or auto-selected.
function validZoneName(name) {
  return /^[A-Za-z0-9/_.+-]{1,64}$/.test(name) && !/^local$/i.test(name);
}

function timezoneOptions(select) {
  const browser = browserTimezone();
  let zones;
  try {
    zones = Intl.supportedValuesOf('timeZone');
  } catch {
    zones = ['Europe/London', 'Europe/Berlin', 'America/New_York', 'America/Chicago', 'America/Denver', 'America/Los_Angeles', 'Asia/Kolkata', 'Asia/Shanghai', 'Asia/Tokyo', 'Australia/Sydney', 'Pacific/Auckland'];
  }
  // Intl.supportedValuesOf omits bare UTC, and the stored default is UTC.
  if (!zones.includes('UTC')) zones.unshift('UTC');
  if (browser && !zones.includes(browser)) zones.push(browser);
  select.replaceChildren(...zones.map(zone => new Option(zone === browser ? zone + ' (this browser)' : zone, zone)));
}

// The server stores one preferences document, so the time zone is detected
// from the browser until an operator saves an explicit choice.
function detectTimezone(hasSaved) {
  const select = field(settingsForm, 'timezone');
  const browser = browserTimezone();
  if (hasSaved || !browser) return;
  if (![...select.options].some(option => option.value === browser)) select.add(new Option(browser, browser));
  select.value = browser;
  state.timezoneDetected = true;
}

function timezoneNote() {
  $('timezone-note').textContent = state.timezoneDetected
    ? 'Detected from this browser. Save settings to keep it.'
    : 'Used for server log timestamps and times shown in this console.';
}

function bytes(size) {
  return size < 1024 ? size + ' B' : (size / 1024).toLocaleString(undefined, { maximumFractionDigits: 1 }) + ' KiB';
}

async function readStatus(fill = false, statusOnly = false) {
  const data = await api(statusOnly ? '/settings/status' : '/settings');
  if (data.settings) state.settings = data.settings;
  state.configured = data.configured;
  if (fill && data.legacy) message(data.legacy, true);
  const connection = data.configured ? data.refresh.connection || 'Configured' : 'Cloudflare not configured';
  $('connection-status').textContent = connection;
  $('connection-status').dataset.tone = connection === 'Connected' ? 'good' : 'attention';
  $('refresh-status').replaceChildren(
    el('p', data.refresh.state || 'Waiting for refresh'),
    el('p', 'Last successful refresh · ' + displayDate(data.refresh.lastSuccess), 'hint'),
    el('p', data.refresh.error, 'error')
  );
  if (data.settings) {
    $('activity-stats').replaceChildren(
      el('dt', 'Activity records'), el('dd', data.activityCount),
      el('dt', 'Estimated activity storage'), el('dd', bytes(data.activityBytes)),
      el('dt', 'Actual database size including WAL'), el('dd', bytes(data.databaseBytes))
    );
  }
  if (fill) {
    const { cloudflare: cf, interval, retention } = data.settings;
    for (const key of ['account', 'zone', 'domain']) field(connectionForm, key).value = cf[key];
    $('saved-token').replaceChildren();
    if (data.configured) $('saved-token').append(secretControls('Saved API token', '/settings/token'));
    field(settingsForm, 'interval').value = interval;
    field(settingsForm, 'retention').value = retention;
    const timezone = field(settingsForm, 'timezone');
    const savedZone = data.settings.timezone || 'UTC';
    if (![...timezone.options].some(option => option.value === savedZone)) timezone.add(new Option(savedZone, savedZone));
    timezone.value = savedZone;
    state.timezoneDetected = false;
    $('connection-note').textContent = data.configured
      ? 'Leave the token field empty to keep the saved token.'
      : state.discoveryRun
        ? 'Pick a zone from the dropdowns, or enter the IDs manually — either way works.'
        : 'Enter your API token, then discover your account and zone.';
    $('connection-choice').hidden = !data.configured && !state.discoveryRun;
    // A configured bridge shows just its saved details: the discovery
    // dropdowns only join in once the operator actually runs discovery.
    if (!state.discoveryRun) $('discovery').hidden = true;
    syncDiscoveryChoice();
    syncConnectionRequired();
  }
  if (data.settings) detectTimezone(fill && Boolean(data.settings.timezoneSet));
  timezoneNote();
  $('test-connection').disabled = !data.configured;
  $('test-connection-actions').hidden = !data.configured;
  $('refresh-now').disabled = !data.configured || ['Refreshing', 'Queued'].includes(data.refresh.state);
  if (previousRefresh !== data.refresh.state && !['Refreshing', 'Queued'].includes(data.refresh.state)) {
    for (const panel of document.querySelectorAll('details[data-resource-id][open]')) {
      await showResources(panel.dataset.resourceId, panel.querySelector('.detail-body'));
    }
  }
  previousRefresh = data.refresh.state;
}

function choices(select, items, placeholder, current) {
  select.replaceChildren(new Option(placeholder, ''));
  for (const item of items) select.add(new Option(item.name + ' · ' + item.id, item.id));
  select.value = items.some(item => item.id === current) ? current : '';
}

function updateZones(current) {
  const account = $('accounts').value;
  const zones = account ? state.zones.filter(zone => zone.account?.id === account) : state.zones;
  choices($('zones'), zones, 'Select a zone', current);
}

function discoveryFeedback(result, fallback) {
  const lines = result.warnings?.length ? result.warnings : [fallback];
  $('connection-feedback').replaceChildren(...lines.filter(Boolean).map(text => el('p', text)));
}

function discoverConnection() {
  return run($('discover'), async () => {
    const token = field(connectionForm, 'token').value.trim();
    const { accounts, zones, warnings } = await api('/settings/discover', 'POST', { token });
    if (token !== field(connectionForm, 'token').value.trim()) return;
    state.discoveryRun = true;
    $('connection-choice').hidden = false;
    $('connection-note').textContent = 'Pick a zone from the dropdowns, or enter the IDs manually — either way works.';
    syncConnectionRequired();
    state.zones = zones || [];
    const list = accounts || [];
    choices($('accounts'), list, 'Select an account', field(connectionForm, 'account').value);
    if (list.length === 1 && !field(connectionForm, 'account').value) $('accounts').value = list[0].id;
    if ($('accounts').value) field(connectionForm, 'account').value = $('accounts').value;
    updateZones(field(connectionForm, 'zone').value);
    if (state.zones.length === 1 && !field(connectionForm, 'zone').value) {
      $('zones').value = state.zones[0].id;
      $('zones').dispatchEvent(new Event('change'));
    }
    $('discovery').hidden = !list.length && !state.zones.length;
    syncDiscoveryChoice();
    discoveryFeedback({ warnings }, 'Discovery complete.');
  }, $('connection-feedback'));
}

// The "or" divider only makes sense while both routes are on show: if
// discovery found nothing, the manual panel stands alone without it.
// Its wording adapts too — as the sole panel it holds the saved
// connection, not a fallback for a failed discovery.
function syncDiscoveryChoice() {
  const both = !$('discovery').hidden;
  document.querySelector('.choice-or').hidden = !both;
  $('manual-title').textContent = both ? 'Enter the details manually' : 'Connection details';
  $('manual-hint').textContent = both
    ? 'Only needed if discovery can\'t see your zone. You can find these on the zone\'s overview page in the Cloudflare dashboard.'
    : 'Edit these directly, or use Discover accounts and zones above to pick from your account instead.';
}

$('discover').addEventListener('click', discoverConnection);
field(connectionForm, 'token').addEventListener('change', event => {
  if (event.target.value.trim().length >= 16) discoverConnection();
});

$('accounts').addEventListener('change', () => {
  field(connectionForm, 'account').value = $('accounts').value;
  field(connectionForm, 'zone').value = '';
  field(connectionForm, 'domain').value = '';
  updateZones('');
});

$('zones').addEventListener('change', () => {
  const zone = state.zones.find(item => item.id === $('zones').value);
  if (!zone) return;
  field(connectionForm, 'zone').value = zone.id;
  field(connectionForm, 'domain').value = zone.name;
  if (zone.account?.id) {
    $('accounts').value = zone.account.id;
    field(connectionForm, 'account').value = zone.account.id;
  }
});

async function saveConnection(form) {
  const saving = !state.configured;
  const result = await api('/settings/connection', 'PUT', {
    token: form.get('token'), account: form.get('account'), zone: form.get('zone'), domain: form.get('domain')
  });
  field(connectionForm, 'token').value = '';
  $('connection-choice').hidden = true;
  state.configured = true;
  // Saving settles the choice: back to the single pre-filled details panel.
  state.discoveryRun = false;
  await readStatus(true);
  if (saving) {
    // First save finishes the setup wizard: move on to the clients page.
    showPage('clients');
    await showClients();
    message('Connection saved.');
    window.scrollTo(0, 0);
    return;
  }
  discoveryFeedback(result, 'Connection saved.');
}

submit(settingsForm, async form => {
  const dirty = connectionStarted();
  if (dirty && $('connection-choice').hidden) {
    $('settings-error').textContent = 'Discover your Cloudflare account and zone before saving the connection.';
    $('discover').focus();
    return;
  }
  if (dirty) await saveConnection(form);
  await savePreferences(Number(form.get('interval')), Number(form.get('retention')), form.get('timezone'));
  if (!dirty) message('Settings saved.');
}, $('settings-error'));

$('test-connection').addEventListener('click', () => run($('test-connection'), async () => {
  try {
    const result = await api('/settings/test', 'POST');
    discoveryFeedback(result, 'Connection verified.');
  } finally {
    await readStatus();
  }
}, $('connection-feedback')));

async function savePreferences(interval, retention, timezone) {
  await api('/settings/preferences', 'PUT', { interval, retention, timezone });
  state.timezoneDetected = false;
  await readStatus();
  message('Settings saved.');
}

// One form, one Save: the connection block only has to be complete once the
// operator actually starts entering one, so preferences save on their own.
// Marking the identity fields required lets the browser flag gaps itself.
function connectionStarted() {
  return ['token', 'account', 'zone', 'domain'].some(key => String(field(settingsForm, key).value || '').trim());
}

function syncConnectionRequired() {
  const required = connectionStarted() && !$('connection-choice').hidden;
  for (const key of ['account', 'zone', 'domain']) field(settingsForm, key).required = required;
}

settingsForm.addEventListener('input', syncConnectionRequired);

timezoneOptions(field(settingsForm, 'timezone'));
$('refresh-now').addEventListener('click', () => run($('refresh-now'), async () => {
  await api('/settings/refresh', 'POST');
  await readStatus();
  message('Refresh requested.');
}));

function confirmAction(title, description, label, action, resources = []) {
  $('confirm-title').textContent = title;
  $('confirm-text').textContent = description;
  $('confirm-error').textContent = '';
  const list = $('confirm-list');
  list.replaceChildren(...resources.map(item => el('li', resourceKinds[item.kind] + ' · ' + item.name + ' · ' + item.id)));
  list.hidden = !resources.length;
  $('confirm-action').textContent = label;
  $('confirm-action').onclick = () => run($('confirm-action'), async () => {
    const cancel = confirmation.querySelector('[data-close]');
    cancel.disabled = true;
    try {
      await action();
      confirmation.close();
    } finally {
      cancel.disabled = false;
    }
  }, $('confirm-error'));
  confirmation.showModal();
}

// Shows a freshly minted key once, while it is the only time the operator
// gets to copy it: the card behind keeps it hidden behind Reveal/Copy.
function showKey(client, key, rotation = false) {
  $('key-reveal-title').textContent = rotation ? 'New API key' : 'Client created';
  $('key-reveal-text').textContent = rotation
    ? 'The previous key for ' + client.name + ' no longer works. Update it wherever ' + client.name + ' calls the bridge.'
    : client.name + ' is ready. Copy its API key now and store it somewhere safe.';
  const input = $('key-reveal-value');
  input.value = key;
  $('key-reveal-status').textContent = '';
  keyReveal.showModal();
  input.select();
}

$('key-reveal-copy').addEventListener('click', () => run($('key-reveal-copy'), async () => {
  const input = $('key-reveal-value');
  input.select();
  await copy(input.value);
  $('key-reveal-status').textContent = 'API key copied.';
}, $('key-reveal-status')));

for (const dialog of [editor, keyReveal, confirmation]) {
  dialog.querySelector('[data-close]').addEventListener('click', () => dialog.close());
}
confirmation.addEventListener('cancel', event => {
  if ($('confirm-action').disabled) event.preventDefault();
});
// Keep the locked zone suffix out of the box even when a full hostname is pasted.
field($('client-form'), 'scope').addEventListener('input', event => {
  const input = event.target;
  const prefix = scopeParts(input.value, state.editingDomain).prefix;
  if (prefix !== input.value) input.value = prefix;
});

$('clear-activity').addEventListener('click', () => confirmAction(
  'Clear activity history?', 'This will remove the activity history for all clients.', 'Clear history',
  async () => { await api('/settings/activity', 'DELETE'); await readStatus(); message('Activity history cleared.'); }
));

$('copy-docs').addEventListener('click', () => run($('copy-docs'), async () => {
  await copy($('api-docs').href);
  message('API documentation URL copied.');
}));

function scopeParts(value, domain) {
  const host = String(value || '').trim().toLowerCase().replace(/\.$/, '');
  if (!domain) return { prefix: host, suffix: '' };
  if (host === domain) return { prefix: '@', suffix: '' };
  if (host.endsWith('.' + domain)) return { prefix: host.slice(0, -domain.length - 1), suffix: '.' + domain };
  return { prefix: host, suffix: '' };
}

function scopeHost(form, domain) {
  const prefix = String(form.get('scope') || '').trim().toLowerCase().replace(/\.$/, '');
  if (!domain) return prefix;
  if (!prefix || prefix === '@') return domain;
  if (prefix === domain || prefix.endsWith('.' + domain)) return prefix;
  return prefix + '.' + domain;
}

function showEditor(client, domain) {
  state.editing = client;
  state.editingDomain = domain || '';
  const form = $('client-form');
  form.reset();
  $('editor-title').textContent = client ? 'Edit client' : 'Add client';
  $('editor-error').textContent = '';
  const suffix = $('scope-suffix');
  suffix.textContent = domain ? '.' + domain : '';
  suffix.hidden = !domain;
  const placeholder = field(form, 'scope');
  placeholder.placeholder = domain ? 'app' : 'app.example.com';
  field(form, 'scope').disabled = Boolean(client?.managedCount);
  field(form, 'descendants').disabled = Boolean(client?.managedCount);
  if (client?.managedCount) $('editor-hint').textContent = 'Delete managed resources before changing the scope.';
  if (client) {
    field(form, 'name').value = client.name;
    field(form, 'scope').value = scopeParts(client.scope, domain).prefix;
    field(form, 'descendants').checked = client.descendants;
    for (const field of form.querySelectorAll('[name=permissions]')) field.checked = client.permissions?.includes(field.value);
  }
  editor.showModal();
}

submit($('client-form'), async form => {
  const editing = state.editing;
  const path = editing ? '/clients/' + editing.id : '/clients';
  const client = await api(path, editing ? 'PUT' : 'POST', {
    name: form.get('name'), scope: editing?.managedCount ? editing.scope : scopeHost(form, state.editingDomain),
    descendants: editing?.managedCount ? editing.descendants : form.has('descendants'),
    permissions: form.getAll('permissions')
  });
  editor.close();
  await showClients();
  message(editing ? 'Client saved.' : '');
  // A new client is the only moment its generated key exists in the browser.
  if (!editing) showKey(client, (await api('/clients/' + client.id + '/key')).secret);
}, $('editor-error'));

async function showClients() {
  const { clients, domain, configured } = await api('/clients');
  $('zone-summary').textContent = domain ? 'Cloudflare zone · ' + domain : 'Connect a Cloudflare zone in Settings.';
  $('add-client').disabled = !configured;
  $('add-client').onclick = () => showEditor(null, domain);
  const list = $('client-list');
  const expanded = new Set([...list.querySelectorAll('details[open]')].map(panel => panel.id));
  if (!clients.length) {
    list.replaceChildren(el('p', 'No clients yet.', 'card'));
    return;
  }
  const table = el('table', null, 'client-table');
  const head = el('thead');
  const headings = el('tr');
  for (const label of ['Client', 'Permissions', 'API key', 'Actions']) headings.append(el('th', label));
  head.append(headings);
  const body = el('tbody');
  const rows = clients.map(client => clientRows(client, domain, expanded)).flat();
  body.append(...rows);
  table.append(head, body);
  const scroll = el('div', null, 'client-table-scroll');
  scroll.append(table);
  list.replaceChildren(scroll);
}

function detailPanel(id, label, load, open) {
  const panel = el('details');
  panel.id = id;
  const body = el('div', null, 'detail-body');
  const summary = el('summary');
  summary.append(el('span', label));
  panel.append(summary, body);
  panel.reload = async () => {
    body.textContent = 'Loading…';
    try { await load(body); }
    catch (error) { body.replaceChildren(el('p', error.message, 'error')); }
  };
  panel.addEventListener('toggle', async () => {
    if (panel.open) await panel.reload();
  });
  panel.open = open;
  return panel;
}

function clientRows(client, domain, expanded) {
  const endpoint = '/clients/' + client.id;
  const row = el('tr', null, 'client-row');
  const name = el('td', null, 'client-name');
  const title = el('div', null, 'client-title');
  title.append(el('strong', client.name), badge(client.disabled ? 'Disabled' : 'Enabled', client.disabled ? 'attention' : 'good'));
  name.append(title, el('span', client.scope, 'client-scope'),
    el('small', client.descendants ? 'Includes descendants' : 'Exact hostname'));
  const actions = el('div', null, 'actions client-actions');
  const remove = button(client.managedCount ? 'Delete client and resources' : 'Delete client', async () => {
    const data = await api(endpoint + '/resources');
    const managed = data.resources.filter(resource => resource.managed);
    if (!managed.length) {
      confirmAction('Delete ' + client.name + '?', 'The client and its API key will be removed.', 'Delete client',
        async () => { await api(endpoint, 'DELETE'); await showClients(); message('Client deleted.'); });
      return;
    }
    confirmAction('Delete client and resources?', 'The bridge will disable ' + client.name + ' and attempt to delete the managed resources below. If cleanup stops, the client remains disabled and you can retry.', 'Delete client and resources',
      async () => {
        try { await api(endpoint + '/cleanup', 'POST', { manifest: data.manifest }); }
        catch (error) {
          await showClients();
          throw new Error(error.message + ' Close this dialog and review the latest resources before retrying.');
        }
        await showClients();
        message('Client and managed resources deleted.');
      }, managed);
  }, 'danger quiet');
  actions.append(
    button('Edit', () => showEditor(client, domain), 'quiet'),
    button(client.disabled ? 'Enable' : 'Disable', async () => {
      await api(endpoint + (client.disabled ? '/enable' : '/disable'), 'POST');
      await showClients();
    }, 'quiet'),
    button('Rotate key', () => confirmAction('Rotate API key?', 'The current key for ' + client.name + ' will stop working immediately.', 'Rotate key',
      async () => {
        await api(endpoint + '/rotate', 'POST');
        await showClients();
        showKey(client, (await api(endpoint + '/key')).secret, true);
      }), 'quiet'),
    remove
  );
  const actionCell = el('td', null, 'client-actions-cell');
  actionCell.append(actions);
  const tags = el('td', null, 'tags');
  for (const permission of client.permissions || []) tags.append(el('span', labels[permission], 'tag'));
  if (!tags.childElementCount) tags.append(el('span', 'No permissions enabled', 'tag'));
  const resourcePanelID = 'resources-' + client.id;
  const activityPanelID = 'activity-' + client.id;
  const resources = detailPanel(resourcePanelID, 'Resources', async body => {
    const managed = await showResources(client.id, body);
    remove.textContent = managed ? 'Delete client and resources' : 'Delete client';
  }, expanded.has(resourcePanelID));
  resources.dataset.resourceId = client.id;
  resources.querySelector('summary').append(refreshButton(client, resources));
  const keyCell = el('td');
  keyCell.append(secretControls('API key', endpoint + '/key'));
  row.append(name, tags, keyCell, actionCell);
  const details = el('tr', null, 'client-details');
  const detailCell = el('td');
  detailCell.colSpan = 4;
  detailCell.append(resources,
    detailPanel(activityPanelID, 'Recent activity', body => showActivity(endpoint, body), expanded.has(activityPanelID)));
  details.append(detailCell);
  return [row, details];
}

// Reloads one client's resources from live Cloudflare state. Inventory is
// fetched zone-wide, so the button queues a refresh and then waits for the
// newest snapshot to land before redrawing the panel.
async function refreshResources(client, panel) {
  const endpoint = '/clients/' + client.id;
  const { state: queued } = await api(endpoint + '/refresh', 'POST');
  // A refresh that was already pending or running started before this click,
  // so wait for that one to finish and then ask for the snapshot after it.
  if (queued !== 'Refreshing' && queued !== 'Queued') return;
  await waitForRefresh();
  if (panel.open) await panel.reload();
}

async function waitForRefresh() {
  const deadline = Date.now() + 120000;
  while (Date.now() < deadline) {
    const { refresh } = await api('/settings/status');
    if (!['Refreshing', 'Queued'].includes(refresh.state)) {
      if (refresh.state === 'Refresh incomplete' || refresh.state === 'Failed') {
        throw new Error('Refresh failed: ' + (refresh.error || refresh.state));
      }
      return;
    }
    await new Promise(resolve => setTimeout(resolve, 1000));
  }
  throw new Error('Refresh is taking longer than expected; reopen the panel later.');
}

function refreshButton(client, panel) {
  const control = button('Reload', () => refreshResources(client, panel), 'quiet small');
  control.title = 'Reload resources from Cloudflare';
  // The click must not toggle the panel open or shut.
  control.addEventListener('click', event => event.stopPropagation());
  return control;
}

async function showResources(id, body) {
  const endpoint = '/clients/' + id;
  const { resources } = await api(endpoint + '/resources');
  const ordered = ['DNS', 'Workers', 'Tunnels', 'Email Routing'];
  body.replaceChildren();
  for (const service of ordered) {
    const items = resources.filter(resource => services[resource.kind] === service);
    if (!items.length) continue;
    const group = el('div', null, 'resource-group');
    group.append(el('h3', service));
    items.sort((a, b) => a.name.localeCompare(b.name));
    for (const item of items) {
      const line = el('div', null, 'resource');
      const title = el('div', null, 'resource-name');
      title.append(el('strong', item.name), el('small', (item.type || resourceKinds[item.kind]) + ' · ' + item.id));
      line.append(title, badge(item.status, item.status === 'Managed' ? 'good' : item.status === 'Unmanaged' ? '' : 'attention'));
      if (item.managed) line.append(button('Delete', () => confirmAction(
        'Delete managed resource?', 'Delete ' + item.name + ' (' + item.id + ') from Cloudflare?' +
          (item.kind === 'tunnel_host' || item.kind === 'tunnel_dns' ? ' Deleting a published tunnel hostname also removes its associated CNAME.' : ''),
        'Delete resource',
        async () => {
          await api(endpoint + '/resource', 'DELETE', { kind: item.kind, id: item.id });
          await showClients();
          message('Managed resource deleted.');
        }
      ), 'danger quiet'));
      group.append(line);
    }
    body.append(group);
  }
  if (!body.childElementCount) body.textContent = 'No resources found.';
  return resources.some(item => item.managed);
}

async function showActivity(endpoint, body) {
  const rows = await api(endpoint + '/activity');
  body.replaceChildren();
  for (const { timestamp, operation, resource, status, detail } of rows) {
    const code = Number(status);
    const summary = el('summary', null, 'event');
    summary.append(el('small', displayDate(timestamp.replace(' ', 'T') + 'Z')),
      el('span', operation + (resource ? ' · ' + resource : '')),
      badge(code < 400 ? 'Succeeded' : 'Failed', code < 400 ? 'good' : 'attention'),
      el('small', 'HTTP ' + status));
    const row = el('details', null, 'event-row');
    row.append(summary);
    const facts = el('dl', null, 'event-detail');
    for (const [label, value] of [['Operation', operation], ['Resource', resource || 'Not recorded'], ['Status', 'HTTP ' + status], ['Reason', detail || 'No reason recorded']]) {
      facts.append(el('dt', label), el('dd', value));
    }
    facts.append(el('dt', 'Time'), el('dd', displayDate(timestamp.replace(' ', 'T') + 'Z')));
    row.append(facts);
    body.append(row);
  }
  if (!rows.length) body.textContent = 'No recent activity.';
}

async function initialize() {
  try { await openSession(await api('/session')); }
  catch (error) { if (state.csrf) message(error.message, true); }
}

async function pollStatus() {
  try { if (state.csrf && !document.hidden) await readStatus(false, true); }
  catch (error) { if (state.csrf) message(error.message, true); }
  finally { setTimeout(pollStatus, 6000); }
}

initialize();
setTimeout(pollStatus, 6000);
