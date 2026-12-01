package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dayquest/cdn/internal/config"
	"github.com/dayquest/cdn/internal/database"
	"github.com/dayquest/cdn/internal/storage"
	"github.com/gorilla/mux"
)

// videoStatusLookup is the part of the database the handler needs; an
// interface so the moderation gate can be tested without Postgres.
type videoStatusLookup interface {
	GetVideoStatus(videoKey string) (database.VideoStatus, error)
}

type VideoHandler struct {
	storage storage.Storage
	config  *config.Config
	db      videoStatusLookup
}

type seekableReadCloser struct {
	io.ReadCloser
	size   int64
	offset int64
}

func (s *seekableReadCloser) Read(p []byte) (n int, err error) {
	return s.ReadCloser.Read(p)
}

func (s *seekableReadCloser) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		s.offset = offset
	case io.SeekCurrent:
		s.offset += offset
	case io.SeekEnd:
		s.offset = s.size + offset
	}
	return s.offset, nil
}

func NewVideoHandler(storage storage.Storage, cfg *config.Config, db *database.DBHandler) *VideoHandler {
	h := &VideoHandler{
		storage: storage,
		config:  cfg,
	}
	// Keep the interface truly nil for a nil pointer, so isPubliclyStreamable
	// fails closed instead of panicking on a nil receiver.
	if db != nil {
		h.db = db
	}
	return h
}

func (h *VideoHandler) GetVideoMetadata(w http.ResponseWriter, r *http.Request) {
	videoName := mux.Vars(r)["video"]
	
	if strings.HasSuffix(videoName, ".temp") {
		obj, err := h.storage.StatVideo(r.Context(), videoName)
		if err != nil {
			log.Printf("Error getting temp video info: %v", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{
				"status":  "not_found",
				"message": "Video not found",
			})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "completed",
			"message": "Video is ready",
			"data": map[string]interface{}{
				"size":        obj.Size,
				"contentType": "video/mp4", 
				"filePath":    videoName,
				"cdnUrl":      fmt.Sprintf("/video/%s", videoName),
			},
		})
		return
	}

	videoID := storage.VideoID(videoName)
	status, err := h.db.GetVideoStatus(videoID)
	if err != nil {
		log.Printf("Error checking video status: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "error",
			"message": "Error checking video status",
		})
		return
	}

	switch status {
	case database.StatusPending:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "pending",
			"message": "Video is pending processing",
		})
		return
	case database.StatusProcessing:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "processing",
			"message": "Video is currently being processed",
		})
		return
	case database.StatusFailed:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "failed",
			"message": "Video processing failed",
		})
		return
	case database.StatusUnknown:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "not_found",
			"message": "Video not found",
		})
		return
	case database.StatusCompleted:
	}

	videoName, obj, err := h.statPublished(r.Context(), videoName)
	if err != nil {
		log.Printf("Error getting video info: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "not_found",
			"message": "Video not found",
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "completed",
		"message": "Video is ready",
		"data": map[string]interface{}{
			"size":        obj.Size,
			"contentType": obj.ContentType,
			"filePath":    videoName,
			"cdnUrl":      fmt.Sprintf("/video/%s", videoName),
		},
	})
}

func (h *VideoHandler) StreamVideo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	videoName := mux.Vars(r)["video"]

	if strings.HasSuffix(videoName, ".temp") {
		obj, err := h.storage.StatVideo(ctx, videoName)
		if err != nil {
			log.Printf("Error getting temp video info: %v", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{
				"status":  "not_found",
				"message": "Video not found",
			})
			return
		}

		h.streamVideoFile(w, r, videoName, obj)
		return
	}

	// Moderation gate: only videos whose video-service status is ACTIVE are
	// public. Hidden (UNDER_REVIEW), BLOCKED, DELETED, still-processing and
	// unknown videos answer 404, same as a missing file, so a direct CDN URL
	// can't bypass a moderator's hide. Lookup errors fail closed.
	if !h.isPubliclyStreamable(videoName) {
		http.Error(w, "Video not found", http.StatusNotFound)
		return
	}

	videoName, obj, err := h.statPublished(ctx, videoName)
	if err != nil {
		log.Printf("Error getting video info: %v", err)
		http.Error(w, "Video not found", http.StatusNotFound)
		return
	}

	h.streamVideoFile(w, r, videoName, obj)
}

