'use strict';

const $ = (id) => document.getElementById(id);
const log = $('log');
const list = $('messages');
const older = $('older');
const composer = $('composer');
const input = $('input');
const send = $('send');
const notice = $('notice');
const readonlyBanner = $('readonly');
const fileInput = $('file');
const fileDraft = $('file-draft');
const fileItems = $('file-items');
const readersDialog = $('readers');
const watermark = $('watermark');
const notifyButton = $('notify');
const basePath = document.querySelector('meta[name="onchat-base-path"]')?.content.replace(/\/+$/, '') ?? '';

const adminMode = location.pathname.startsWith(`${basePath}/admin/`);
const token = location.pathname.split('/').pop();
const api = `${basePath}${adminMode ? '/api/admin/rooms' : '/api/rooms'}/${token}`;
const maxAttachments = 10;
const maxReadMarks = 50;
const visitorId = adminMode ? '' : loadVisitorId();
const seen = new Set();
const receipts = new Map(); // own messages: id → { audience, button }
const readers = new Map(); // own messages: id → Set of the visitor numbers who saw it
const unread = new Map(); // others' messages that have not been on screen: id → list item
const toReport = new Set(); // ids that have been on screen, until the server knows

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
let lastTop = 0;
let selectedFiles = [];
let draftVersion = 0;
let renderedDraftVersion = -1;
let previewURLs = [];
let dragDepth = 0;
let reporting = null;
let readTimer = 0;
let shownReceipt = 0;
let watermarkTimer = 0;
let watermarkIdentity = '';
let notificationsEnabled = false;
const notificationPreferenceKey = 'onchat_notifications_enabled';
let enterNotificationRequested = false;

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
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
  return `${(bytes / 1024 / 1024 / 1024).toFixed(2)} GB`;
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

function memberName(number) {
  return number === 0 ? '管理员' : `访客 ${number}`;
}

function notificationsSupported() {
  return 'Notification' in window;
}

function loadNotificationPreference() {
  try {
    return localStorage.getItem(notificationPreferenceKey) === '1';
  } catch {
    return false;
  }
}

function saveNotificationPreference(enabled) {
  try {
    localStorage.setItem(notificationPreferenceKey, enabled ? '1' : '0');
  } catch {}
}

function updateNotifyButton() {
  if (!notificationsSupported()) {
    notifyButton.hidden = true;
    return;
  }
  notificationsEnabled = Notification.permission === 'granted' && loadNotificationPreference();
  notifyButton.hidden = false;
  notifyButton.classList.toggle('is-on', notificationsEnabled);
  notifyButton.setAttribute('aria-pressed', String(notificationsEnabled));
  const label = notificationsEnabled ? '关闭新消息桌面通知' : '开启新消息桌面通知';
  notifyButton.title = label;
  notifyButton.setAttribute('aria-label', label);
}

async function toggleNotifications() {
  if (!notificationsSupported()) return;
  if (notificationsEnabled) {
    saveNotificationPreference(false);
    updateNotifyButton();
    return;
  }

  let permission = Notification.permission;
  if (permission === 'default') {
    try {
      permission = await Notification.requestPermission();
    } catch {
      permission = Notification.permission;
    }
  }
  if (permission === 'granted') {
    saveNotificationPreference(true);
    updateNotifyButton();
    try {
      const testNotification = new Notification('on-chat 通知已开启', {
        body: '页面在后台或窗口失焦时，新消息会显示系统通知。',
        tag: 'onchat-notification-enabled',
      });
      testNotification.onclick = () => {
        window.focus();
        testNotification.close();
      };
    } catch {}
    return;
  }
  updateNotifyButton();
  showNotice(permission === 'denied'
    ? '浏览器通知权限被拒绝，请在站点设置中允许通知'
    : '未获得浏览器通知权限');
}

async function requestNotificationPermissionOnEnter() {
  if (!notificationsSupported() || Notification.permission !== 'default') {
    updateNotifyButton();
    return;
  }
  try {
    const permission = await Notification.requestPermission();
    if (permission === 'granted') {
      saveNotificationPreference(true);
    } else if (permission === 'denied') {
      saveNotificationPreference(false);
    }
    updateNotifyButton();
  } catch {
    const requestOnFirstGesture = async () => {
      try {
        const permission = await Notification.requestPermission();
        if (permission === 'granted') saveNotificationPreference(true);
        if (permission === 'denied') saveNotificationPreference(false);
        updateNotifyButton();
      } catch {}
      window.removeEventListener('pointerdown', requestOnFirstGesture);
      window.removeEventListener('keydown', requestOnFirstGesture);
    };
    window.addEventListener('pointerdown', requestOnFirstGesture, { once: true });
    window.addEventListener('keydown', requestOnFirstGesture, { once: true });
  }
}

