package main

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxUploadBytes   = 20 << 20
	maxFileNameRunes = 200
)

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
	ip := ipKey(clientIP(r))
	if !a.hub.limits.upload(ip) {
		writeError(w, http.StatusTooManyRequests, "上传过于频繁，请稍后再试")
		return
	}
	a.upload(w, r, room)
}

func (a *App) upload(w http.ResponseWriter, r *http.Request, room Room) {
	if r.Header.Get("X-Onchat-Upload") != "1" {
		writeError(w, http.StatusUnsupportedMediaType, "请使用页面中的上传控件")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "文件不能超过 20 MB")
		} else {
			writeError(w, http.StatusBadRequest, "上传格式错误")
		}
		return
	}
	defer r.MultipartForm.RemoveAll()

	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "请选择要上传的文件")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取文件失败")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "不能上传空文件")
		return
	}
	if len(data) > maxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "文件不能超过 20 MB")
		return
	}

	name := cleanFileName(header.Filename)
	detected := http.DetectContentType(data)
	contentType := "application/octet-stream"
	if imageTypes[detected] {
		contentType = detected
	}
	attachment, err := a.store.CreateAttachment(room.ID, name, contentType, data)
	if err != nil {
		internalError(w, err)
		return
	}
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
	attachment, data, err := a.store.AttachmentData(room.ID, id)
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
	w.Header().Set("Content-Length", strconv.FormatInt(attachment.Size, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": attachment.Name}))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(data); err != nil {
		return
	}
}
