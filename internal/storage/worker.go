package storage

import (
    "errors"
    "fmt"
    "io"
    "log"
    "os"
    "os/exec"
    "path/filepath"
    "strconv"
    "strings"
    "sync"
    "time"
    "context"
    "github.com/minio/minio-go/v7"
    "github.com/dayquest/cdn/internal/database"
)

type VideoProcessor struct {
    storage        *MinioStorage
    db             *database.DBHandler
    processedFiles sync.Map
    workerCount    int
    limits         TranscodeLimits

    failuresMu sync.Mutex
    failures   map[string]int
}

// TranscodeLimits bound what one upload can cost the server.
type TranscodeLimits struct {
    // MaxSeconds trims longer videos; DayQuest clips are short by design.
    MaxSeconds int
    // Timeout kills an ffmpeg run that hangs or crawls (corrupt or hostile input).
    Timeout time.Duration
    // Threads per ffmpeg process, so N workers can't starve the API containers.
    Threads int
    // MaxAttempts before a video that keeps erroring is marked FAILED.
    MaxAttempts int
}

func DefaultTranscodeLimits() TranscodeLimits {
    return TranscodeLimits{MaxSeconds: 90, Timeout: 10 * time.Minute, Threads: 2, MaxAttempts: 3}
}

// TranscodeLimitsFromEnv reads CDN_MAX_VIDEO_SECONDS, CDN_TRANSCODE_TIMEOUT_SECONDS
// and CDN_FFMPEG_THREADS, falling back to the defaults for unset or invalid values.
func TranscodeLimitsFromEnv() TranscodeLimits {
    limits := DefaultTranscodeLimits()
    if v := positiveEnvInt("CDN_MAX_VIDEO_SECONDS"); v > 0 {
        limits.MaxSeconds = v
    }
    if v := positiveEnvInt("CDN_TRANSCODE_TIMEOUT_SECONDS"); v > 0 {
        limits.Timeout = time.Duration(v) * time.Second
    }
    if v := positiveEnvInt("CDN_FFMPEG_THREADS"); v > 0 {
        limits.Threads = v
    }
    return limits
}

// WorkerCountFromEnv reads CDN_TRANSCODE_WORKERS (default 2).
func WorkerCountFromEnv() int {
    if v := positiveEnvInt("CDN_TRANSCODE_WORKERS"); v > 0 {
        return v
    }
    return 2
}

func positiveEnvInt(name string) int {
    n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
    if err != nil || n <= 0 {
        return 0
    }
    return n
}

func NewVideoProcessor(storage *MinioStorage, db *database.DBHandler, workerCount int) *VideoProcessor {
    return &VideoProcessor{
        storage:     storage,
        db:          db,
        workerCount: workerCount,
        limits:      TranscodeLimitsFromEnv(),
        failures:    map[string]int{},
    }
}

// recordFailure counts a failed attempt and reports whether the video should now be given up on.
func (vp *VideoProcessor) recordFailure(key string) bool {
    vp.failuresMu.Lock()
    defer vp.failuresMu.Unlock()
    vp.failures[key]++
    if vp.failures[key] >= vp.limits.MaxAttempts {
        delete(vp.failures, key)
        return true
    }
    return false
}

func (vp *VideoProcessor) clearFailures(key string) {
    vp.failuresMu.Lock()
    defer vp.failuresMu.Unlock()
    delete(vp.failures, key)
}

// markFailed sets FAILED (the uploader sees it, moderators don't) and parks the raw file.
func (vp *VideoProcessor) markFailed(ctx context.Context, obj minio.ObjectInfo, cause error) {
    log.Printf("Giving up on video %s: %v", obj.Key, cause)
    if err := vp.db.UpdateVideoStatus(obj.Key, database.StatusFailed); err != nil {
        log.Printf("Failed to mark %s as FAILED: %v", obj.Key, err)
    }
    if err := vp.moveToFailedBucket(ctx, obj); err != nil {
        log.Printf("Failed to move %s to failed bucket: %v", obj.Key, err)
    }
}

func (vp *VideoProcessor) Start(ctx context.Context) {

    workChan := make(chan minio.ObjectInfo, vp.workerCount)
    var wg sync.WaitGroup

    for i := 0; i < vp.workerCount; i++ {
        wg.Add(1)
        go vp.processWorker(ctx, &wg, workChan)
    }

    for {
        select {
        case <-ctx.Done():
            close(workChan)
            wg.Wait()
            return
        default:
            objects, err := vp.storage.ListObjects(ctx, vp.storage.rawVideosBucket)
            if err != nil {
                time.Sleep(10 * time.Second)
                continue
            }

            for _, obj := range objects {
                if _, loaded := vp.processedFiles.LoadOrStore(obj.Key, struct{}{}); loaded {
                    continue
                }

                select {
                case workChan <- obj:
                case <-ctx.Done():
                    vp.processedFiles.Delete(obj.Key)
                    close(workChan)
                    wg.Wait()
                    return
                }
            }

            select {
            case <-ctx.Done():
                close(workChan)
                wg.Wait()
                return
            case <-time.After(2 * time.Second):
            }
        }
    }
}

