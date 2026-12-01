package database

import (
	"database/sql"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

type VideoStatus int

const (
	StatusUnknown    VideoStatus = 0
	StatusPending    VideoStatus = 1
	StatusProcessing VideoStatus = 2
	StatusCompleted  VideoStatus = 3
	StatusFailed     VideoStatus = 4
)

// Map CDN VideoStatus to backend/video-service VideoStatus enum strings.
func (s VideoStatus) toDBString() string {
	switch s {
	case StatusPending, StatusProcessing:
		return "PROCESSING"
	case StatusCompleted:
		return "ACTIVE"
	case StatusFailed:
		// Its own status: a broken transcode is not a moderation case, and
		// the uploader should see "failed, try again" (video-service FAILED).
		return "FAILED"
	default:
		return "PROCESSING"
	}
}

func parseDBStatus(raw string) VideoStatus {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "PROCESSING", "PENDING", "1", "2":
		return StatusProcessing
	case "ACTIVE", "COMPLETED", "3":
		return StatusCompleted
	case "UNDER_REVIEW", "BLOCKED", "DELETED", "FAILED", "4":
		return StatusFailed
	default:
		return StatusUnknown
	}
}

func normalizeVideoUUID(videoKey string) string {
	trimmed := strings.TrimSpace(videoKey)
	ext := filepath.Ext(trimmed)
	if ext != "" {
		return strings.TrimSuffix(trimmed, ext)
	}
	return trimmed
}

type DBHandler struct {
	db          *sql.DB
	videosTable string
}

func NewDatabaseConnection(dsn string) (*DBHandler, error) {
	var db *sql.DB
	var err error

	log.Printf("Attempting to connect to PostgreSQL database with DSN: %s", dsn)

	for {
		db, err = sql.Open("postgres", dsn)
		if err != nil {
			log.Printf("Failed to open database connection: %v. Retrying in 5 seconds...", err)
			time.Sleep(5 * time.Second)
			continue
		}

		err = db.Ping()
		if err != nil {
			log.Printf("Failed to ping database: %v. Retrying in 5 seconds...", err)
			time.Sleep(5 * time.Second)
			continue
		}

		log.Println("Successfully connected to PostgreSQL database.")
		break
	}

	videosTable := "videos"
	var regclass sql.NullString
	if err := db.QueryRow(`SELECT to_regclass('video_schema.videos')::text`).Scan(&regclass); err == nil && regclass.Valid && regclass.String != "" {
		videosTable = "video_schema.videos"
	}
	log.Printf("CDN database handler using videos table: %s", videosTable)

	return &DBHandler{db: db, videosTable: videosTable}, nil
}

func (h *DBHandler) table() string {
	if h.videosTable != "" {
		return h.videosTable
	}
	return "videos"
}

func (h *DBHandler) Close() error {
	return h.db.Close()
}

func (h *DBHandler) UpdateVideoStatus(videoKey string, status VideoStatus) error {
	query := fmt.Sprintf(`UPDATE %s SET status = $1, updated_at = NOW() WHERE file_path = $2 OR uuid::text = $3`, h.table())
	result, err := h.db.Exec(query, status.toDBString(), videoKey, normalizeVideoUUID(videoKey))
	if err != nil {
		return fmt.Errorf("failed to update video status: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no video found with key: %s", videoKey)
	}

	return nil
}

func (h *DBHandler) GetVideoStatus(videoKey string) (VideoStatus, error) {
	var rawStatus string
	query := fmt.Sprintf(`SELECT status FROM %s WHERE file_path = $1 OR uuid::text = $2`, h.table())
	err := h.db.QueryRow(query, videoKey, normalizeVideoUUID(videoKey)).Scan(&rawStatus)

	if err == sql.ErrNoRows {
		return StatusUnknown, fmt.Errorf("video not found: %s", videoKey)
	}
	if err != nil {
		return StatusUnknown, fmt.Errorf("failed to get video status: %w", err)
	}

	return parseDBStatus(rawStatus), nil
}

func (h *DBHandler) InsertVideo(videoKey string, status VideoStatus) error {
	query := fmt.Sprintf(`INSERT INTO %s (file_path, status, created_at, updated_at) VALUES ($1, $2, NOW(), NOW())
              ON CONFLICT (file_path) DO UPDATE SET status = $2, updated_at = NOW()`, h.table())
	_, err := h.db.Exec(query, videoKey, status.toDBString())
	if err != nil {
		return fmt.Errorf("failed to insert video: %w", err)
	}
	return nil
}

func (h *DBHandler) GetVideosByStatus(status VideoStatus) ([]string, error) {
	query := fmt.Sprintf(`SELECT file_path FROM %s WHERE status = $1`, h.table())
	rows, err := h.db.Query(query, status.toDBString())
	if err != nil {
		return nil, fmt.Errorf("failed to query videos by status: %w", err)
	}
	defer rows.Close()

	var videoKeys []string
	for rows.Next() {
		var videoKey string
		if err := rows.Scan(&videoKey); err != nil {
			return nil, fmt.Errorf("failed to scan video key: %w", err)
		}
		videoKeys = append(videoKeys, videoKey)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating over rows: %w", err)
	}

	return videoKeys, nil
}
