'use strict';

const $ = (selector, root = document) => root.querySelector(selector);
let publicURL = '';

async function request(method, url, body) {
  const response = await fetch(url, {
    method,
    headers: body ? { 'Content-Type': 'application/json' } : {},
    body: body && JSON.stringify(body),
  });
  const data = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(data.error || `请求失败（${response.status}）`);
  return data;
}

function onSubmit(form, action) {
  form.addEventListener('submit', async (event) => {
    event.preventDefault();
    const button = $('button[type=submit]', form);
    const error = $('.error', form);
    button.disabled = true;
    error.textContent = '';
    try {
      await action(form.elements);
    } catch (failure) {
      error.textContent = failure.message;
    } finally {
      button.disabled = false;
    }
  });
}

function toInputTime(ms) {
  if (!ms) return '';
  const offset = new Date(ms).getTimezoneOffset() * 60000;
  return new Date(ms - offset).toISOString().slice(0, 16);
}

function roomSettings(fields) {
  return {
    name: fields.name.value,
    allow_visitor_post: fields.allow.checked,
    expires_at: fields.expires.value ? new Date(fields.expires.value).getTime() : 0,
  };
}

function tag(text, kind = '') {
  const element = document.createElement('span');
  element.className = `tag ${kind}`;
  element.textContent = text;
  return element;
}

function expiryTag(expiresAt) {
  if (!expiresAt) return tag('永久有效');
  if (Date.now() >= expiresAt) return tag('已过期', 'warn');
  return tag(`有效至 ${new Date(expiresAt).toLocaleString('zh-CN', { dateStyle: 'short', timeStyle: 'short' })}`);
}

function roomItem(room) {
  const item = $('#room-template').content.firstElementChild.cloneNode(true);
  $('.room-name', item).textContent = room.name;
  $('.tags', item).append(
    room.allow_visitor_post ? tag('访客可发言') : tag('仅管理员发言', 'warn'),
    ' ',
    expiryTag(room.expires_at),
  );

  const link = $('.link', item);
  link.value = `${publicURL}/room/${room.token}`;
  const copy = $('.copy', item);
  copy.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(link.value);
      copy.textContent = '已复制';
    } catch {
      link.select();
      copy.textContent = '请手动复制';
    }
    setTimeout(() => { copy.textContent = '复制链接'; }, 1500);
  });

  $('.enter', item).href = `/admin/room/${room.token}`;

  const form = $('.edit', item);
  form.elements.name.value = room.name;
  form.elements.expires.value = toInputTime(room.expires_at);
  form.elements.allow.checked = room.allow_visitor_post;
  $('.settings', item).addEventListener('click', () => { form.hidden = !form.hidden; });
  onSubmit(form, async (fields) => {
    await request('PUT', `/api/admin/rooms/${room.token}`, roomSettings(fields));
    await showDashboard();
  });
  return item;
}

async function showDashboard() {
  const { rooms, public_url } = await request('GET', '/api/admin/rooms');
  publicURL = public_url;
  $('#rooms').replaceChildren(...rooms.map(roomItem));
  $('#empty').hidden = rooms.length > 0;
}

onSubmit($('#create'), async (fields) => {
  await request('POST', '/api/admin/rooms', roomSettings(fields));
  $('#create').reset();
  await showDashboard();
});

showDashboard().catch((failure) => {
  $('#load-error').textContent = failure.message;
});