func (vp *VideoProcessor) processWorker(ctx context.Context, wg *sync.WaitGroup, workChan <-chan minio.ObjectInfo) {
    defer wg.Done()

    for {
        select {
        case <-ctx.Done():
            return
        case obj, ok := <-workChan:
            if !ok {
                return
            }

            func() {
                defer vp.processedFiles.Delete(obj.Key)

                status, err := vp.db.GetVideoStatus(obj.Key)
                if err != nil {
                    return
                }

                if status == database.StatusUnknown {
                    return
                }
                // Deleted, hidden or failed while waiting: never transcode it
                // (that would flip it back to ACTIVE). Park the raw file.
                if status != database.StatusProcessing && status != database.StatusPending {
                    if err := vp.moveToFailedBucket(ctx, obj); err != nil {
                        log.Printf("Failed to park non-processing upload %s: %v", obj.Key, err)
                    }
                    return
                }

                if err := vp.processVideo(ctx, obj); err != nil {
                    if errors.Is(err, errUnprocessable) {
                        vp.clearFailures(obj.Key)
                        vp.markFailed(ctx, obj, err)
                        return
                    }
                    // Possibly transient (MinIO/DB hiccup): retry on a later
                    // scan, but never loop forever on one file.
                    log.Printf("Processing %s failed: %v", obj.Key, err)
                    if vp.recordFailure(obj.Key) {
                        vp.markFailed(ctx, obj, err)
                    }
                    return
                }
                vp.clearFailures(obj.Key)
            }()
        }
    }
}

func (vp *VideoProcessor) processVideo(ctx context.Context, obj minio.ObjectInfo) error {

    err := vp.db.UpdateVideoStatus(obj.Key, database.StatusProcessing)
    if err != nil {
        return fmt.Errorf("failed to update status to processing: %w", err)
    }

    tmpFile, err := os.CreateTemp("", "video-*.mp4")
     if err != nil {
        return fmt.Errorf("Failed to create temp file: %w", err)
    }
    tmpPath := tmpFile.Name()
    defer os.Remove(tmpPath)
    defer tmpFile.Close()

    reader, err := vp.storage.GetObject(ctx, obj.Key, 0, -1)
    if err != nil {
        return fmt.Errorf("failed to get object: %w", err)
    }
    defer reader.Close()

    _, err = io.Copy(tmpFile, reader)
    if err != nil {
        return fmt.Errorf("failed to write to temp file: %w", err)
    }

    compressedFile, err := vp.compressAndConvertVideo(ctx, tmpPath)
    if err != nil {
        // ffmpeg rejecting or timing out on a file is deterministic: don't retry.
        return fmt.Errorf("%w: %v", errUnprocessable, err)
    }
    defer os.Remove(compressedFile)

    compressedFileReader, err := os.Open(compressedFile)
    if err != nil {
        return fmt.Errorf("failed to open compressed file: %w", err)
    }
    defer compressedFileReader.Close()

    _, err = vp.storage.PutObject(
        ctx,
        vp.storage.videosBucket,
        // Always "<id>.mp4": the output is MP4 whatever the upload was (.mov, .webm).
        TranscodedKey(obj.Key),
        compressedFileReader,
        -1,
        minio.PutObjectOptions{ContentType: "video/mp4"},
    )
    if err != nil {
        return fmt.Errorf("failed to upload video: %w", err)
    }

    thumbnailPath, err := vp.createThumbnail(ctx, compressedFile)
    if err != nil {
        return fmt.Errorf("failed to create thumbnail: %w", err)
    }
    defer os.Remove(thumbnailPath)

    err = vp.uploadThumbnail(ctx, thumbnailPath, obj.Key)
    if err != nil {
        return fmt.Errorf("failed to upload thumbnail: %w", err)
    }

    // Delete the raw upload last, so any earlier failure can be retried from it.
    err = vp.storage.DeleteObject(ctx, vp.storage.rawVideosBucket, obj.Key)
    if err != nil {
        return fmt.Errorf("failed to delete original video: %w", err)
    }

    err = vp.db.UpdateVideoStatus(obj.Key, database.StatusCompleted)
    if err != nil {
        return fmt.Errorf("failed to update status to completed: %w", err)
    }

    return nil
}

