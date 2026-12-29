'use strict';

const $ = (selector, root = document) => root.querySelector(selector);
let publicURL = '';
let roomFilter = 'active';
const basePath = document.querySelector('meta[name="onchat-base-path"]')?.content.replace(/\/+$/, '') ?? '';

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
    protected: fields.protected.checked,
    expires_at: fields.expires.value ? new Date(fields.expires.value).getTime() : 0,
  };
}

function tag(text, kind = '') {
  const element = document.createElement('span');
  element.className = `tag ${kind}`;
  element.textContent = text;
  return element;
}

function formatTime(ms) {
  return new Date(ms).toLocaleString('zh-CN', { dateStyle: 'short', timeStyle: 'short' });
}

function roomItem(room) {
  const item = $('#room-template').content.firstElementChild.cloneNode(true);
  $('.room-name', item).textContent = room.name;
  const tags = $('.tags', item);
  if (room.archived) tags.append(tag('已归档', 'warn'));
  if (room.protected) tags.append(tag('防外泄', 'warn'));
  tags.append(room.allow_visitor_post ? tag('访客可发言') : tag('仅管理员发言', 'warn'));
  if (room.expires_at && Date.now() >= room.expires_at) tags.append(' ', tag('已过期', 'warn'));
  $('.created', item).textContent = formatTime(room.created_at);
  $('.expires', item).textContent = room.expires_at ? formatTime(room.expires_at) : '永不过期';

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

  $('.enter', item).href = `${basePath}/admin/room/${room.token}`;

  const form = $('.edit', item);
  form.elements.name.value = room.name;
  form.elements.expires.value = toInputTime(room.expires_at);
  form.elements.allow.checked = room.allow_visitor_post;
  form.elements.protected.checked = Boolean(room.protected);
  $('.settings', item).addEventListener('click', () => { form.hidden = !form.hidden; });
  const archive = $('.archive', item);
  archive.textContent = room.archived ? '取消归档' : '归档';
  archive.addEventListener('click', async () => {
    if (!room.archived && !window.confirm(`确定归档「${room.name}」？归档后所有人只能查看历史，不能发送消息或附件。`)) return;
    archive.disabled = true;
    $('#load-error').textContent = '';
    try {
      await request('POST', `${basePath}/api/admin/rooms/${room.token}/archive`, { archived: !room.archived });
      roomFilter = room.archived ? 'active' : 'archived';
      $('#room-filter').value = roomFilter;
      await showDashboard();
    } catch (failure) {
      $('#load-error').textContent = failure.message;
      archive.disabled = false;
    }
  });
  onSubmit(form, async (fields) => {
    await request('PUT', `${basePath}/api/admin/rooms/${room.token}`, roomSettings(fields));
    await showDashboard();
  });
  return item;
}

function visibleRooms(rooms) {
  if (roomFilter === 'all') return rooms;
  return rooms.filter((room) => room.archived === (roomFilter === 'archived'));
}

async function showDashboard() {
  const { rooms, public_url } = await request('GET', `${basePath}/api/admin/rooms`);
  publicURL = public_url;
  const visible = visibleRooms(rooms);
  $('#rooms').replaceChildren(...visible.map(roomItem));
  $('#empty').hidden = visible.length > 0;
  $('#empty').textContent = roomFilter === 'archived'
    ? '还没有归档房间。'
    : roomFilter === 'active'
      ? '没有进行中的房间，可切换到「全部」或「已归档」查看。'
      : '还没有房间。';
}

$('#room-filter').addEventListener('change', (event) => {
  roomFilter = event.target.value;
  showDashboard().catch((failure) => {
    $('#load-error').textContent = failure.message;
  });
});

onSubmit($('#create'), async (fields) => {
  await request('POST', `${basePath}/api/admin/rooms`, roomSettings(fields));
  $('#create').reset();
  await showDashboard();
});

showDashboard().catch((failure) => {
  $('#load-error').textContent = failure.message;
});
