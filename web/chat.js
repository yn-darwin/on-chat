'use strict';

const $ = (id) => document.getElementById(id);
const log = $('log');
const list = $('messages');
const older = $('older');
const composer = $('composer');
const input = $('input');
const send = $('send');
const notice = $('notice');
const fileInput = $('file');
const fileDraft = $('file-draft');
const fileItems = $('file-items');

const adminMode = location.pathname.startsWith('/admin/');
const token = location.pathname.split('/').pop();
const api = `${adminMode ? '/api/admin/rooms' : '/api/rooms'}/${token}`;
const maxFileBytes = 20 * 1024 * 1024;
const maxAttachments = 10;
const visitorId = adminMode ? '' : loadVisitorId();
const seen = new Set();

let socket = null;
let joined = false;
let opening = false;
let stopped = false;
let room = null;
let self = null;
let oldest = 0;
let newest = 0;
let generation = 0;
let pending = null;
let lastRef = 0;
let retryDelay = 1000;
let retryTimer = 0;
let noticeTimer = 0;
let lastHeard = 0;
let stick = true;
let selectedFiles = [];
let draftVersion = 0;
let renderedDraftVersion = -1;
let previewURLs = [];
let dragDepth = 0;

function loadVisitorId() {
  const key = 'onchat_visitor_id';
  let id = '';
  try { id = localStorage.getItem(key) || ''; } catch {}
  if (!/^[0-9a-f]{32}$/.test(id)) {
    const bytes = crypto.getRandomValues(new Uint8Array(16));
    id = Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
    try { localStorage.setItem(key, id); } catch {}
  }
  return id;
}

