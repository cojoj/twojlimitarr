'use strict';
const $ = selector => document.querySelector(selector);
let key = '', accounts = [], searchID = 0, queueID = 0;
const selected = new Set();

function element(tag, text = '', className = '') {
  const el = document.createElement(tag);
  el.textContent = text;
  el.className = className;
  return el;
}
function block(className, ...children) {
  const el = element('div', '', className);
  el.append(...children);
  return el;
}
function action(label, callback, style = '') {
  const button = element('button', label, style);
  button.type = 'button';
  button.onclick = async () => {
    button.disabled = true;
    $('#message').textContent = '';
    try { await callback(); }
    catch (error) { $('#message').textContent = error.message; }
    finally { button.disabled = false; }
  };
  return button;
}
function size(n) {
  if (n == null) return 'Unavailable';
  let i = 0;
  while (n >= 1024 && i < 4) { n /= 1024; i++; }
  return n.toLocaleString(undefined, {maximumFractionDigits: 2}) + ' ' + ['B','KiB','MiB','GiB','TiB'][i];
}
function cost(n) {
  if (n == null) return 'Cost unavailable';
  if (!n) return 'No transfer charge';
  return size(n) + ' (' + n.toLocaleString() + ' bytes)';
}
async function request(path, data) {
  const res = await fetch('/api/v1/' + path, {
    method: data ? 'POST' : 'GET', redirect: 'error', credentials: 'omit',
    headers: {'X-Api-Key': key, 'Content-Type': 'application/json'},
    body: data ? JSON.stringify(data) : undefined
  });
  const result = await res.json();
  if (!res.ok) throw new Error(res.status === 401 ? 'Check your admin API key.' : result.error || 'Request failed.');
  return result;
}
function page(id) {
  $('#message').textContent = '';
  for (const section of document.querySelectorAll('section')) section.hidden = section.id !== id;
  for (const tab of document.querySelectorAll('nav button')) {
    if (tab.dataset.page === id) tab.setAttribute('aria-current','page');
    else tab.removeAttribute('aria-current');
  }
  if (id === 'accounts') loadAccounts().catch(showError);
  if (id === 'queue') loadQueue().catch(showError);
  if (id === 'search') $('#query').focus();
}
const showError = error => { $('#message').textContent = error.message; };
for (const tab of document.querySelectorAll('nav button')) tab.onclick = () => page(tab.dataset.page);
$('#lock').onclick = () => { key = ''; location.reload(); };
$('#unlock').onsubmit = async event => {
  event.preventDefault();
  const button = $('#unlock button');
  button.disabled = true;
  key = $('#key').value.trim();
  $('#key').value = '';
  try {
    accounts = await request('accounts');
    for (const a of accounts) if (a.search) selected.add(a.id);
    filters();
    $('nav').hidden = $('#lock').hidden = false;
    $('#results').replaceChildren(element('div', 'Search by filename to compare available copies.', 'empty'));
    page('search');
  } catch (error) { key = ''; showError(error); }
  finally { button.disabled = false; }
};
function toggle(a, text) {
  const label = element('label'), check = element('input');
  check.type = 'checkbox';
  check.checked = selected.has(a.id);
  check.onchange = () => {
    if (check.checked) selected.add(a.id); else selected.delete(a.id);
    filters();
    searchID++;
    $('#results').replaceChildren();
  };
  label.append(check, text);
  return label;
}
function filters() {
  $('#filters').replaceChildren(...accounts.filter(a => a.search).map(a => toggle(a, a.label)));
}
async function loadAccounts() {
  accounts = await request('accounts');
  $('#clients').replaceChildren(...accounts.map(a => {
    const status = element('div', a.status, a.status === 'ready' ? 'good' : 'meta');
    const info = element('div', a.delivery ? (a.downloads_enabled ? 'Search and download' : 'Downloads disabled') : 'Search only','meta');
    const details = block('', element('strong', a.label), info);
    const buttons = block('actions', action('Test account', async () => {
      status.textContent = 'Testing…';
      try { Object.assign(a, await request('accounts/test', {account:a.id})); }
      catch (error) { status.textContent = 'Test failed'; throw error; }
      status.textContent = a.status;
      status.className = a.status === 'ready' ? 'good' : 'warn';
    }));
    if (a.balance) buttons.append(action('Balance', async () => {
      const reading = await request('balance');
      info.textContent = size(reading.balance_bytes) + ' remaining · checked ' + new Date(reading.checked_at).toLocaleString();
    }));
    if (a.search) buttons.prepend(toggle(a, 'Include in search'));
    return block('box row', details, status, buttons);
  }));
}
function offerRow(account, offer) {
  const details = block('', element('strong',account.label),
    element('div',[offer.host, (offer.approximate?'≈ ':'') + size(offer.bytes)].filter(Boolean).join(' · '),'meta'));
  const actions = block('actions');
  if (!offer.id) actions.append(element('span',offer.reason,'pill'));
  else {
    const preview = action('Preview cost', async () => {
      const p = await request('preview', {account:account.id,id:offer.id});
      const add = action('Add to queue', async () => {
        await request('queue',p);
        actions.replaceChildren(element('span','Queued','good'));
        page('queue');
      },'primary');
      actions.replaceChildren(element('span','Maximum transfer · '+cost(p.max_transfer_bytes)),add,
        action('Cancel', () => actions.replaceChildren(preview)));
    });
    actions.append(preview);
  }
  return block('row entry',details,actions);
}
$('#lookup').onsubmit = async event => {
  event.preventDefault();
  const query = $('#query').value.trim(), id = ++searchID;
  const results = $('#results'), groups = new Map(), progress = block('filters'), list = block('');
  const heading = element('h2','Searching…');
  $('#message').textContent = '';
  if (!selected.size || !query) { results.replaceChildren(element('p','Enter a query and select an account.')); return; }
  results.replaceChildren(progress,heading,list);
  let count = 0, failures = 0;
  await Promise.all(accounts.filter(a => selected.has(a.id)).map(async a => {
    const state = element('span',a.label+' · Searching…','meta');
    progress.append(state);
    try {
      const [batch] = await request('search',{query,accounts:[a.id]});
      if (id !== searchID) return;
      if (batch.error && !batch.offers.length) throw new Error(batch.error);
      state.textContent = a.label+' · '+batch.offers.length;
      for (const offer of batch.offers) {
        const name = offer.name.toLowerCase();
        if (!groups.has(name)) {
          const card = block('box', element('strong',offer.name));
          groups.set(name,card);
          list.append(card);
        }
        groups.get(name).append(offerRow(a,offer));
        count++;
      }
      if (batch.error) throw new Error(batch.error);
      heading.textContent = count + (count === 1 ? ' offer' : ' offers');
    } catch (error) {
      failures++;
      state.className = 'warn';
      state.textContent = a.label+' · '+error.message;
    }
  }));
  if (id !== searchID) return;
  if (count) heading.textContent = groups.size + (groups.size === 1 ? ' file · ' : ' files · ') + count + (count === 1 ? ' offer' : ' offers');
  else heading.textContent = failures ? 'Search incomplete' : 'No results to display';
};
function review(r) {
  const buttons = block('actions');
  function decision(label,op) {
    return action(label,async () => {
      await request('approvals/'+r.job_id+'/'+op,{review_revision:r.review_revision});
      await loadQueue();
    });
  }
  if (r.can_preview) buttons.append(decision('Refresh cost','preview'));
  if (r.can_approve) buttons.append(decision('Approve','approve'));
  if (r.can_reject) buttons.append(decision('Reject','reject'));
  const box = block('box',element('strong',r.reason.replaceAll('_',' ')),
    element('p',r.message),element('p','Maximum transfer · '+cost(r.max_transfer_bytes)));
  if (r.prior_charge_possible) box.append(element('p','A previous attempt may have used transfer. Check the provider before approving.','warn'));
  for (const f of r.files) box.append(element('div',f.filename+' · '+cost(f.max_transfer_bytes),'meta'));
  box.append(buttons);
  return box;
}
async function loadQueue() {
  const id = ++queueID;
  const [jobs,report] = await Promise.all([request('queue'),request('approvals?limit=100')]);
  if (id !== queueID) return;
  const items = $('#jobs'), reviews = $('#reviews');
  reviews.replaceChildren();
  if (report.total) reviews.append(element('h2','Needs approval · '+report.total), ...report.approvals.map(review));
  items.replaceChildren();
  for (const done of [false,true]) {
    const rows = jobs.filter(j => ['Completed','Failed','Deleted'].includes(j.status) === done);
    items.append(element('h2',done?'History':'In progress'));
    if (!rows.length) items.append(element('div',done?'No recent downloads.':'Your queue is empty.','empty'));
    for (const j of rows) {
      const owner = accounts.find(a => a.id === j.account)?.label || j.account;
      items.append(block('box row',block('strong',element('div',j.name),
        element('div',owner+' · '+size(j.downloaded)+' of '+size(j.bytes),'meta')),
        element('span',j.review?'Needs approval':j.status,'pill')));
    }
  }
}
$('#refresh').onclick = () => loadQueue().catch(showError);
