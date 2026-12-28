package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const (
	maxNameRunes = 60
	nobody       = -1
)

// The zero Upgrader rejects cross-origin handshakes.
var upgrader = websocket.Upgrader{}

type roomInput struct {
	Name             string `json:"name"`
	AllowVisitorPost bool   `json:"allow_visitor_post"`
	Protected        bool   `json:"protected"`
	ExpiresAt        int64  `json:"expires_at"`
}

func readRoomInput(w http.ResponseWriter, r *http.Request) (roomInput, bool) {
	var in roomInput
	if !readJSON(w, r, &in) {
		return in, false
	}
	in.Name = strings.TrimSpace(in.Name)
	if utf8.RuneCountInString(in.Name) > maxNameRunes {
		writeError(w, http.StatusBadRequest, "房间名称最多 60 个字")
		return in, false
	}
	if in.ExpiresAt < 0 {
		writeError(w, http.StatusBadRequest, "过期时间无效")
		return in, false
	}
	return in, true
}

func roomDisplayName(name string) string {
	if name == "" {
		return randomToken()
	}
	return name
}

func randomToken() string {
	buf := make([]byte, 16)
	rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

func (a *App) listRooms(w http.ResponseWriter, r *http.Request) {
	rooms, err := a.store.Rooms()
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rooms": rooms, "public_url": a.publicURL})
}

func (a *App) createRoom(w http.ResponseWriter, r *http.Request) {
	in, ok := readRoomInput(w, r)
	if !ok {
		return
	}
	if in.ExpiresAt != 0 && in.ExpiresAt <= time.Now().UnixMilli() {
		writeError(w, http.StatusBadRequest, "过期时间必须晚于现在")
		return
	}
	room, err := a.store.CreateRoom(randomToken(), roomDisplayName(in.Name), in.AllowVisitorPost, in.Protected, in.ExpiresAt)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, room)
}

func (a *App) updateRoom(w http.ResponseWriter, r *http.Request) {
	in, ok := readRoomInput(w, r)
	if !ok {
		return
	}
	room, err := a.hub.UpdateRoom(r.PathValue("token"), roomDisplayName(in.Name), in.AllowVisitorPost, in.Protected, in.ExpiresAt)
	switch {
	case errors.Is(err, errNotFound):
		writeError(w, http.StatusNotFound, "房间不存在")
	case err != nil:
		internalError(w, err)
	default:
		writeJSON(w, http.StatusOK, room)
	}
}

func (a *App) archiveRoom(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Archived bool `json:"archived"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	room, err := a.hub.SetRoomArchived(r.PathValue("token"), in.Archived)
	switch {
	case errors.Is(err, errNotFound):
		writeError(w, http.StatusNotFound, "房间不存在")
	case err != nil:
		internalError(w, err)
	default:
		writeJSON(w, http.StatusOK, room)
	}
}

func (a *App) findRoom(w http.ResponseWriter, r *http.Request) (Room, bool) {
	room, err := a.store.Room(r.PathValue("token"))
	switch {
	case errors.Is(err, errNotFound):
		writeError(w, http.StatusNotFound, "房间不存在")
	case err != nil:
		internalError(w, err)
	default:
		return room, true
	}
	return room, false
}

// findOpenRoom is findRoom for visitors, who are shut out once a room expires.
func (a *App) findOpenRoom(w http.ResponseWriter, r *http.Request) (Room, bool) {
	room, ok := a.findRoom(w, r)
	if ok && room.Expired() {
		writeError(w, http.StatusGone, errExpired.Error())
		return room, false
	}
	return room, ok
}

func (a *App) adminRoom(w http.ResponseWriter, r *http.Request) {
	if room, ok := a.findRoom(w, r); ok {
		writeJSON(w, http.StatusOK, room)
	}
}

func (a *App) visitorRoom(w http.ResponseWriter, r *http.Request) {
	if room, ok := a.findOpenRoom(w, r); ok {
		writeJSON(w, http.StatusOK, room)
	}
}

func (a *App) adminHistory(w http.ResponseWriter, r *http.Request) {
	if room, ok := a.findRoom(w, r); ok {
		a.writeHistory(w, r, room, 0)
	}
}

// visitorHistory needs no visitor id, but only shows who read a message to the
// visitor who sent it.
func (a *App) visitorHistory(w http.ResponseWriter, r *http.Request) {
	if !a.hub.limits.history(ipKey(clientIP(r, a.trustedProxies))) {
		writeError(w, http.StatusTooManyRequests, "加载过于频繁，请稍后再试")
		return
	}
	room, ok := a.findOpenRoom(w, r)
	if !ok {
		return
	}
	viewer, err := a.store.FindVisitor(room.ID, r.Header.Get("X-Visitor-ID"))
	if errors.Is(err, errNotFound) {
		viewer = nobody
	} else if err != nil {
		internalError(w, err)
		return
	}
	a.writeHistory(w, r, room, viewer)
}

func (a *App) writeHistory(w http.ResponseWriter, r *http.Request, room Room, viewer int) {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	messages, hasMore, err := a.store.History(room.ID, before, pageSize)
	if err != nil {
		internalError(w, err)
		return
	}
	reads := []MessageReads{}
	if len(messages) > 0 {
		reads, err = a.store.Reads(room.ID, viewer, messages[0].ID, messages[len(messages)-1].ID)
		if err != nil {
			internalError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": messages, "has_more": hasMore, "reads": reads})
}

func (a *App) adminSocket(w http.ResponseWriter, r *http.Request) {
	if room, ok := a.findRoom(w, r); ok {
		a.serveSocket(w, r, room.Token, true, "")
	}
}

func (a *App) visitorSocket(w http.ResponseWriter, r *http.Request) {
	room, ok := a.findOpenRoom(w, r)
	if !ok {
		return
	}
	ip := ipKey(clientIP(r, a.trustedProxies))
	if !a.hub.limits.connect(ip) {
		writeError(w, http.StatusTooManyRequests, "连接过于频繁，请稍后再试")
		return
	}
	defer a.hub.limits.disconnect(ip)
	a.serveSocket(w, r, room.Token, false, ip)
}

func (a *App) serveSocket(w http.ResponseWriter, r *http.Request, token string, admin bool, ip string) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	a.hub.Serve(conn, token, admin, ip)
}