function messageNotificationPreview(message) {
  const body = message.body?.trim();
  if (body) return body;
  const names = (message.attachments || []).map((attachment) => attachment.name).filter(Boolean);
  if (names.length === 1) return `[附件] ${names[0]}`;
  if (names.length > 1) return `[${names.length} 个附件] ${names.join('、')}`;
  return '收到一条新消息';
}

function showMessageNotification(message) {
  if (!notificationsEnabled || Notification.permission !== 'granted') return;
  if (!message || message.visitor_no === self) return;
  if (document.visibilityState === 'visible' && document.hasFocus()) return;

  const sender = memberName(message.visitor_no);
  const title = room?.name ? `${sender} · ${room.name}` : sender;
  let notification;
  try {
    notification = new Notification(title, {
      body: messageNotificationPreview(message),
      tag: `onchat-room-${room?.token ?? token}`,
    });
  } catch {
    return;
  }
  notification.onclick = () => {
    window.focus();
    notification.close();
  };
}

// Whoever was in the room when a message was sent is expected to read it.
// People who joined later are listed only once they have.
function readStatus(id) {
  const seenBy = readers.get(id) || new Set();
  const waiting = [];
  for (let number = 0; number <= receipts.get(id).audience; number += 1) {
    if (number !== self && !seenBy.has(number)) waiting.push(number);
  }
  return { read: [...seenBy].sort((a, b) => a - b), waiting };
}

function updateReceipt(id) {
  const { button } = receipts.get(id);
  const { read, waiting } = readStatus(id);
  const total = read.length + waiting.length;
  const label = waiting.length ? `${read.length} 人已读，${waiting.length} 人未读` : `全部已读（${total} 人）`;
  button.hidden = total === 0;
  button.title = label;
  button.setAttribute('aria-label', label);
  button.classList.toggle('all-read', waiting.length === 0);
  button.querySelector('.receipt-read').setAttribute('stroke-dasharray', `${total ? read.length / total : 0} 1`);
}

function receiptButton(message) {
  const button = $('receipt-template').content.firstElementChild.cloneNode(true);
  button.addEventListener('click', () => {
    shownReceipt = message.id;
    renderReaders();
    readersDialog.showModal();
  });
  receipts.set(message.id, { audience: message.audience, button });
  updateReceipt(message.id);
  return button;
}

function renderReaders() {
  const { read, waiting } = readStatus(shownReceipt);
  for (const [name, numbers] of [['read', read], ['unread', waiting]]) {
    $(`${name}-count`).textContent = numbers.length;
    $(`${name}-list`).replaceChildren(...numbers.map((number) => {
      const entry = document.createElement('li');
      entry.textContent = memberName(number);
      return entry;
    }));
  }
}

// Readers are only ever added, so updates may arrive in any order.
function applyReads(reads = []) {
  for (const { id, readers: numbers } of reads) {
    if (!readers.has(id)) readers.set(id, new Set());
    for (const number of numbers) readers.get(id).add(number);
    if (receipts.has(id)) updateReceipt(id);
  }
  if (!readersDialog.open) return;
  if (receipts.has(shownReceipt)) renderReaders();
  else readersDialog.close();
}

// A message has been seen once half of it is visible, or half a screen of a
// long one, with its images no longer loading. An image that failed counts: some
// formats never show in a browser, and the reader can still open the file.
function onScreen(item, view) {
  const box = item.getBoundingClientRect();
  const visible = Math.min(box.bottom, view.bottom) - Math.max(box.top, view.top);
  return visible > 0 && visible >= Math.min(box.height, view.height) / 2
    && [...item.querySelectorAll('img')].every((image) => image.complete);
}

function checkReads() {
  if (!readTimer) readTimer = setTimeout(noteReads, 300);
}

function noteReads() {
  readTimer = 0;
  if (stopped || document.visibilityState !== 'visible') return;
  const view = log.getBoundingClientRect();
  for (const [id, item] of unread) {
    if (!onScreen(item, view)) continue;
    unread.delete(id);
    toReport.add(id);
  }
  reportReads();
}

function reportReads() {
  if (reporting || !joined || !toReport.size) return;
  lastRef += 1;
  reporting = { ref: lastRef, ids: [...toReport].slice(0, maxReadMarks) };
  socket.send(JSON.stringify({ type: 'read', ref: lastRef, message_ids: reporting.ids }));
}