// statPublished finds a processed video for any requested name ("<id>",
// "<id>.mov", "<id>.mp4"). Processed videos are stored as "<id>.mp4"; the
// requested name itself is tried second, for files stored before that rule.
// Callers must run the moderation gate first; this only resolves the file.
func (h *VideoHandler) statPublished(ctx context.Context, requested string) (string, storage.ObjectInfo, error) {
	key := storage.TranscodedKey(requested)
	obj, err := h.storage.StatVideo(ctx, key)
	if err == nil || key == requested {
		return key, obj, err
	}
	if legacy, legacyErr := h.storage.StatVideo(ctx, requested); legacyErr == nil {
		return requested, legacy, nil
	}
	return key, obj, err
}

func (h *VideoHandler) isPubliclyStreamable(videoName string) bool {
	if h.db == nil {
		log.Printf("Refusing to stream %s: no status database configured", videoName)
		return false
	}
	videoID := storage.VideoID(videoName)
	status, err := h.db.GetVideoStatus(videoID)
	if err != nil {
		log.Printf("Refusing to stream %s: status lookup failed: %v", videoName, err)
		return false
	}
	return status == database.StatusCompleted
}

func (h *VideoHandler) streamVideoFile(w http.ResponseWriter, r *http.Request, videoName string, obj storage.ObjectInfo) {
	ctx := r.Context()

	w.Header().Set("Accept-Ranges", "bytes")

	contentType := obj.ContentType
	if contentType == "" {
		ext := strings.ToLower(filepath.Ext(videoName))
		switch ext {
		case ".mp4":
			contentType = "video/mp4"
		case ".temp":
			contentType = "video/mp4"
		case ".m3u8":
			contentType = "application/vnd.apple.mpegurl"
		case ".ts":
			contentType = "video/MP2T"
		default:
			contentType = mime.TypeByExtension(ext)
			if contentType == "" {
				contentType = "application/octet-stream"
			}
		}
	}
	w.Header().Set("Content-Type", contentType)

	start, end := parseRangeHeader(r, obj.Size)
	if start >= obj.Size {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", obj.Size))
		http.Error(w, "Requested range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	rangeSize := end - start + 1
	w.Header().Set("Content-Length", strconv.FormatInt(rangeSize, 10))

	if strings.HasSuffix(strings.ToLower(videoName), ".mp4") || strings.HasSuffix(strings.ToLower(videoName), ".temp") {
		w.Header().Set("Content-Type", "video/mp4")
		if start > 0 || end < obj.Size-1 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, obj.Size))
			w.WriteHeader(http.StatusPartialContent)
		}
	} else if start > 0 || end < obj.Size-1 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, obj.Size))
		w.WriteHeader(http.StatusPartialContent)
	}

	reader, err := h.storage.GetVideo(ctx, videoName, start, end)
	if err != nil {
		http.Error(w, "Error reading video", http.StatusInternalServerError)
		return
	}
	defer reader.Close()

	buffer := make([]byte, 256*1024) 
	_, err = io.CopyBuffer(w, reader, buffer)
	if err != nil {
		log.Printf("Error streaming video: %v", err)
	}
}

func parseRangeHeader(r *http.Request, fileSize int64) (start, end int64) {
	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		return 0, fileSize - 1
	}

	_, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end)
	if err != nil {
		_, err = fmt.Sscanf(rangeHeader, "bytes=%d-", &start)
		if err != nil {
			return 0, fileSize - 1
		}
		end = fileSize - 1
	}

	if start < 0 {
		start = 0
	}
	if end >= fileSize {
		end = fileSize - 1
	}
	return start, end
}