function formatTime(ms) {
  const date = new Date(ms);
  const today = date.toDateString() === new Date().toDateString();
  return date.toLocaleString('zh-CN', today
    ? { hour: '2-digit', minute: '2-digit' }
    : { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' });
}

function formatFileSize(bytes) {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

function fileType(file) {
  const extension = file.name.includes('.') ? file.name.split('.').pop().toLowerCase() : '';
  const groups = {
    pdf: ['pdf'],
    archive: ['zip', 'rar', '7z', 'tar', 'gz', 'bz2', 'xz'],
    doc: ['doc', 'docx', 'pages', 'odt', 'rtf'],
    sheet: ['xls', 'xlsx', 'csv', 'numbers', 'ods'],
    slides: ['ppt', 'pptx', 'key', 'odp'],
    code: ['js', 'ts', 'jsx', 'tsx', 'html', 'css', 'json', 'go', 'py', 'rs', 'java', 'c', 'cpp', 'sh', 'yml', 'yaml', 'xml'],
    model: ['glb', 'gltf', 'obj', 'fbx', 'stl', 'blend', '3ds'],
    video: ['mp4', 'mov', 'webm', 'mkv', 'avi'],
    audio: ['mp3', 'wav', 'ogg', 'm4a', 'flac', 'aac'],
    image: ['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'heic'],
    text: ['txt', 'md', 'markdown', 'log'],
  };
  const kind = Object.keys(groups).find((name) => groups[name].includes(extension)) || 'generic';
  const mime = file.mime || file.type || '';
  const label = extension ? extension.slice(0, 4).toUpperCase() : (mime.split('/')[0] || 'FILE').slice(0, 4).toUpperCase();
  return { kind, label };
}

function fileIcon(file) {
  const type = fileType(file);
  const icon = document.createElement('span');
  icon.className = `file-icon kind-${type.kind}`;
  icon.setAttribute('aria-hidden', 'true');
  const label = document.createElement('span');
  label.className = 'file-ext';
  label.textContent = type.label;
  icon.append(label);
  return icon;
}

function messageItem(message) {
  const mine = message.visitor_no === self;
  const fromAdmin = message.visitor_no === 0;
  const item = document.createElement('li');
  item.classList.toggle('mine', mine);
  item.classList.toggle('from-admin', fromAdmin);
  const meta = document.createElement('div');
  meta.className = 'meta';
  const sender = fromAdmin ? '管理员' : `访客 ${message.visitor_no}`;
  meta.textContent = `${sender}${mine ? '（我）' : ''} · ${formatTime(message.created_at)}`;
  const bubble = document.createElement('div');
  bubble.className = 'bubble';
  const attachments = message.attachments || [];
  if (attachments.length) {
    const images = attachments.filter((attachment) => attachment.mime.startsWith('image/'));
    const files = attachments.filter((attachment) => !attachment.mime.startsWith('image/'));
    const imageGallery = document.createElement('div');
    imageGallery.className = images.length > 1 ? 'image-gallery' : 'image-single';
    for (const attachment of images) {
      const href = `${api}/attachments/${attachment.id}`;
      const link = document.createElement('a');
      link.href = href;
      link.target = '_blank';
      link.rel = 'noopener';
      const image = document.createElement('img');
      image.src = href;
      image.alt = attachment.name;
      image.loading = 'lazy';
      const type = document.createElement('span');
      type.className = 'image-type';
      type.textContent = fileType(attachment).label;
      link.append(image, type);
      imageGallery.append(link);
    }
    bubble.append(imageGallery);
    for (const attachment of files) {
    const href = `${api}/attachments/${attachment.id}`;
      const link = document.createElement('a');
      link.className = 'file-download';
      link.href = href;
      link.download = attachment.name;
      link.append(fileIcon(attachment));
      const info = document.createElement('span');
      info.className = 'file-info';
      const name = document.createElement('span');
      name.className = 'file-name';
      name.textContent = attachment.name;
      const size = document.createElement('span');
      size.className = 'file-size';
      size.textContent = formatFileSize(attachment.size);
      info.append(name, size);
      link.append(info);
      bubble.append(link);
    }
  }
  if (message.body) {
    const caption = document.createElement('div');
    caption.className = 'caption';
    caption.textContent = message.body;
    bubble.append(caption);
  } else if (!attachments.length) {
    bubble.textContent = message.body;
  }
  item.append(meta, bubble);
  return item;
}

function unseen(messages) {
  return messages.filter((message) => {
    if (seen.has(message.id)) return false;
    seen.add(message.id);
    oldest = oldest ? Math.min(oldest, message.id) : message.id;
    newest = Math.max(newest, message.id);
    return true;
  });
}

function follow() {
  if (stick) log.scrollTop = log.scrollHeight;
}

function appendMessages(messages) {
  list.append(...unseen(messages).map(messageItem));
  follow();
}

function render() {
  const expired = Boolean(room?.expires_at) && Date.now() >= room.expires_at;
  const muted = Boolean(room) && !room.allow_visitor_post;
  if (room) {
    $('name').textContent = room.name;
    document.title = room.name;
  }
  if (adminMode) {
    $('badge').hidden = false;
    $('badge').textContent = expired ? '管理员 · 房间已过期' : muted ? '管理员 · 访客禁言中' : '管理员';
  }
  input.disabled = !adminMode && muted;
  input.placeholder = input.disabled ? '管理员已关闭访客发言' : '输入消息…';
  send.disabled = input.disabled || !joined || pending !== null;
  $('attach').disabled = input.disabled || pending !== null;
  fileDraft.hidden = selectedFiles.length === 0;
  updateFilePreview();
  if (pending?.uploading) $('status').textContent = `正在上传文件 ${pending.uploaded + 1}/${pending.files.length}…`;
  else if (joined && $('status').textContent.startsWith('正在上传文件')) $('status').textContent = '已连接';
}

function updateFilePreview() {
  if (renderedDraftVersion === draftVersion) return;
  renderedDraftVersion = draftVersion;
  for (const url of previewURLs) URL.revokeObjectURL(url);
  previewURLs = [];
  fileItems.replaceChildren();
  selectedFiles.forEach((file, index) => {
    const row = document.createElement('div');
    row.className = 'file-item';
    if (file.type.startsWith('image/')) {
      const url = URL.createObjectURL(file);
      previewURLs.push(url);
      const thumb = document.createElement('img');
      thumb.className = 'file-thumb';
      thumb.src = url;
      thumb.alt = '';
      row.append(thumb);
    } else {
      row.append(fileIcon(file));
    }
    const name = document.createElement('span');
    name.className = 'file-name';
    name.textContent = `${file.name} · ${formatFileSize(file.size)}`;
    const remove = document.createElement('button');
    remove.type = 'button';
    remove.className = 'ghost file-remove';
    remove.dataset.index = index;
    remove.setAttribute('aria-label', `移除 ${file.name}`);
    remove.textContent = '×';
    row.append(name, remove);
    fileItems.append(row);
  });
}

function showNotice(text) {
  notice.textContent = text;
  notice.hidden = false;
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => { notice.hidden = true; }, 4000);
}

function settle() {
  if (pending) clearTimeout(pending.timer);
  pending = null;
}

function resizeInput() {
  input.style.height = 'auto';
  input.style.height = `${input.scrollHeight + 2}px`;
}

function restore(text) {
  input.value = input.value ? `${text}\n${input.value}` : text;
  resizeInput();
}

function restorePending() {
  if (!pending) return;
  if (pending.text) restore(pending.text);
  if (pending.files.length) {
    selectedFiles = pending.files;
    draftVersion += 1;
  }
  settle();
}

function handle(event) {
  switch (event.type) {
    case 'ping':
      return;
    case 'welcome':
      joined = true;
      retryDelay = 1000;
      self = event.self;
      room = event.room;
      if (event.reset) {
        generation += 1;
        seen.clear();
        list.replaceChildren();
        oldest = newest = 0;
        older.hidden = !event.has_more;
        stick = true;
      }
      appendMessages(event.messages);
      $('status').textContent = '已连接';
      break;
    case 'message':
      appendMessages([event.message]);
      break;
    case 'room':
      room = event.room;
      break;
    case 'ack':
      if (pending?.ref === event.ref) settle();
      break;
    case 'error':
      if (pending?.ref === event.ref) {
        restorePending();
        showNotice(event.error);
      }
      break;
    case 'closed':
      stop('房间已过期');
      return;
  }
  render();
}

function disconnect() {
  if (!socket) return;
  socket.onopen = socket.onmessage = socket.onclose = null;
  socket.close();
  socket = null;
  joined = false;
  if (pending) {
    restorePending();
    showNotice('连接中断，消息可能没有发出，请确认后重试');
  }
  render();
}

function stop(reason) {
  stopped = true;
  clearTimeout(retryTimer);
  settle();
  disconnect();
  clearTimeout(noticeTimer);
  notice.textContent = reason;
  notice.hidden = false;
  composer.hidden = true;
  older.hidden = true;
  document.body.classList.add('stopped');
  $('status').textContent = '';
}

function retryLater() {
  if (stopped) return;
  $('status').textContent = '连接断开，正在重连…';
  clearTimeout(retryTimer);
  retryTimer = setTimeout(open, retryDelay);
  retryDelay = Math.min(retryDelay * 2, 15000);
}

async function checkRoom() {
  const response = await fetch(api, { signal: AbortSignal.timeout?.(10000) }).catch(() => null);
  if (response?.ok) {
    room = await response.json();
    render();
    return true;
  }
  if (response?.status === 404) stop('链接无效：房间不存在');
  else if (response?.status === 410) stop('房间已过期');
  else retryLater();
  return false;
}

function connect() {
  const scheme = location.protocol === 'https:' ? 'wss:' : 'ws:';
  socket = new WebSocket(`${scheme}//${location.host}${api}/ws`);
  lastHeard = Date.now();
  socket.onopen = () => socket.send(JSON.stringify({ type: 'hello', visitor_id: visitorId, after: newest }));
  socket.onmessage = (event) => {
    lastHeard = Date.now();
    handle(JSON.parse(event.data));
  };
  socket.onclose = () => {
    disconnect();
    retryLater();
  };
}

async function open() {
  if (opening || stopped || socket) return;
  opening = true;
  clearTimeout(retryTimer);
  $('status').textContent = '连接中…';
  try {
    if (await checkRoom()) connect();
  } catch {
    retryLater();
  } finally {
    opening = false;
  }
}

function reconnect() {
  disconnect();
  open();
}

function checkAlive() {
  if (socket && Date.now() - lastHeard > 60000) reconnect();
}

async function uploadAttachment(file) {
  const form = new FormData();
  form.append('file', file);
  const response = await fetch(`${api}/attachments`, {
    method: 'POST',
    headers: { 'X-Onchat-Upload': '1' },
    body: form,
  });
  const data = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(data.error || '文件上传失败，请重试');
  return data;
}

composer.addEventListener('submit', async (event) => {
  event.preventDefault();
  const body = input.value.trim();
  if ((!body && !selectedFiles.length) || send.disabled) return;
  lastRef += 1;
  const ref = lastRef;
  const files = selectedFiles;
  pending = {
    ref,
    text: input.value,
    files,
    attachments: [],
    uploaded: 0,
    uploading: files.length > 0,
    timer: 0,
  };
  input.value = '';
  selectedFiles = [];
  draftVersion += 1;
  fileInput.value = '';
  resizeInput();
  stick = true;
  follow();
  render();
  try {
    if (pending.uploading) {
      for (const file of files) {
        const attachment = await uploadAttachment(file);
        if (!pending || pending.ref !== ref) return;
        pending.attachments.push(attachment);
        pending.uploaded += 1;
        render();
      }
      if (!pending || pending.ref !== ref) return;
      pending.uploading = false;
      render();
    }
    if (!socket || socket.readyState !== WebSocket.OPEN || !joined) {
      throw new Error('连接已断开，请重试');
    }
    pending.timer = setTimeout(() => {
      disconnect();
      retryLater();
    }, 10000);
    socket.send(JSON.stringify({
      type: 'send',
      ref,
      body,
      attachment_ids: pending.attachments.map((attachment) => attachment.id),
    }));
  } catch (failure) {
    if (!pending || pending.ref !== ref) return;
    restorePending();
    showNotice(failure.message || '发送失败，请重试');
    if (!socket || socket.readyState !== WebSocket.OPEN) {
      disconnect();
      retryLater();
    }
    render();
  }
});

$('attach').addEventListener('click', () => fileInput.click());

function selectFiles(files) {
  if (!files?.length || input.disabled || pending || stopped) return;
  const incoming = [...files];
  if (selectedFiles.length + incoming.length > maxAttachments) {
    showNotice(`一条消息最多附带 ${maxAttachments} 个文件`);
    return;
  }
  for (const file of incoming) {
    if (file.size > maxFileBytes) {
      showNotice(`「${file.name}」超过 20 MB`);
      return;
    }
  }
  selectedFiles = [...selectedFiles, ...incoming];
  draftVersion += 1;
  render();
}

fileInput.addEventListener('change', () => {
  selectFiles(fileInput.files);
  fileInput.value = '';
});
fileItems.addEventListener('click', (event) => {
  const button = event.target.closest('.file-remove');
  if (!button) return;
  selectedFiles.splice(Number(button.dataset.index), 1);
  draftVersion += 1;
  render();
});

document.addEventListener('paste', (event) => {
  if (event.defaultPrevented) return;
  const files = event.clipboardData?.files;
  let incoming = [...(files || [])];
  if (!incoming.length) {
    incoming = [...(event.clipboardData?.items || [])]
      .filter((entry) => entry.kind === 'file')
      .map((entry) => entry.getAsFile())
      .filter(Boolean);
  }
  if (!incoming.length) return;
  event.preventDefault();
  incoming = incoming.map((file) => {
    if (file.name !== 'image.png' && file.name) return file;
    const extension = { 'image/jpeg': 'jpg', 'image/gif': 'gif', 'image/webp': 'webp' }[file.type] || 'png';
    return new File([file], `粘贴图片.${extension}`, { type: file.type });
  });
  selectFiles(incoming);
});

document.addEventListener('dragenter', (event) => {
  if (!event.dataTransfer?.types.includes('Files')) return;
  event.preventDefault();
  dragDepth += 1;
  document.body.classList.add('dragging');
});
document.addEventListener('dragover', (event) => {
  if (event.dataTransfer?.types.includes('Files')) {
    event.preventDefault();
    event.dataTransfer.dropEffect = 'copy';
  }
});
document.addEventListener('dragleave', () => {
  dragDepth = Math.max(0, dragDepth - 1);
  if (dragDepth === 0) document.body.classList.remove('dragging');
});
document.addEventListener('drop', (event) => {
  if (!event.dataTransfer?.files.length) return;
  event.preventDefault();
  dragDepth = 0;
  document.body.classList.remove('dragging');
  selectFiles(event.dataTransfer.files);
});

input.addEventListener('keydown', (event) => {
  if (event.key !== 'Enter' || event.shiftKey || event.isComposing || event.keyCode === 229) return;
  if (matchMedia('(pointer: coarse)').matches) return;
  event.preventDefault();
  composer.requestSubmit();
});
input.addEventListener('input', resizeInput);
send.addEventListener('pointerdown', (event) => event.preventDefault());
log.addEventListener('scroll', () => {
  stick = log.scrollHeight - log.scrollTop - log.clientHeight < 80;
}, { passive: true });
new ResizeObserver(follow).observe(log);

older.addEventListener('click', async () => {
  const asked = generation;
  older.disabled = true;
  try {
    const response = await fetch(`${api}/messages?before=${oldest}`);
    if (!response.ok) throw new Error();
    const page = await response.json();
    if (asked !== generation) return;
    const height = log.scrollHeight;
    list.prepend(...unseen(page.messages).map(messageItem));
    older.hidden = !page.has_more;
    log.scrollTop += log.scrollHeight - height;
  } catch {
    showNotice('加载失败，请重试');
  } finally {
    older.disabled = false;
  }
});

document.addEventListener('visibilitychange', () => {
  if (document.visibilityState !== 'visible') return;
  checkAlive();
  open();
});
window.addEventListener('online', reconnect);
setInterval(checkAlive, 5000);
if (adminMode) setInterval(render, 10000);

$('back').hidden = !adminMode;
open();
