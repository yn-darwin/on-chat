package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const (
	pageSize          = 50
	maxCatchUp        = 500
	maxReadSync       = 200
	maxReadMarks      = 50
	maxPendingReads   = 10000
	maxBodyRunes      = 2000
	maxAttachments    = 10
	maxFrameSize      = 16 << 10
	sendBuffer        = 64
	visitorBurst      = 5
	visitorRate       = 1.0
	helloTimeout      = 10 * time.Second
	writeTimeout      = 10 * time.Second
	pongTimeout       = 60 * time.Second
	pingInterval      = 25 * time.Second
	closeGrace        = 2 * time.Second
	readFlushInterval = 500 * time.Millisecond
	defaultOrphanTTL  = 24 * time.Hour
)

// Browsers hide protocol pings from scripts, so clients also get one they can
// see; silence then tells them the connection is dead.
var heartbeat = []byte(`{"type":"ping"}`)

type userError string

func (e userError) Error() string { return string(e) }

const (
	errMuted       = userError("当前房间仅管理员可以发言")
	errExpired     = userError("房间已过期")
	errArchived    = userError("房间已归档，仅可查看历史")
	errLength      = userError("消息不能为空，且最多 2000 字")
	errAttachment  = userError("文件不存在或已被发送")
	errAttachments = userError("一条消息最多附带 10 个文件")
	errTooFast     = userError("发送太快了，请稍后再试")
	errClosed      = userError("连接已关闭")
	errVisitorID   = userError("无效的访客标识")
	errReadMarks   = userError("一次最多标记 50 条已读")
)

var visitorIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Hub fans messages out to the connected clients of each room. Its mutex is held
// across "write to SQLite, then broadcast", so every client sees messages in id
// order and a joining client gets neither gaps nor duplicates.
type Hub struct {
	store     *Store
	limits    *ipLimiter
	orphanTTL time.Duration

	mu     sync.Mutex
	rooms  map[int64]*liveRoom
	reads  map[ReadMark]struct{}
	closed bool
}

type liveRoom struct {
	expiresAt int64
	clients   map[*client]struct{}
}

type client struct {
	conn      *websocket.Conn
	send      chan []byte
	token     string
	admin     bool
	ip        string
	roomID    int64
	visitorNo int
}

func NewHub(store *Store) *Hub {
	return &Hub{
		store:     store,
		limits:    newIPLimiter(),
		orphanTTL: defaultOrphanTTL,
		rooms:     map[int64]*liveRoom{},
		reads:     map[ReadMark]struct{}{},
	}
}

// Serve runs one connection until it closes. ip is a visitor's rate limit key.
func (h *Hub) Serve(conn *websocket.Conn, token string, admin bool, ip string) {
	defer conn.Close()
	conn.SetReadLimit(maxFrameSize)
	conn.SetReadDeadline(time.Now().Add(helloTimeout))
	var hello struct {
		Type      string `json:"type"`
		VisitorID string `json:"visitor_id"`
		After     int64  `json:"after"`
		Oldest    int64  `json:"oldest"`
	}
	if err := conn.ReadJSON(&hello); err != nil || hello.Type != "hello" {
		return
	}
	c := &client{conn: conn, send: make(chan []byte, sendBuffer), token: token, admin: admin, ip: ip}
	if err := h.join(c, hello.VisitorID, hello.After, hello.Oldest); err != nil {
		var expected userError
		if !errors.As(err, &expected) {
			log.Printf("join room: %v", err)
		}
		return
	}

	readDone := make(chan struct{})
	go c.writePump(readDone)
	defer close(readDone)
	defer h.leave(c)

	extend := func(string) error { return conn.SetReadDeadline(time.Now().Add(pongTimeout)) }
	extend("")
	conn.SetPongHandler(extend)
	limit := newRateLimit(visitorBurst, visitorRate)
	for {
		var in struct {
			Type          string  `json:"type"`
			Ref           int64   `json:"ref"`
			Body          string  `json:"body"`
			AttachmentIDs []int64 `json:"attachment_ids"`
			MessageIDs    []int64 `json:"message_ids"`
		}
		if err := conn.ReadJSON(&in); err != nil {
			return
		}
		if in.Type == "read" {
			h.reply(c, in.Ref, h.read(c, in.MessageIDs))
			continue
		}
		if in.Type != "send" {
			continue
		}
		body := strings.TrimSpace(in.Body)
		var err error
		switch {
		case (body == "" && len(in.AttachmentIDs) == 0) || utf8.RuneCountInString(body) > maxBodyRunes:
			err = errLength
		case len(in.AttachmentIDs) > maxAttachments:
			err = errAttachments
		case !validAttachmentIDs(in.AttachmentIDs):
			err = errAttachment
		case !c.admin && !(limit.allow() && h.limits.send(c.ip)):
			err = errTooFast
		default:
			err = h.post(c, body, in.AttachmentIDs)
		}
		h.reply(c, in.Ref, err)
	}
}