// errUnprocessable marks failures that retrying won't fix (bad or hostile input).
var errUnprocessable = errors.New("video cannot be processed")

// transcodeArgs builds the ffmpeg call: browser-safe H.264/AAC, trimmed to
// maxSeconds, width capped at 1080 px (a 4K or oversized input can't blow up
// CPU and storage), bounded threads.
func transcodeArgs(inputPath, outputPath string, limits TranscodeLimits) []string {
    return []string{
        "-nostdin", "-y",
        "-i", inputPath,
        "-t", strconv.Itoa(limits.MaxSeconds),
        "-vf", "scale='min(1080,iw)':-2",
        "-c:v", "libx264",
        "-pix_fmt", "yuv420p",
        "-preset", "fast",
        "-crf", "23",
        "-threads", strconv.Itoa(limits.Threads),
        "-c:a", "aac",
        "-b:a", "96k",
        "-ar", "44100",
        "-f", "mp4",
        "-movflags", "+faststart",
        outputPath,
    }
}

func (vp *VideoProcessor) compressAndConvertVideo(ctx context.Context, inputPath string) (string, error) {
    outputPath := fmt.Sprintf("%s-compressed.mp4", inputPath)

    runCtx, cancel := context.WithTimeout(ctx, vp.limits.Timeout)
    defer cancel()

    output, err := exec.CommandContext(runCtx, "ffmpeg", transcodeArgs(inputPath, outputPath, vp.limits)...).CombinedOutput()
    if runCtx.Err() == context.DeadlineExceeded {
        os.Remove(outputPath)
        return "", fmt.Errorf("ffmpeg timed out after %s", vp.limits.Timeout)
    }
    if err != nil {
        os.Remove(outputPath)
        return "", fmt.Errorf("ffmpeg failed: %w: %s", err, lastLine(output))
    }

    return outputPath, nil
}

func lastLine(output []byte) string {
    lines := strings.Split(strings.TrimSpace(string(output)), "\n")
    return lines[len(lines)-1]
}

func (vp *VideoProcessor) createThumbnail(ctx context.Context, videoPath string) (string, error) {
    videoBasePath := strings.TrimSuffix(videoPath, ".mp4")

    thumbnailPath := fmt.Sprintf("%s.jpg", videoBasePath)

    cmdArgs := []string{
        "ffmpeg", "-nostdin", "-y", "-i", videoPath,
        "-vf", "thumbnail",
        "-frames:v", "1",
        thumbnailPath,
    }

    runCtx, cancel := context.WithTimeout(ctx, time.Minute)
    defer cancel()
    cmd := exec.CommandContext(runCtx, cmdArgs[0], cmdArgs[1:]...)
    err := cmd.Run()
    if err != nil {
        return "", fmt.Errorf("failed to extract thumbnail: %w", err)
    }

    return thumbnailPath, nil
}
func (vp *VideoProcessor) uploadThumbnail(ctx context.Context, thumbnailPath, videoKey string) error {
    thumbnailFile, err := os.Open(thumbnailPath)
    if err != nil {
        return fmt.Errorf("failed to open thumbnail file: %w", err)
    }
    defer thumbnailFile.Close()

    thumbnailKey := fmt.Sprintf("%s.jpg", strings.TrimSuffix(filepath.Base(videoKey), filepath.Ext(videoKey)))

    _, err = vp.storage.PutObject(
        ctx,
        vp.storage.thumbnailBucket,
        thumbnailKey,
        thumbnailFile,
        -1,
        minio.PutObjectOptions{ContentType: "image/jpeg"},
    )
    if err != nil {
        return fmt.Errorf("failed to upload thumbnail to bucket: %w", err)
    }

    return nil
}


func (vp *VideoProcessor) moveToFailedBucket(ctx context.Context, obj minio.ObjectInfo) error {
    reader, err := vp.storage.GetObject(ctx, obj.Key, 0, -1)
    if err != nil {
        return fmt.Errorf("failed to get object: %w", err)
    }
    defer reader.Close()

    _, err = vp.storage.PutObject(
        ctx,
        vp.storage.failedBucket,
        obj.Key,
        reader,
        -1,
        minio.PutObjectOptions{ContentType: "application/octet-stream"},
    )
    if err != nil {
        return fmt.Errorf("failed to upload file to failed bucket: %w", err)
    }

    err = vp.storage.DeleteObject(ctx, vp.storage.rawVideosBucket, obj.Key)
    if err != nil {
        return fmt.Errorf("failed to delete original video: %w", err)
    }

    return nil
}