function messageItem(message) {
  const mine = message.visitor_no === self;
  const fromAdmin = message.visitor_no === 0;
  const item = document.createElement('li');
  item.classList.toggle('mine', mine);
  item.classList.toggle('from-admin', fromAdmin);
  const meta = document.createElement('div');
  meta.className = 'meta';
  meta.textContent = `${memberName(message.visitor_no)}${mine ? '（我）' : ''} · ${formatTime(message.created_at)}`;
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
  if (message.audience < 0) return item;
  if (mine) {
    const row = document.createElement('div');
    row.className = 'sent';
    row.append(receiptButton(message), bubble);
    item.append(row);
  } else {
    unread.set(message.id, item);
  }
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
  lastTop = log.scrollTop;
}

function appendMessages(messages) {
  list.append(...unseen(messages).map(messageItem));
  follow();
  checkReads();
}

function render() {
  const expired = Boolean(room?.expires_at) && Date.now() >= room.expires_at;
  const muted = Boolean(room) && !room.allow_visitor_post;
  const archived = Boolean(room?.archived);
  updateProtection();
  if (room) {
    $('name').textContent = room.name;
    document.title = room.name;
  }
  if (adminMode) {
    $('badge').hidden = false;
    $('badge').textContent = archived ? '管理员 · 已归档' : expired ? '管理员 · 房间已过期' : muted ? '管理员 · 访客禁言中' : '管理员';
  }
  readonlyBanner.hidden = !archived;
  input.disabled = archived || (!adminMode && muted);
  input.placeholder = archived ? '房间已归档，仅可查看历史' : input.disabled ? '管理员已关闭访客发言' : '输入消息…';
  send.disabled = archived || input.disabled || !joined || pending !== null;
  $('attach').disabled = archived || input.disabled || pending !== null;
  fileDraft.hidden = selectedFiles.length === 0;
  updateFilePreview();
  if (pending?.uploading) $('status').textContent = `正在上传文件 ${pending.uploaded + 1}/${pending.files.length}…`;
  else if (joined && $('status').textContent.startsWith('正在上传文件')) $('status').textContent = '已连接';
}

function protectionActive() {
  return document.body.classList.contains('protected');
}

function protectionNotice(text = '防外泄模式：聊天内容已禁止复制、右键和拖拽') {
  showNotice(text);
}

function drawWatermark() {
  if (!protectionActive() || !watermarkIdentity) return;
  const width = window.innerWidth;
  const height = window.innerHeight;
  const ratio = Math.min(window.devicePixelRatio || 1, 2);
  watermark.width = Math.round(width * ratio);
  watermark.height = Math.round(height * ratio);
  const context = watermark.getContext('2d');
  context.setTransform(ratio, 0, 0, ratio, 0, 0);
  context.clearRect(0, 0, width, height);
  context.font = '13px -apple-system, BlinkMacSystemFont, "PingFang SC", "Microsoft YaHei", sans-serif';
  context.fillStyle = 'rgba(71, 85, 105, 0.16)';
  context.textAlign = 'center';
  context.textBaseline = 'middle';
  const now = new Date().toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
  const label = `${watermarkIdentity} · ${now}`;
  context.save();
  context.translate(width / 2, height / 2);
  context.rotate(-Math.PI / 12);
  const span = Math.max(width, height) * 1.4;
  for (let y = -span; y < span; y += 118) {
    for (let x = -span; x < span; x += 270) {
      context.fillText(label, x, y);
    }
  }
  context.restore();
}

function updateProtection() {
  const enabled = Boolean(room?.protected);
  document.body.classList.toggle('protected', enabled);
  if (!enabled) {
    watermarkIdentity = '';
    clearInterval(watermarkTimer);
    watermarkTimer = 0;
    window.removeEventListener('resize', drawWatermark);
    const context = watermark.getContext('2d');
    context?.clearRect(0, 0, watermark.width, watermark.height);
    return;
  }
  const identity = self === null ? '' : memberName(self);
  if (identity !== watermarkIdentity) {
    watermarkIdentity = identity;
    drawWatermark();
  }
  window.addEventListener('resize', drawWatermark, { passive: true });
  if (!watermarkTimer) watermarkTimer = setInterval(drawWatermark, 30000);
}

function protectedSelectionInLog(event) {
  if (!protectionActive()) return false;
  const selection = window.getSelection();
  return Boolean(selection && !selection.isCollapsed && selection.anchorNode && log.contains(selection.anchorNode));
}