// join admits a client that already shows the messages from oldest to after, or
// none if after is 0.
func (h *Hub) join(c *client, visitorID string, after, oldest int64) error {
	if !c.admin && !visitorIDPattern.MatchString(visitorID) {
		return errVisitorID
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errClosed
	}
	room, err := h.store.Room(c.token)
	if err != nil {
		return err
	}
	if !c.admin {
		if room.Expired() {
			return errExpired
		}
		if c.visitorNo, err = h.store.VisitorNo(room.ID, visitorID); err != nil {
			return err
		}
	}
	messages, hasMore, reset, err := h.backlog(room.ID, after)
	if err != nil {
		return err
	}
	if reset && len(messages) > 0 {
		oldest = messages[0].ID
	}
	reads, err := h.store.Reads(room.ID, c.visitorNo, oldest, math.MaxInt64)
	if err != nil {
		return err
	}
	live := h.rooms[room.ID]
	if live == nil {
		live = &liveRoom{clients: map[*client]struct{}{}}
		h.rooms[room.ID] = live
	}
	live.expiresAt = room.ExpiresAt
	live.clients[c] = struct{}{}
	c.roomID = room.ID
	c.send <- encode(map[string]any{
		"type": "welcome", "self": c.visitorNo, "room": room,
		"messages": messages, "has_more": hasMore, "reset": reset, "reads": reads,
	})
	return nil
}

// backlog is what a connecting client still needs: the messages after the last
// one it has, or the newest page (reset) if it has none or has fallen too far behind.
func (h *Hub) backlog(roomID, after int64) (messages []Message, hasMore, reset bool, err error) {
	if after > 0 {
		messages, err = h.store.MessagesAfter(roomID, after, maxCatchUp+1)
		if err != nil || len(messages) <= maxCatchUp {
			return messages, false, false, err
		}
	}
	messages, hasMore, err = h.store.History(roomID, 0, pageSize)
	return messages, hasMore, true, err
}

func validAttachmentIDs(ids []int64) bool {
	seen := map[int64]bool{}
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func (h *Hub) post(c *client, body string, attachmentIDs []int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.joinedLocked(c) {
		return errClosed
	}
	room, err := h.store.Room(c.token)
	if err != nil {
		return err
	}
	if !c.admin {
		if room.Expired() {
			return errExpired
		}
		if !room.AllowVisitorPost {
			return errMuted
		}
	}
	if room.Archived {
		return errArchived
	}
	attachments := make([]Attachment, 0, len(attachmentIDs))
	for _, attachmentID := range attachmentIDs {
		stored, err := h.store.Attachment(room.ID, attachmentID)
		if errors.Is(err, errNotFound) {
			return errAttachment
		}
		if err != nil {
			return err
		}
		attachments = append(attachments, stored)
	}
	messages, err := h.store.AddMessages(room.ID, c.visitorNo, body, attachments)
	if errors.Is(err, errAttachmentUsed) {
		return errAttachment
	}
	if err != nil {
		return err
	}
	for _, message := range messages {
		h.broadcastLocked(room.ID, encode(map[string]any{"type": "message", "message": message}))
	}
	return nil
}

// read notes which messages c has seen. Run saves the notes in batches, so a
// message seen by a full room costs one write rather than one per reader.
func (h *Hub) read(c *client, messageIDs []int64) error {
	if len(messageIDs) > maxReadMarks {
		return errReadMarks
	}
	if !c.admin && !h.limits.read(c.ip, len(messageIDs)) {
		return errTooFast
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.joinedLocked(c) {
		return errClosed
	}
	if len(h.reads)+len(messageIDs) > maxPendingReads {
		return errTooFast
	}
	for _, messageID := range messageIDs {
		h.reads[ReadMark{RoomID: c.roomID, MessageID: messageID, Reader: c.visitorNo}] = struct{}{}
	}
	return nil
}

func (h *Hub) flushReads() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.flushReadsLocked()
}

// flushReadsLocked saves the noted reads and tells the senders, and nobody else,
// who has now seen their messages. If saving fails, the next flush tries again.
func (h *Hub) flushReadsLocked() {
	if len(h.reads) == 0 {
		return
	}
	added, err := h.store.MarkRead(slices.Collect(maps.Keys(h.reads)))
	if err != nil {
		log.Printf("mark read: %v", err)
		return
	}
	clear(h.reads)
	type member struct {
		roomID    int64
		visitorNo int
	}
	news := map[member][]MessageReads{}
	for _, mark := range added {
		sender := member{mark.RoomID, mark.Sender}
		news[sender] = append(news[sender], MessageReads{ID: mark.MessageID, Readers: []int{mark.Reader}})
	}
	for sender, reads := range news {
		live := h.rooms[sender.roomID]
		if live == nil {
			continue
		}
		event := encode(map[string]any{"type": "reads", "reads": reads})
		for c := range live.clients {
			if c.visitorNo == sender.visitorNo {
				h.sendLocked(c, event)
			}
		}
	}
}

func (h *Hub) reply(c *client, ref int64, err error) {
	event := map[string]any{"type": "ack", "ref": ref}
	if err != nil {
		var visible userError
		if !errors.As(err, &visible) {
			log.Printf("post message: %v", err)
			visible = "发送失败，请稍后重试"
		}
		event = map[string]any{"type": "error", "ref": ref, "error": visible}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sendLocked(c, encode(event))
}

func (h *Hub) UpdateRoom(token, name string, allowVisitorPost, protected bool, expiresAt int64) (Room, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	room, err := h.store.UpdateRoom(token, name, allowVisitorPost, protected, expiresAt)
	if err != nil {
		return Room{}, err
	}
	if live := h.rooms[room.ID]; live != nil {
		live.expiresAt = room.ExpiresAt
		h.broadcastLocked(room.ID, encode(map[string]any{"type": "room", "room": room}))
		if room.Expired() {
			h.expireLocked(room.ID)
		}
	}
	return room, nil
}

func (h *Hub) SetRoomArchived(token string, archived bool) (Room, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	room, err := h.store.SetRoomArchived(token, archived)
	if err != nil {
		return Room{}, err
	}
	h.broadcastLocked(room.ID, encode(map[string]any{"type": "room", "room": room}))
	return room, nil
}

// Run does the periodic housekeeping.
func (h *Hub) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	readTicker := time.NewTicker(readFlushInterval)
	defer readTicker.Stop()
	orphanTTL := h.orphanTTL
	if orphanTTL <= 0 {
		orphanTTL = defaultOrphanTTL
	}
	pruneInterval := min(time.Hour, orphanTTL)
	lastPrune := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-readTicker.C:
			h.flushReads()
		case <-ticker.C:
			h.expireRooms()
			h.limits.prune()
			if time.Since(lastPrune) >= pruneInterval {
				if err := h.store.PruneOrphanAttachments(time.Now().Add(-orphanTTL)); err != nil {
					log.Printf("prune attachments: %v", err)
				}
				lastPrune = time.Now()
			}
		}
	}
}

