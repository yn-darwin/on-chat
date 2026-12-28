package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxFileNameRunes = 200

var imageTypes = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/gif":  true,
	"image/webp": true,
}

func (a *App) adminUpload(w http.ResponseWriter, r *http.Request) {
	if room, ok := a.findRoom(w, r); ok {
		a.upload(w, r, room)
	}
}

func (a *App) visitorUpload(w http.ResponseWriter, r *http.Request) {
	room, ok := a.findOpenRoom(w, r)
	if !ok {
		return
	}
	if !room.AllowVisitorPost {
		writeError(w, http.StatusForbidden, errMuted.Error())
		return
	}
	ip := ipKey(clientIP(r, a.trustedProxies))
	if !a.hub.limits.upload(ip) {
		writeError(w, http.StatusTooManyRequests, "上传过于频繁，请稍后再试")
		return
	}
	a.upload(w, r, room)
}

func (a *App) upload(w http.ResponseWriter, r *http.Request, room Room) {
	if room.Archived {
		writeError(w, http.StatusForbidden, errArchived.Error())
		return
	}
	if r.Header.Get("X-Onchat-Upload") != "1" {
		writeError(w, http.StatusUnsupportedMediaType, "请使用页面中的上传控件")
		return
	}
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "上传格式错误")
		return
	}
	var filePart *multipart.Part
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "上传格式错误")
			return
		}
		if part.FormName() == "file" {
			filePart = part
			break
		}
		part.Close()
	}
	if filePart == nil {
		writeError(w, http.StatusBadRequest, "请选择要上传的文件")
		return
	}
	defer filePart.Close()

	head := make([]byte, 512)
	headLen, err := io.ReadFull(filePart, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		writeError(w, http.StatusBadRequest, "读取文件失败")
		return
	}
	if headLen == 0 {
		writeError(w, http.StatusBadRequest, "不能上传空文件")
		return
	}
	head = head[:headLen]
	if a.maxUploadBytes > 0 && int64(headLen) > a.maxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, uploadLimitError(a.maxUploadBytes))
		return
	}

	dir, err := a.store.ensureAttachmentsDir()
	if err != nil {
		internalError(w, err)
		return
	}
	tmp, err := os.CreateTemp(dir, "upload-*.tmp")
	if err != nil {
		internalError(w, err)
		return
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	written, err := tmp.Write(head)
	if err != nil {
		tmp.Close()
		internalError(w, err)
		return
	}
	var src io.Reader = filePart
	if a.maxUploadBytes > 0 {
		src = io.LimitReader(filePart, a.maxUploadBytes-int64(written)+1)
	}
	rest, err := io.Copy(tmp, src)
	if err != nil {
		tmp.Close()
		writeError(w, http.StatusBadRequest, "读取文件失败")
		return
	}
	totalSize := int64(written) + rest
	if a.maxUploadBytes > 0 && totalSize > a.maxUploadBytes {
		tmp.Close()
		writeError(w, http.StatusRequestEntityTooLarge, uploadLimitError(a.maxUploadBytes))
		return
	}
	if err := tmp.Close(); err != nil {
		internalError(w, err)
		return
	}

	name := cleanFileName(filePart.FileName())
	detected := http.DetectContentType(head)
	contentType := "application/octet-stream"
	if imageTypes[detected] {
		contentType = detected
	}
	attachment, err := a.store.CreateAttachmentFile(room.ID, name, contentType, totalSize, tmpPath)
	if err != nil {
		internalError(w, err)
		return
	}
	keepTmp = true
	writeJSON(w, http.StatusCreated, attachment)
}

func cleanFileName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" {
		return "未命名文件"
	}
	runes := []rune(name)
	if len(runes) > maxFileNameRunes {
		name = string(runes[:maxFileNameRunes])
	}
	if !utf8.ValidString(name) {
		return "未命名文件"
	}
	return name
}

func (a *App) adminAttachment(w http.ResponseWriter, r *http.Request) {
	if room, ok := a.findRoom(w, r); ok {
		a.downloadAttachment(w, r, room)
	}
}

func (a *App) visitorAttachment(w http.ResponseWriter, r *http.Request) {
	if room, ok := a.findOpenRoom(w, r); ok {
		a.downloadAttachment(w, r, room)
	}
}

func (a *App) downloadAttachment(w http.ResponseWriter, r *http.Request, room Room) {
	id, err := strconv.ParseInt(r.PathValue("attachment"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	attachment, file, data, err := a.store.OpenAttachment(room.ID, id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	disposition := "attachment"
	if strings.HasPrefix(attachment.MIME, "image/") {
		disposition = "inline"
	}
	w.Header().Set("Content-Type", attachment.MIME)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": attachment.Name}))
	if file != nil {
		defer file.Close()
		http.ServeContent(w, r, "", time.Time{}, file)
		return
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func uploadLimitError(limitBytes int64) string {
	if limitBytes >= 1<<20 && limitBytes%(1<<20) == 0 {
		return fmt.Sprintf("文件不能超过 %d MB", limitBytes>>20)
	}
	return fmt.Sprintf("文件不能超过 %d 字节", limitBytes)
}
