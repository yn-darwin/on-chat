package main

import (
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var errNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS rooms (
	id                 INTEGER PRIMARY KEY,
	token              TEXT    NOT NULL UNIQUE,
	name               TEXT    NOT NULL,
	allow_visitor_post INTEGER NOT NULL,
	expires_at         INTEGER NOT NULL,
	created_at         INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS visitors (
	room_id    INTEGER NOT NULL REFERENCES rooms(id),
	visitor_id TEXT    NOT NULL,
	number     INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (room_id, visitor_id),
	UNIQUE (room_id, number)
);
CREATE TABLE IF NOT EXISTS messages (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	room_id    INTEGER NOT NULL REFERENCES rooms(id),
	visitor_no INTEGER NOT NULL,
	body       TEXT    NOT NULL,
	attachment_id INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_by_room ON messages (room_id, id);
CREATE TABLE IF NOT EXISTS attachments (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	room_id    INTEGER NOT NULL REFERENCES rooms(id),
	name       TEXT    NOT NULL,
	mime       TEXT    NOT NULL,
	size       INTEGER NOT NULL,
	data       BLOB    NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS attachments_by_room ON attachments (room_id, id);
CREATE TABLE IF NOT EXISTS message_attachments (
	message_id    INTEGER NOT NULL REFERENCES messages(id),
	attachment_id INTEGER NOT NULL UNIQUE REFERENCES attachments(id),
	position      INTEGER NOT NULL,
	PRIMARY KEY (message_id, position)
);
`

type Room struct {
	ID               int64  `json:"-"`
	Token            string `json:"token"`
	Name             string `json:"name"`
	AllowVisitorPost bool   `json:"allow_visitor_post"`
	ExpiresAt        int64  `json:"expires_at"`
	CreatedAt        int64  `json:"created_at"`
}

func (r Room) Expired() bool {
	return r.ExpiresAt != 0 && time.Now().UnixMilli() >= r.ExpiresAt
}

type Message struct {
	ID          int64        `json:"id"`
	VisitorNo   int          `json:"visitor_no"`
	Body        string       `json:"body"`
	CreatedAt   int64        `json:"created_at"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

type Attachment struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	Size int64  `json:"size"`
}

type Store struct {
	db             *sql.DB
	attachmentsDir string
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS messages_one_attachment ON messages (attachment_id) WHERE attachment_id <> 0`); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO message_attachments (message_id, attachment_id, position)
		SELECT id, attachment_id, 0 FROM messages WHERE attachment_id <> 0`); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{
		db:             db,
		attachmentsDir: filepath.Join(filepath.Dir(path), "attachments"),
	}, nil
}

func migrate(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(messages)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		if name == "attachment_id" {
			return rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(`ALTER TABLE messages ADD COLUMN attachment_id INTEGER NOT NULL DEFAULT 0`)
	return err
}

func (s *Store) Close() error {
	return s.db.Close()
}

const selectRooms = `SELECT id, token, name, allow_visitor_post, expires_at, created_at FROM rooms`

func scanRoom(row interface{ Scan(...any) error }) (Room, error) {
	var room Room
	err := row.Scan(&room.ID, &room.Token, &room.Name, &room.AllowVisitorPost, &room.ExpiresAt, &room.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotFound
	}
	return room, err
}

func (s *Store) Room(token string) (Room, error) {
	return scanRoom(s.db.QueryRow(selectRooms+` WHERE token = ?`, token))
}

func (s *Store) Rooms() ([]Room, error) {
	rows, err := s.db.Query(selectRooms + ` ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rooms := []Room{}
	for rows.Next() {
		room, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		rooms = append(rooms, room)
	}
	return rooms, rows.Err()
}

func (s *Store) CreateRoom(token, name string, allowVisitorPost bool, expiresAt int64) (Room, error) {
	_, err := s.db.Exec(`INSERT INTO rooms (token, name, allow_visitor_post, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		token, name, allowVisitorPost, expiresAt, time.Now().UnixMilli())
	if err != nil {
		return Room{}, err
	}
	return s.Room(token)
}

func (s *Store) UpdateRoom(token, name string, allowVisitorPost bool, expiresAt int64) (Room, error) {
	_, err := s.db.Exec(`UPDATE rooms SET name = ?, allow_visitor_post = ?, expires_at = ? WHERE token = ?`,
		name, allowVisitorPost, expiresAt, token)
	if err != nil {
		return Room{}, err
	}
	return s.Room(token)
}

func (s *Store) VisitorNo(roomID int64, visitorID string) (int, error) {
	_, err := s.db.Exec(`
		INSERT INTO visitors (room_id, visitor_id, number, created_at)
		SELECT ?1, ?2, COALESCE(MAX(number), 0) + 1, ?3 FROM visitors WHERE room_id = ?1
		ON CONFLICT (room_id, visitor_id) DO NOTHING`,
		roomID, visitorID, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	var number int
	err = s.db.QueryRow(`SELECT number FROM visitors WHERE room_id = ? AND visitor_id = ?`, roomID, visitorID).Scan(&number)
	return number, err
}

var errAttachmentUsed = errors.New("attachment already used by a message")

func (s *Store) AddMessage(roomID int64, visitorNo int, body string, attachments []Attachment) (Message, error) {
	messages, err := s.AddMessages(roomID, visitorNo, body, attachments)
	if err != nil {
		return Message{}, err
	}
	return messages[0], nil
}

// AddMessages stores text and every attachment as separate messages, in that
// order. All rows commit together.
func (s *Store) AddMessages(roomID int64, visitorNo int, body string, attachments []Attachment) ([]Message, error) {
	createdAt := time.Now().UnixMilli()
	count := len(attachments)
	if body != "" {
		count++
	}
	messages := make([]Message, 0, count)
	if body != "" {
		messages = append(messages, Message{VisitorNo: visitorNo, Body: body, CreatedAt: createdAt})
	}
	for _, attachment := range attachments {
		messages = append(messages, Message{VisitorNo: visitorNo, CreatedAt: createdAt, Attachments: []Attachment{attachment}})
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	for _, attachment := range attachments {
		if attachment.ID == 0 {
			continue
		}
		var used int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM message_attachments WHERE attachment_id = ?`, attachment.ID).Scan(&used); err != nil {
			return nil, err
		}
		if used != 0 {
			return nil, errAttachmentUsed
		}
	}
	for index := range messages {
		var firstID int64
		if len(messages[index].Attachments) == 1 {
			firstID = messages[index].Attachments[0].ID
		}
		result, err := tx.Exec(`INSERT INTO messages (room_id, visitor_no, body, attachment_id, created_at) VALUES (?, ?, ?, ?, ?)`,
			roomID, visitorNo, messages[index].Body, firstID, createdAt)
		if err != nil {
			return nil, err
		}
		messages[index].ID, err = result.LastInsertId()
		if err != nil {
			return nil, err
		}
		if firstID != 0 {
			if _, err := tx.Exec(`INSERT INTO message_attachments (message_id, attachment_id, position) VALUES (?, ?, 0)`,
				messages[index].ID, firstID); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return messages, nil
}

func (s *Store) ensureAttachmentsDir() (string, error) {
	if err := os.MkdirAll(s.attachmentsDir, 0o700); err != nil {
		return "", err
	}
	return s.attachmentsDir, nil
}

func (s *Store) attachmentPath(id int64) string {
	return filepath.Join(s.attachmentsDir, strconv.FormatInt(id, 10))
}

func (s *Store) CreateAttachment(roomID int64, name, mime string, data []byte) (Attachment, error) {
	attachment := Attachment{Name: name, MIME: mime, Size: int64(len(data))}
	result, err := s.db.Exec(`INSERT INTO attachments (room_id, name, mime, size, data, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		roomID, name, mime, attachment.Size, data, time.Now().UnixMilli())
	if err != nil {
		return Attachment{}, err
	}
	attachment.ID, err = result.LastInsertId()
	return attachment, err
}

func (s *Store) CreateAttachmentFile(roomID int64, name, mime string, size int64, tempPath string) (Attachment, error) {
	attachment := Attachment{Name: name, MIME: mime, Size: size}
	result, err := s.db.Exec(`INSERT INTO attachments (room_id, name, mime, size, data, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		roomID, name, mime, size, []byte{}, time.Now().UnixMilli())
	if err != nil {
		return Attachment{}, err
	}
	attachment.ID, err = result.LastInsertId()
	if err != nil {
		return Attachment{}, err
	}
	if err := os.Rename(tempPath, s.attachmentPath(attachment.ID)); err != nil {
		_, _ = s.db.Exec(`DELETE FROM attachments WHERE id = ?`, attachment.ID)
		return Attachment{}, err
	}
	return attachment, nil
}

func scanAttachment(row interface{ Scan(...any) error }) (Attachment, error) {
	var attachment Attachment
	err := row.Scan(&attachment.ID, &attachment.Name, &attachment.MIME, &attachment.Size)
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotFound
	}
	return attachment, err
}

func (s *Store) Attachment(roomID, id int64) (Attachment, error) {
	return scanAttachment(s.db.QueryRow(`SELECT id, name, mime, size FROM attachments WHERE id = ? AND room_id = ?`, id, roomID))
}

func (s *Store) OpenAttachment(roomID, id int64) (Attachment, *os.File, []byte, error) {
	attachment, err := s.Attachment(roomID, id)
	if err != nil {
		return Attachment{}, nil, nil, err
	}
	file, err := os.Open(s.attachmentPath(id))
	if err == nil {
		return attachment, file, nil, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Attachment{}, nil, nil, err
	}
	// Fall back to legacy attachments stored inline in SQLite.
	var data []byte
	err = s.db.QueryRow(`SELECT data FROM attachments WHERE id = ? AND room_id = ?`, id, roomID).Scan(&data)
	return attachment, nil, data, err
}

func (s *Store) PruneOrphanAttachments(olderThan time.Time) error {
	rows, err := s.db.Query(`SELECT id FROM attachments WHERE created_at < ? AND NOT EXISTS (
		SELECT 1 FROM message_attachments WHERE message_attachments.attachment_id = attachments.id
	)`, olderThan.UnixMilli())
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(ids) == 0 {
		return nil
	}
	if _, err := s.db.Exec(`DELETE FROM attachments WHERE created_at < ? AND NOT EXISTS (
		SELECT 1 FROM message_attachments WHERE message_attachments.attachment_id = attachments.id
	)`, olderThan.UnixMilli()); err != nil {
		return err
	}
	for _, id := range ids {
		_ = os.Remove(s.attachmentPath(id))
	}
	return nil
}

const selectMessages = `SELECT id, visitor_no, body, created_at FROM messages`

// History returns up to limit messages older than before (0 means the newest),
// oldest first, and reports whether even older ones exist.
func (s *Store) History(roomID, before int64, limit int) ([]Message, bool, error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	messages, err := s.queryMessages(selectMessages+` WHERE room_id = ? AND id < ? ORDER BY id DESC LIMIT ?`,
		roomID, before, limit+1)
	if err != nil {
		return nil, false, err
	}
	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}
	slices.Reverse(messages)
	return messages, hasMore, nil
}

func (s *Store) MessagesAfter(roomID, after int64, limit int) ([]Message, error) {
	return s.queryMessages(selectMessages+` WHERE room_id = ? AND id > ? ORDER BY id LIMIT ?`, roomID, after, limit)
}

func (s *Store) queryMessages(query string, args ...any) ([]Message, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		var message Message
		if err := rows.Scan(&message.ID, &message.VisitorNo, &message.Body, &message.CreatedAt); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := s.loadAttachments(messages); err != nil {
		return nil, err
	}
	return messages, nil
}

func (s *Store) loadAttachments(messages []Message) error {
	if len(messages) == 0 {
		return nil
	}
	ids := make([]any, len(messages))
	byMessage := make(map[int64]int, len(messages))
	for index := range messages {
		ids[index] = messages[index].ID
		byMessage[messages[index].ID] = index
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := s.db.Query(`SELECT ma.message_id, a.id, a.name, a.mime, a.size
		FROM message_attachments ma JOIN attachments a ON a.id = ma.attachment_id
		WHERE ma.message_id IN (`+placeholders+`) ORDER BY ma.message_id, ma.position`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var messageID int64
		var attachment Attachment
		if err := rows.Scan(&messageID, &attachment.ID, &attachment.Name, &attachment.MIME, &attachment.Size); err != nil {
			return err
		}
		index := byMessage[messageID]
		messages[index].Attachments = append(messages[index].Attachments, attachment)
	}
	return rows.Err()
}