// expireRooms disconnects the visitors of rooms whose time is up.
func (h *Hub) expireRooms() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now().UnixMilli()
	for id, live := range h.rooms {
		if live.expiresAt != 0 && live.expiresAt <= now {
			h.expireLocked(id)
		}
	}
}

func (h *Hub) expireLocked(roomID int64) {
	live := h.rooms[roomID]
	if live == nil {
		return
	}
	notice := encode(map[string]any{"type": "closed", "reason": "expired"})
	for c := range live.clients {
		if !c.admin {
			h.sendLocked(c, notice)
			h.removeLocked(c)
		}
	}
}

func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.flushReadsLocked()
	h.closed = true
	for _, live := range h.rooms {
		for c := range live.clients {
			h.removeLocked(c)
		}
	}
}

func (h *Hub) leave(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(c)
}

func (h *Hub) joinedLocked(c *client) bool {
	live := h.rooms[c.roomID]
	if live == nil {
		return false
	}
	_, ok := live.clients[c]
	return ok
}

func (h *Hub) broadcastLocked(roomID int64, data []byte) {
	if live := h.rooms[roomID]; live != nil {
		for c := range live.clients {
			h.sendLocked(c, data)
		}
	}
}

// sendLocked never blocks: a client too slow to keep up is dropped and catches
// up when it reconnects.
func (h *Hub) sendLocked(c *client, data []byte) {
	if !h.joinedLocked(c) {
		return
	}
	select {
	case c.send <- data:
	default:
		h.removeLocked(c)
	}
}

func (h *Hub) removeLocked(c *client) {
	if !h.joinedLocked(c) {
		return
	}
	live := h.rooms[c.roomID]
	delete(live.clients, c)
	close(c.send)
	if len(live.clients) == 0 {
		delete(h.rooms, c.roomID)
	}
}

func (c *client) writePump(readDone <-chan struct{}) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	defer c.conn.Close()
	write := func(kind int, data []byte) error {
		c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		return c.conn.WriteMessage(kind, data)
	}
	for {
		select {
		case data, ok := <-c.send:
			if !ok {
				write(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				select {
				case <-readDone:
				case <-time.After(closeGrace):
				}
				return
			}
			if write(websocket.TextMessage, data) != nil {
				return
			}
		case <-ticker.C:
			if write(websocket.PingMessage, nil) != nil || write(websocket.TextMessage, heartbeat) != nil {
				return
			}
		}
	}
}

func encode(event map[string]any) []byte {
	data, err := json.Marshal(event)
	if err != nil {
		panic(err)
	}
	return data
}