document.addEventListener('copy', (event) => {
  if (!protectedSelectionInLog(event)) return;
  event.preventDefault();
  event.clipboardData?.setData('text/plain', '');
  protectionNotice();
});

document.addEventListener('cut', (event) => {
  if (!protectedSelectionInLog(event)) return;
  event.preventDefault();
  protectionNotice();
});

document.addEventListener('contextmenu', (event) => {
  if (protectionActive() && event.target instanceof Element && event.target.closest('#log')) {
    event.preventDefault();
  }
});

document.addEventListener('dragstart', (event) => {
  if (protectionActive() && event.target instanceof Element && event.target.closest('#log')) {
    event.preventDefault();
  }
});

document.addEventListener('selectstart', (event) => {
  if (protectionActive() && event.target instanceof Node && log.contains(event.target)) {
    event.preventDefault();
  }
});

document.addEventListener('keydown', (event) => {
  if (!protectionActive() || !(event.metaKey || event.ctrlKey)) return;
  const key = event.key.toLowerCase();
  if (key === 'p' || key === 's') {
    event.preventDefault();
    protectionNotice('防外泄模式：禁止打印或保存页面');
  }
});

list.addEventListener('click', (event) => {
  if (!protectionActive()) return;
  const link = event.target instanceof Element ? event.target.closest('a[href]') : null;
  if (!link || !list.contains(link)) return;
  event.preventDefault();
  protectionNotice('防外泄模式：附件仅可在页面内查看，不能下载或打开原图');
});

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
        receipts.clear();
        unread.clear();
        list.replaceChildren();
        oldest = newest = 0;
        older.hidden = !event.has_more;
        stick = true;
      }
      appendMessages(event.messages);
      applyReads(event.reads);
      reportReads();
      $('status').textContent = '已连接';
      if (!enterNotificationRequested) {
        enterNotificationRequested = true;
        void requestNotificationPermissionOnEnter();
      }
      break;
    case 'message':
      appendMessages([event.message]);
      showMessageNotification(event.message);
      break;
    case 'reads':
      applyReads(event.reads);
      return;
    case 'room':
      room = event.room;
      break;
    case 'ack':
      if (reporting?.ref === event.ref) {
        for (const id of reporting.ids) toReport.delete(id);
        reporting = null;
        reportReads();
        return;
      }
      if (pending?.ref === event.ref) settle();
      break;
    case 'error':
      if (reporting?.ref === event.ref) {
        reporting = null;
        setTimeout(reportReads, 5000);
        return;
      }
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
  reporting = null;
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
  socket.onopen = () => socket.send(JSON.stringify({ type: 'hello', visitor_id: visitorId, after: newest, oldest }));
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
// Only scrolling up stops the log from following new messages. A gap alone may
// just mean that an image has loaded since this event was queued.
log.addEventListener('scroll', () => {
  if (log.scrollHeight - log.scrollTop - log.clientHeight < 80) stick = true;
  else if (log.scrollTop < lastTop) stick = false;
  lastTop = log.scrollTop;
  checkReads();
}, { passive: true });
const layout = new ResizeObserver(() => {
  follow();
  checkReads();
});
layout.observe(log);
layout.observe(list);
for (const type of ['load', 'error']) list.addEventListener(type, checkReads, true);
readersDialog.addEventListener('click', (event) => {
  if (event.target === readersDialog) readersDialog.close();
});

older.addEventListener('click', async () => {
  const asked = generation;
  older.disabled = true;
  try {
    const response = await fetch(`${api}/messages?before=${oldest}`, {
      headers: adminMode ? {} : { 'X-Visitor-ID': visitorId },
    });
    if (!response.ok) throw new Error();
    const page = await response.json();
    if (asked !== generation) return;
    const height = log.scrollHeight;
    list.prepend(...unseen(page.messages).map(messageItem));
    older.hidden = !page.has_more;
    log.scrollTop += log.scrollHeight - height;
    applyReads(page.reads);
    checkReads();
  } catch {
    showNotice('加载失败，请重试');
  } finally {
    older.disabled = false;
  }
});

document.addEventListener('visibilitychange', () => {
  updateNotifyButton();
  if (document.visibilityState !== 'visible') return;
  checkAlive();
  open();
  checkReads();
});
window.addEventListener('focus', updateNotifyButton);
window.addEventListener('online', reconnect);
setInterval(checkAlive, 5000);
if (adminMode) setInterval(render, 10000);

$('back').hidden = !adminMode;
notifyButton.addEventListener('click', toggleNotifications);
updateNotifyButton();
open();
